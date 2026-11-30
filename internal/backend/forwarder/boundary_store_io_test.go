package forwarder

import (
	"fmt"
	"os"
	"testing"
	"time"
)

// TestSyncConversationMetadataCreatesMissingFiles: hội thoại chưa có file vẫn phải
// được tạo đủ state.json và context.jsonl qua đường metadata-only.
func TestSyncConversationMetadataCreatesMissingFiles(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	const conversationID = "conversation-new"
	if ok, _ := fileExists(store.statePath(conversationID)); ok {
		t.Fatal("state.json exists before the test wrote anything")
	}

	conversation := testConversation([]HistoryEntry{
		testUserMessageEntry(t, 1, "request-1", "first message"),
	})
	if _, err := store.SyncConversationMetadata(conversationID, func(item *ConversationFile) error {
		if item == nil {
			return fmt.Errorf("conversation is nil")
		}
		item.ConversationID = conversation.ConversationID
		item.RootConversationID = conversation.RootConversationID
		item.Mode = conversation.Mode
		item.Entries = append(item.Entries, conversation.Entries...)
		return nil
	}); err != nil {
		t.Fatalf("SyncConversationMetadata() error = %v", err)
	}
	if ok, _ := fileExists(store.statePath(conversationID)); !ok {
		t.Fatal("state.json was not created")
	}
	if ok, _ := fileExists(store.contextJSONLPath(conversationID)); !ok {
		t.Fatal("context.jsonl was not created")
	}
	loaded, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if len(loaded.Entries) != 1 {
		t.Fatalf("persisted entries = %d, want 1", len(loaded.Entries))
	}
	if got := store.ContextWriteCount(); got == 0 {
		t.Fatal("new conversation did not persist context.jsonl")
	}
}

// TestSyncConversationMetadataSkipsUnchangedWrites chứng minh đường metadata-only
// không ghi lại state.json khi nội dung không đổi, nhưng vẫn ghi khi có thay đổi.
func TestSyncConversationMetadataSkipsUnchangedWrites(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	const conversationID = "conversation-1"
	seedBoundaryConversation(t, store, conversationID, 8)

	noop := func(*ConversationFile) error { return nil }
	if _, err := store.SyncConversationMetadata(conversationID, noop); err != nil {
		t.Fatalf("SyncConversationMetadata() first error = %v", err)
	}
	writesAfterFirst := store.StateWriteCount()
	contextAfterFirst := store.ContextWriteCount()

	for index := 0; index < 3; index++ {
		if _, err := store.SyncConversationMetadata(conversationID, noop); err != nil {
			t.Fatalf("SyncConversationMetadata() repeat %d error = %v", index, err)
		}
	}
	if got := store.StateWriteCount() - writesAfterFirst; got != 0 {
		t.Fatalf("unchanged metadata wrote state.json %d times, want 0", got)
	}
	if got := store.ContextWriteCount() - contextAfterFirst; got != 0 {
		t.Fatalf("unchanged metadata rewrote context.jsonl %d times, want 0", got)
	}

	if _, err := store.SyncConversationMetadata(conversationID, func(item *ConversationFile) error {
		item.TokenDetailsMaxTokens = 200000
		return nil
	}); err != nil {
		t.Fatalf("SyncConversationMetadata() change error = %v", err)
	}
	if got := store.StateWriteCount() - writesAfterFirst; got != 1 {
		t.Fatalf("changed metadata wrote state.json %d times, want 1", got)
	}
}

