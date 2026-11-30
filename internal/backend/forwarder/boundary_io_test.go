package forwarder

import (
	"fmt"
	"os"
	"testing"
	"time"

	"cursor/gen/agentv1"
)

// boundaryUsage là usage snapshot dùng cho các test ranh giới model call.
func boundaryUsage() turnUsageSnapshot {
	preparedAt := time.Date(2026, time.November, 30, 12, 0, 0, 0, time.UTC)
	return turnUsageSnapshot{
		Provider:              "openai",
		Model:                 "provider-model",
		InputTokens:           1000,
		OutputTokens:          200,
		CacheReadTokens:       8000,
		CacheReadPresent:      true,
		UsagePresent:          true,
		ProviderPass:          2,
		CompileDurationMS:     15,
		EstimatedPromptTokens: 9000,
		ReplayMessageCount:    40,
		RequestPreparedAt:     preparedAt,
		FirstEventAt:          preparedAt.Add(90 * time.Millisecond),
	}
}

// seedBoundaryConversation ghi một transcript nhiều entry để mọi lần ghi lại toàn bộ
// context.jsonl có chi phí đo được, rồi trả về conversation đã nạp lại từ đĩa.
func seedBoundaryConversation(t *testing.T, store *ConversationFileStore, conversationID string, entryCount int) *ConversationFile {
	t.Helper()
	entries := make([]HistoryEntry, 0, entryCount)
	for index := 0; index < entryCount; index++ {
		entries = append(entries, testUserMessageEntry(t, int64(index/4+1), fmt.Sprintf("seed-request-%d", index/4), fmt.Sprintf("seed payload %d", index)))
	}
	if _, _, err := store.AppendEntries(conversationID, entries); err != nil {
		t.Fatalf("AppendEntries() seed error = %v", err)
	}
	conversation, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if conversation == nil {
		t.Fatal("seed conversation was not persisted")
	}
	return conversation
}

// newBoundaryService dựng Service đủ dùng cho ranh giới model call: store thật,
// usage store thật và broker có đăng ký stream để syncSummaryCarryForward chạy được.
func newBoundaryService(t *testing.T, conversationID string) (*Service, *ActiveStream, *ConversationFileStore) {
	t.Helper()
	store := NewConversationFileStore(t.TempDir())
	conversation := seedBoundaryConversation(t, store, conversationID, 64)
	broker := NewStreamBroker()
	stream, err := broker.OpenStream("request-1", conversationID, 1, "model", "model", agentv1.AgentMode_AGENT_MODE_AGENT, "test")
	if err != nil {
		t.Fatalf("OpenStream() error = %v", err)
	}
	service := &Service{
		store:      store,
		broker:     broker,
		usageStore: NewUsageFileStore(store.HistoryDir()),
		projector:  NewHistoryProjector(),
	}
	if err := service.replaceCheckpointConversation(stream, conversation); err != nil {
		t.Fatalf("replaceCheckpointConversation() error = %v", err)
	}
	return service, stream, store
}

// runModelCallBoundary chạy đúng bộ ghi metadata mà một lần gọi model thành công gây ra.
func runModelCallBoundary(t *testing.T, service *Service, stream *ActiveStream, conversationID string) {
	t.Helper()
	usage := boundaryUsage()
	if err := service.recordTurnUsageSnapshotWithTokenState(stream, conversationID, 1, "request-1", "call-1", "completed", usage, "", true); err != nil {
		t.Fatalf("recordTurnUsageSnapshotWithTokenState() error = %v", err)
	}
	if err := service.syncSummaryCarryForward(conversationID, "request-1", "call-1"); err != nil {
		t.Fatalf("syncSummaryCarryForward() error = %v", err)
	}
}

// TestModelCallBoundaryDoesNotRewriteContextJSONL chốt bất biến: ranh giới model call
// chỉ cập nhật metadata nên không được phép ghi lại toàn bộ context.jsonl.
// os.SameFile không dùng được trên Windows (stat theo đường dẫn không có file index),
// vì vậy đo bằng bộ đếm số lần ghi thật của store.
func TestModelCallBoundaryDoesNotRewriteContextJSONL(t *testing.T) {
	const conversationID = "conversation-1"
	service, stream, store := newBoundaryService(t, conversationID)

	contextBefore := store.ContextWriteCount()
	stateBefore := store.StateWriteCount()

	runModelCallBoundary(t, service, stream, conversationID)

	if got := store.ContextWriteCount() - contextBefore; got != 0 {
		t.Fatalf("context.jsonl rewrite count = %d, want 0 at the model-call boundary", got)
	}
	if got := store.StateWriteCount() - stateBefore; got == 0 {
		t.Fatal("state.json was never written at the model-call boundary")
	}

	loaded, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() after boundary error = %v", err)
	}
	if loaded.LastProviderCall == nil {
		t.Fatal("LastProviderCall was not persisted by the boundary")
	}
	if loaded.TokenDetailsUsedTokens == 0 {
		t.Fatal("TokenDetailsUsedTokens was not persisted by the boundary")
	}
}

// TestBoundaryWritesAreIdempotentOnDisk: chạy lại toàn bộ boundary không được ghi lại
// transcript, còn bản thân đồng bộ metadata trung tính (syncSummaryCarryForward) thì
// không được phát sinh lần ghi nào.
// Ghi chú: state.json vẫn có thể đổi sau một boundary vì UpdatedAt của chính snapshot
// metadata thay đổi; đó là dữ liệu thật, không phải ghi trùng.
func TestBoundaryWritesAreIdempotentOnDisk(t *testing.T) {
	const conversationID = "conversation-1"
	service, stream, store := newBoundaryService(t, conversationID)

	runModelCallBoundary(t, service, stream, conversationID)

	contextBefore := store.ContextWriteCount()
	stateBefore := store.StateWriteCount()

	runModelCallBoundary(t, service, stream, conversationID)

	if got := store.ContextWriteCount() - contextBefore; got != 0 {
		t.Fatalf("repeated boundary rewrote context.jsonl %d times, want 0", got)
	}
	// Một boundary chỉ còn đúng một lượt ghi state.json: LastProviderCall và token
	// state đi chung một bản vá, còn syncSummaryCarryForward trùng nội dung nên bị bỏ qua.
	if got := store.StateWriteCount() - stateBefore; got != 1 {
		t.Fatalf("boundary wrote state.json %d times, want exactly 1", got)
	}

	// Đồng bộ trung tính lặp lại phải là no-op trên đĩa.
	neutralBefore := store.StateWriteCount()
	contextNeutralBefore := store.ContextWriteCount()
	for index := 0; index < 3; index++ {
		if err := service.syncSummaryCarryForward(conversationID, "request-1", "call-1"); err != nil {
			t.Fatalf("syncSummaryCarryForward() %d error = %v", index, err)
		}
	}
	if got := store.StateWriteCount() - neutralBefore; got != 0 {
		t.Fatalf("neutral metadata sync wrote state.json %d times, want 0", got)
	}
	if got := store.ContextWriteCount() - contextNeutralBefore; got != 0 {
		t.Fatalf("neutral metadata sync rewrote context.jsonl %d times, want 0", got)
	}
}

// TestBoundaryMetaWriteDoesNotHoldStreamMu chứng minh ranh giới metadata không giữ
// stream.mu trong lúc chạm đĩa. Test chặn ghi bằng chính conversation.lock (không cần
// hook trong code sản phẩm): khi boundary đang chờ lock, stream.mu phải lấy được ngay
// vì broker.Publish và ReadFromCursor cũng dùng mutex này.
func TestBoundaryMetaWriteDoesNotHoldStreamMu(t *testing.T) {
	const conversationID = "conversation-1"
	service, stream, store := newBoundaryService(t, conversationID)

	lockPath := store.lockPath(conversationID)
	staleOwner := fmt.Sprintf("pid=%d\nowner=boundary-io-test\ncreated_at=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(lockPath, []byte(staleOwner), 0o600); err != nil {
		t.Fatalf("write conversation lock error = %v", err)
	}

	boundaryDone := make(chan error, 1)
	go func() {
		boundaryDone <- service.recordTurnUsageSnapshot(stream, conversationID, 1, "request-1", "call-1", "completed", boundaryUsage(), "", false)
	}()

	// Để boundary kịp đi tới phần ghi đĩa và kẹt ở file lock.
	time.Sleep(150 * time.Millisecond)

	acquired := make(chan struct{})
	go func() {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		close(acquired)
	}()

	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		_ = os.Remove(lockPath)
		<-boundaryDone
		t.Fatal("stream.mu bị giữ trong lúc ghi metadata ra đĩa; boundary chặn cả broker.Publish/ReadFromCursor")
	}

	_ = os.Remove(lockPath)
	if err := <-boundaryDone; err != nil {
		t.Fatalf("recordTurnUsageSnapshot() after lock release error = %v", err)
	}
}

// TestAppendEntriesDoesNotHoldStreamMu áp dụng cùng phép thử cho đường nối entry vào
// transcript: khi lời gọi store phải chờ conversation.lock, stream.mu vẫn phải lấy được
// vì broker.Publish và ReadFromCursor dùng chính mutex đó.
func TestAppendEntriesDoesNotHoldStreamMu(t *testing.T) {
	const conversationID = "conversation-1"
	service, stream, store := newBoundaryService(t, conversationID)

	lockPath := store.lockPath(conversationID)
	holder := fmt.Sprintf("pid=%d\nowner=boundary-io-test\ncreated_at=%s\n", os.Getpid(), time.Now().UTC().Format(time.RFC3339Nano))
	if err := os.WriteFile(lockPath, []byte(holder), 0o600); err != nil {
		t.Fatalf("write conversation lock error = %v", err)
	}

	appendDone := make(chan error, 1)
	go func() {
		_, err := service.appendConversationEntries(stream, conversationID, []HistoryEntry{testUserMessageEntry(t, 2, "request-2", "appended while lock held")})
		appendDone <- err
	}()

	time.Sleep(150 * time.Millisecond)

	acquired := make(chan struct{})
	go func() {
		stream.mu.Lock()
		defer stream.mu.Unlock()
		close(acquired)
	}()

	select {
	case <-acquired:
	case <-time.After(2 * time.Second):
		_ = os.Remove(lockPath)
		<-appendDone
		t.Fatal("stream.mu bị giữ trong lúc appendConversationEntries chạm đĩa")
	}

	_ = os.Remove(lockPath)
	if err := <-appendDone; err != nil {
		t.Fatalf("appendConversationEntries() after lock release error = %v", err)
	}
	loaded, err := store.LoadConversation(conversationID)
	if err != nil {
		t.Fatalf("LoadConversation() error = %v", err)
	}
	if len(loaded.Entries) != 65 {
		t.Fatalf("persisted entries = %d, want 65", len(loaded.Entries))
	}
}