// TestCacheEvictionKeepsPersistenceCorrect: khi entries bị evict khỏi cache
// (maxCachedConversations), readConversationLocked nạp lại từ đĩa trong cùng lượt
// khóa, nên boundary vẫn an toàn: dữ liệu mới phải được persist, và metadata-only
// không được nhân bản ghi transcript.
func TestCacheEvictionKeepsPersistenceCorrect(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	const conversationID = "conversation-1"
	seedBoundaryConversation(t, store, conversationID, 8)

	// Đẩy conversation ra khỏi cache bằng đúng maxCachedConversations hội thoại khác.
	for index := 0; index < maxCachedConversations; index++ {
		otherID := fmt.Sprintf("other-%d", index)
		if _, _, err := store.AppendEntries(otherID, []HistoryEntry{testUserMessageEntry(t, 1, "request-other", "other")}); err != nil {
			t.Fatalf("AppendEntries(%s) error = %v", otherID, err)
		}
	}
	store.cacheMu.RLock()
	_, cached := store.entriesCache[conversationID]
	store.cacheMu.RUnlock()
	if cached {
		t.Skip("cache chưa bị evict, tăng số hội thoại để phủ định nhánh này")
	}

	// Thêm entry thật: nội dung đổi nên bản ghi mới phải nằm trên đĩa.
	if _, _, err := store.AppendEntries(conversationID, []HistoryEntry{testUserMessageEntry(t, 2, "request-2", "after eviction")}); err != nil {
		t.Fatalf("AppendEntries() after eviction error = %v", err)
	}
	loaded, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if len(loaded.Entries) != 9 {
		t.Fatalf("persisted entries = %d, want 9", len(loaded.Entries))
	}

	// Sau khi cache được nạp lại, metadata-only sync phải là no-op với transcript.
	contextBefore := store.ContextWriteCount()
	if _, err := store.SyncConversationMetadata(conversationID, func(item *ConversationFile) error {
		item.TokenDetailsUsedTokens = 1234
		return nil
	}); err != nil {
		t.Fatalf("SyncConversationMetadata() error = %v", err)
	}
	if got := store.ContextWriteCount() - contextBefore; got != 0 {
		t.Fatalf("metadata-only sync after eviction rewrote context.jsonl %d times, want 0", got)
	}
	loaded, err = store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() after sync error = %v", err)
	}
	if loaded.TokenDetailsUsedTokens != 1234 {
		t.Fatalf("TokenDetailsUsedTokens = %d, want 1234", loaded.TokenDetailsUsedTokens)
	}
	if len(loaded.Entries) != 9 {
		t.Fatalf("entries after metadata-only sync = %d, want 9", len(loaded.Entries))
	}
}

// TestMetadataOnlySyncKeepsLegacyContextMigration: hội thoại đời cũ chỉ có
// context.json (không có jsonl) phải được chuẩn hóa sang jsonl ở lần sync metadata.
func TestMetadataOnlySyncKeepsLegacyContextMigration(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	const conversationID = "conversation-legacy"
	if _, _, err := store.AppendEntries(conversationID, []HistoryEntry{testUserMessageEntry(t, 1, "request-1", "legacy message")}); err != nil {
		t.Fatalf("AppendEntries() error = %v", err)
	}
	// Mô phỏng bản ghi đời cũ: xóa jsonl, để lại context.json.
	jsonlPath := store.contextJSONLPath(conversationID)
	if err := os.Remove(jsonlPath); err != nil {
		t.Fatalf("remove jsonl error = %v", err)
	}
	legacy := conversationContextFile{
		SchemaVersion:  conversationSchemaVersion,
		ConversationID: conversationID,
		Version:        1,
		UpdatedAt:      time.Now().UTC(),
		Items:          []HistoryEntry{testUserMessageEntry(t, 1, "request-1", "legacy message")},
	}
	if err := writeJSONFileAtomicCompact(store.contextPath(conversationID), legacy); err != nil {
		t.Fatalf("write legacy context error = %v", err)
	}

	contextBefore := store.ContextWriteCount()
	if _, err := store.SyncConversationMetadata(conversationID, func(*ConversationFile) error { return nil }); err != nil {
		t.Fatalf("SyncConversationMetadata() error = %v", err)
	}
	if got := store.ContextWriteCount() - contextBefore; got == 0 {
		t.Fatal("legacy conversation was not migrated to context.jsonl")
	}
	if ok, _ := fileExists(jsonlPath); !ok {
		t.Fatal("context.jsonl was not recreated")
	}
}

// TestSyncConversationMetadataDoesNotRewriteUnchangedContext là chốt chặn cấp store,
// độc lập với forwarder service.
func TestSyncConversationMetadataDoesNotRewriteUnchangedContext(t *testing.T) {
	store := NewConversationFileStore(t.TempDir())
	const conversationID = "conversation-1"
	seedBoundaryConversation(t, store, conversationID, 32)

	contextBefore := store.ContextWriteCount()
	for index := 0; index < 3; index++ {
		if _, err := store.SyncConversationMetadata(conversationID, func(item *ConversationFile) error {
			item.TokenDetailsUsedTokens = uint32(1000 + index)
			return nil
		}); err != nil {
			t.Fatalf("SyncConversationMetadata() %d error = %v", index, err)
		}
	}
	if got := store.ContextWriteCount() - contextBefore; got != 0 {
		t.Fatalf("metadata-only sync rewrote context.jsonl %d times, want 0", got)
	}
	loaded, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if loaded.TokenDetailsUsedTokens != 1002 {
		t.Fatalf("TokenDetailsUsedTokens = %d, want 1002", loaded.TokenDetailsUsedTokens)
	}
	if len(loaded.Entries) != 32 {
		t.Fatalf("entries after metadata-only sync = %d, want 32", len(loaded.Entries))
	}
}
