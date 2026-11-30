// file_store.go 负责 conversation 的两份持久化事实：state.json 与 context.json。
package forwarder

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cursor/gen/agentv1"
)

const (
	conversationStateFileName                 = "state.json"
	conversationContextFileName               = "context.json"
	conversationContextJSONLFileName          = "context.jsonl"
	conversationCustomTitleHyphenFileName     = "custom-title.json"
	conversationCustomTitleUnderscoreFileName = "custom_title.json"
	maxCachedConversations                    = 8
	conversationSchemaVersion                 = 1
	conversationLockStaleAfter                = 30 * time.Minute
	legacyConversationLockStaleAfter          = 30 * time.Second
	conversationLockAcquireTimeout            = 30 * time.Second
	staleConversationLockRemoveTimeout        = 30 * time.Second
	conversationLockRetryInterval             = 10 * time.Millisecond
	transcriptSyncThrottle                    = 5 * time.Second
)

type customTitleFile struct {
	CustomTitle string `json:"customTitle"`
}

var (
	conversationLockProcessStartedAt = time.Now()
	conversationProcessLocksMu       sync.Mutex
	conversationProcessLocks         = make(map[string]*conversationProcessLock)
)

type conversationProcessLock struct {
	mu   sync.Mutex
	refs int
}

type cachedConversationEntries struct {
	contextVersion int64
	entries        []HistoryEntry
	cachedAt       time.Time
}

type ConversationFileStore struct {
	root               string
	cacheMu            sync.RWMutex
	entriesCache       map[string]cachedConversationEntries
	transcriptMu       sync.Mutex
	transcriptVersions map[string]int64
	lastTranscriptSync map[string]time.Time
	transcriptSyncWg   sync.WaitGroup
	// contextWrites và stateWrites đếm số lần ghi thật ra đĩa, dùng cho test chốt
	// bất biến "ranh giới model call không rewrite toàn bộ transcript".
	contextWrites atomic.Uint64
	stateWrites   atomic.Uint64
}

type conversationContextFile struct {
	SchemaVersion  int            `json:"schema_version"`
	ConversationID string         `json:"conversation_id"`
	Version        int64          `json:"version"`
	UpdatedAt      time.Time      `json:"updated_at"`
	Items          []HistoryEntry `json:"items"`
}

// NewConversationFileStore 创建 JSON history 文件存储。
func NewConversationFileStore(historyRoot string) *ConversationFileStore {
	return &ConversationFileStore{
		root:               strings.TrimSpace(historyRoot),
		entriesCache:       make(map[string]cachedConversationEntries),
		transcriptVersions: make(map[string]int64),
		lastTranscriptSync: make(map[string]time.Time),
	}
}

// WaitTranscriptSync 等待所有后台 transcript 同步任务完成，主要用于测试或需要确保落盘的时机。
func (store *ConversationFileStore) WaitTranscriptSync() {
	if store == nil {
		return
	}
	store.transcriptSyncWg.Wait()
}

func (store *ConversationFileStore) updateCacheLocked(conversationID string, contextVersion int64, entries []HistoryEntry) {
	if store == nil {
		return
	}
	store.cacheMu.Lock()
	defer store.cacheMu.Unlock()
	if store.entriesCache == nil {
		store.entriesCache = make(map[string]cachedConversationEntries)
	}
	if len(store.entriesCache) >= maxCachedConversations {
		var oldestID string
		var oldestTime time.Time
		for id, item := range store.entriesCache {
			if oldestID == "" || item.cachedAt.Before(oldestTime) {
				oldestID = id
				oldestTime = item.cachedAt
			}
		}
		if oldestID != "" && oldestID != conversationID {
			delete(store.entriesCache, oldestID)
		}
	}
	store.entriesCache[conversationID] = cachedConversationEntries{
		contextVersion: contextVersion,
		entries:        append([]HistoryEntry(nil), entries...),
		cachedAt:       time.Now(),
	}
}

func (store *ConversationFileStore) getCachedEntries(conversationID string, expectedContextVersion int64) ([]HistoryEntry, bool) {
	if store == nil || expectedContextVersion <= 0 {
		return nil, false
	}
	store.cacheMu.RLock()
	defer store.cacheMu.RUnlock()
	if store.entriesCache == nil {
		return nil, false
	}
	cached, ok := store.entriesCache[conversationID]
	if !ok || cached.contextVersion != expectedContextVersion {
		return nil, false
	}
	return append([]HistoryEntry(nil), cached.entries...), true
}

// contextMatchesDisk báo cho biết context.jsonl trên đĩa đã chứa đúng bản entries
// sắp ghi hay chưa. Cache entries luôn được nạp từ đĩa hoặc ghi ra đĩa, nên khi
// version và số entry cùng khớp thì nội dung trên đĩa cũng khớp. Transcript rỗng,
// file chưa tồn tại hoặc cache đã bị evict đều trả về false để an toàn ghi lại.
func (store *ConversationFileStore) contextMatchesDisk(conversationID string, contextVersion int64, entryCount int, jsonlExists bool) bool {
	if store == nil || !jsonlExists || contextVersion <= 0 {
		return false
	}
	store.cacheMu.RLock()
	defer store.cacheMu.RUnlock()
	cached, ok := store.entriesCache[conversationID]
	return ok && cached.contextVersion == contextVersion && len(cached.entries) == entryCount
}

// ContextWriteCount trả về số lần toàn bộ context.jsonl được ghi ra đĩa.
func (store *ConversationFileStore) ContextWriteCount() uint64 {
	if store == nil {
		return 0
	}
	return store.contextWrites.Load()
}

// StateWriteCount trả về số lần state.json được ghi ra đĩa.
func (store *ConversationFileStore) StateWriteCount() uint64 {
	if store == nil {
		return 0
	}
	return store.stateWrites.Load()
}

// HistoryDir 返回 history 根路径。
func (store *ConversationFileStore) HistoryDir() string {
	if store == nil {
		return ""
	}
	return store.root
}

// CreateConversation 确保指定会话对应的 state/context 文件存在并完成元数据初始化。
func (store *ConversationFileStore) CreateConversation(conversationID string, mode agentv1.AgentMode, parentConversationID string, parentToolCallID string, rootConversationID string) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	return store.mutateConversation(conversationID, true, func(conversation *ConversationFile) error {
		if strings.TrimSpace(conversation.ConversationID) != "" {
			if strings.TrimSpace(conversation.Mode) == "" {
				alias, err := modeAlias(mode)
				if err != nil {
					return err
				}
				conversation.Mode = alias
			}
			return nil
		}
		now := time.Now().UTC()
		normalizedConversationID := strings.TrimSpace(conversationID)
		if normalizedConversationID == "" {
			return fmt.Errorf("conversation_id is required")
		}
		conversation.SchemaVersion = conversationSchemaVersion
		conversation.ConversationID = normalizedConversationID
		conversation.RootConversationID = strings.TrimSpace(rootConversationID)
		if conversation.RootConversationID == "" {
			conversation.RootConversationID = normalizedConversationID
		}
		conversation.ParentConversationID = strings.TrimSpace(parentConversationID)
		conversation.ParentToolCallID = strings.TrimSpace(parentToolCallID)
		alias, err := modeAlias(mode)
		if err != nil {
			return err
		}
		conversation.Mode = alias
		conversation.CreatedAt = now
		conversation.UpdatedAt = now
		conversation.NextTurnSeq = 1
		conversation.NextEntrySeq = 1
		conversation.ContextVersion = 0
		conversation.CurrentLoopStatus = "idle"
		conversation.Entries = make([]HistoryEntry, 0, 16)
		return nil
	})
}

// LoadConversation 读取 state.json + context.json。
func (store *ConversationFileStore) LoadConversation(conversationID string) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	return store.mutateConversation(conversationID, false, nil)
}

// AppendEntries 把已经发生的语义事件追加到 context.json，并同步 state.json。
func (store *ConversationFileStore) AppendEntries(conversationID string, entries []HistoryEntry) (*ConversationFile, []HistoryEntry, error) {
	return store.AppendEntriesWithUpdate(conversationID, entries, nil)
}

// AppendEntriesWithUpdate 原子追加 context entries，并在同一把会话锁内更新 state metadata。
func (store *ConversationFileStore) AppendEntriesWithUpdate(conversationID string, entries []HistoryEntry, update func(*ConversationFile) error) (*ConversationFile, []HistoryEntry, error) {
	if store == nil {
		return nil, nil, fmt.Errorf("conversation file store is nil")
	}
	if len(entries) == 0 && update == nil {
		conversation, err := store.LoadConversation(conversationID)
		return conversation, nil, err
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return nil, nil, err
	}
	if err := os.MkdirAll(store.conversationDir(normalizedConversationID), 0o755); err != nil {
		return nil, nil, fmt.Errorf("create conversation directory: %w", err)
	}
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err != nil {
		return nil, nil, err
	}
	defer release()

	conversation, err := store.readConversationLocked(normalizedConversationID)
	if err != nil {
		return nil, nil, err
	}
	if conversation == nil {
		conversation = &ConversationFile{
			SchemaVersion:      conversationSchemaVersion,
			ConversationID:     normalizedConversationID,
			RootConversationID: normalizedConversationID,
			NextTurnSeq:        1,
			NextEntrySeq:       1,
			Entries:            make([]HistoryEntry, 0, 16),
			CreatedAt:          time.Now().UTC(),
		}
		alias, err := modeAlias(agentv1.AgentMode_AGENT_MODE_AGENT)
		if err != nil {
			return nil, nil, err
		}
		conversation.Mode = alias
	}
	assigned := appendEntriesInPlace(conversation, entries)
	if update != nil {
		if err := update(conversation); err != nil {
			return nil, nil, err
		}
	}
	deriveConversationLoopState(conversation)
	if err := store.appendConversationEntriesLocked(normalizedConversationID, conversation, assigned); err != nil {
		return nil, nil, err
	}
	return cloneConversationFile(conversation), assigned, nil
}

func (store *ConversationFileStore) SaveConversationWithEntries(conversationID string, source *ConversationFile, entries []HistoryEntry) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.conversationDir(normalizedConversationID), 0o755); err != nil {
		return nil, fmt.Errorf("create conversation directory: %w", err)
	}
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err != nil {
		return nil, err
	}
	defer release()

	conversation, err := store.readConversationLocked(normalizedConversationID)
	if err != nil {
		return nil, err
	}
	if conversation == nil {
		conversation = &ConversationFile{
			SchemaVersion:      conversationSchemaVersion,
			ConversationID:     normalizedConversationID,
			RootConversationID: normalizedConversationID,
			NextTurnSeq:        1,
			NextEntrySeq:       1,
			Entries:            make([]HistoryEntry, 0, len(entries)),
			CreatedAt:          time.Now().UTC(),
		}
	}
	mergeConversationMetadata(conversation, source)
	assigned := appendEntriesInPlace(conversation, resetEntrySequences(entries))
	deriveConversationLoopState(conversation)
	if err := store.appendConversationEntriesLocked(normalizedConversationID, conversation, assigned); err != nil {
		return nil, err
	}
	return cloneConversationFile(conversation), nil
}

// UpdateConversationMeta 更新 state.json；context.json 保持不变。
func (store *ConversationFileStore) UpdateConversationMeta(conversationID string, update func(*ConversationFile) error) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.conversationDir(normalizedConversationID), 0o755); err != nil {
		return nil, fmt.Errorf("create conversation directory: %w", err)
	}
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err != nil {
		return nil, err
	}
	defer release()

	conversation, err := store.readConversationLocked(normalizedConversationID)
	if err != nil {
		return nil, err
	}
	if conversation == nil {
		conversation = &ConversationFile{
			SchemaVersion:      conversationSchemaVersion,
			ConversationID:     normalizedConversationID,
			RootConversationID: normalizedConversationID,
			NextTurnSeq:        1,
			NextEntrySeq:       1,
			Entries:            make([]HistoryEntry, 0, 16),
			CreatedAt:          time.Now().UTC(),
		}
	}
	if update != nil {
		if err := update(conversation); err != nil {
			return nil, err
		}
	}
	if err := store.writeConversationMetaLocked(normalizedConversationID, conversation); err != nil {
		return nil, err
	}
	return cloneConversationFile(conversation), nil
}

// SyncConversationMetadata chỉ cập nhật metadata của hội thoại, không chép lại transcript.
// Khác với CreateConversation (đảm bảo tồn tại và khởi tạo), API này dùng cho hội thoại
// đã có khi cần ghi lại metadata ở ranh giới provider/turn. writeConversationLocked sẽ
// bỏ qua toàn bộ context.jsonl khi transcript không đổi, còn writeConversationMetaLocked
// bỏ qua ghi state.json khi nội dung trùng với bản vừa đọc từ đĩa.
func (store *ConversationFileStore) SyncConversationMetadata(conversationID string, update func(*ConversationFile) error) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	return store.mutateConversation(conversationID, true, update)
}

// ReplaceEntries 原子替换 context.json，并同步 state.json 中的 sequence/version 状态。
func (store *ConversationFileStore) ReplaceEntries(conversationID string, entries []HistoryEntry, update func(*ConversationFile) error) (*ConversationFile, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.conversationDir(normalizedConversationID), 0o755); err != nil {
		return nil, fmt.Errorf("create conversation directory: %w", err)
	}
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err != nil {
		return nil, err
	}
	defer release()

	conversation, err := store.readConversationLocked(normalizedConversationID)
	if err != nil {
		return nil, err
	}
	if conversation == nil {
		conversation = &ConversationFile{
			SchemaVersion:      conversationSchemaVersion,
			ConversationID:     normalizedConversationID,
			RootConversationID: normalizedConversationID,
			NextTurnSeq:        1,
			NextEntrySeq:       1,
			Entries:            make([]HistoryEntry, 0, len(entries)),
			CreatedAt:          time.Now().UTC(),
		}
	}
	conversation.Entries = nil
	conversation.NextEntrySeq = 1
	conversation.NextTurnSeq = 1
	appendEntriesInPlace(conversation, resetEntrySequences(entries))
	if update != nil {
		if err := update(conversation); err != nil {
			return nil, err
		}
	}
	deriveConversationLoopState(conversation)
	if err := store.writeConversationLocked(normalizedConversationID, conversation); err != nil {
		return nil, err
	}
	return cloneConversationFile(conversation), nil
}

// GetConversationSummary 返回轻量会话摘要。
func (store *ConversationFileStore) GetConversationSummary(conversationID string) (ConversationSummary, error) {
	conversation, err := store.LoadConversation(conversationID)
	if err != nil || conversation == nil {
		return ConversationSummary{}, err
	}
	return ConversationSummary{
		ConversationID: conversation.ConversationID,
		Mode:           conversation.Mode,
		EntriesCount:   len(conversation.Entries),
		NextTurnSeq:    conversation.NextTurnSeq,
		NextEntrySeq:   conversation.NextEntrySeq,
		UpdatedAt:      conversation.UpdatedAt,
	}, nil
}

// ListConversationIDs 返回 history 根目录下包含 state/context 的 conversation id。
func (store *ConversationFileStore) ListConversationIDs() ([]string, error) {
	if store == nil {
		return nil, fmt.Errorf("conversation file store is nil")
	}
	entries, err := os.ReadDir(store.root)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("scan history directory: %w", err)
	}
	ids := make([]string, 0, len(entries))
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		conversationID := strings.TrimSpace(entry.Name())
		if conversationID == "" {
			continue
		}
		if ok, err := fileExists(store.statePath(conversationID)); err != nil {
			return nil, err
		} else if ok {
			ids = append(ids, conversationID)
		}
	}
	sort.Strings(ids)
	return ids, nil
}

// UpdateConversationTitle 更新会话标题，保存到 state.json 并生成 custom-title.json / custom_title.json。
func (store *ConversationFileStore) UpdateConversationTitle(conversationID string, title string, onlyIfEmpty bool) error {
	if store == nil {
		return fmt.Errorf("conversation file store is nil")
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return err
	}
	cleanTitle := strings.TrimSpace(title)
	if cleanTitle == "" {
		return nil
	}

	updated, err := store.UpdateConversationMeta(normalizedConversationID, func(conversation *ConversationFile) error {
		if onlyIfEmpty && strings.TrimSpace(conversation.Title) != "" {
			return nil
		}
		conversation.Title = cleanTitle
		conversation.Name = cleanTitle
		return nil
	})
	if err != nil {
		return fmt.Errorf("update conversation meta: %w", err)
	}
	if updated == nil || (onlyIfEmpty && strings.TrimSpace(updated.Title) != cleanTitle) {
		return nil
	}

	dir := store.conversationDir(normalizedConversationID)
	payload := customTitleFile{CustomTitle: cleanTitle}

	hyphenPath := filepath.Join(dir, conversationCustomTitleHyphenFileName)
	if err := writeJSONFileAtomic(hyphenPath, payload); err != nil {
		return fmt.Errorf("write %s: %w", conversationCustomTitleHyphenFileName, err)
	}

	underscorePath := filepath.Join(dir, conversationCustomTitleUnderscoreFileName)
	if err := writeJSONFileAtomic(underscorePath, payload); err != nil {
		return fmt.Errorf("write %s: %w", conversationCustomTitleUnderscoreFileName, err)
	}

	return nil
}

// DeleteConversation 删除指定会话的全部本地持久化数据。
func (store *ConversationFileStore) DeleteConversation(conversationID string) error {
	if store == nil {
		return fmt.Errorf("conversation file store is nil")
	}
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return err
	}
	dir := store.conversationDir(normalizedConversationID)
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err == nil {
		defer release()
	}

	store.cacheMu.Lock()
	if store.entriesCache != nil {
		delete(store.entriesCache, normalizedConversationID)
	}
	store.cacheMu.Unlock()

	store.transcriptMu.Lock()
	if store.transcriptVersions != nil {
		delete(store.transcriptVersions, normalizedConversationID)
	}
	if store.lastTranscriptSync != nil {
		delete(store.lastTranscriptSync, normalizedConversationID)
	}
	store.transcriptMu.Unlock()

	if err := os.RemoveAll(dir); err != nil && !errors.Is(err, os.ErrNotExist) {
		return fmt.Errorf("delete conversation directory %s: %w", dir, err)
	}
	return nil
}

func (store *ConversationFileStore) mutateConversation(conversationID string, createIfMissing bool, update func(*ConversationFile) error) (*ConversationFile, error) {
	normalizedConversationID, err := validateConversationID(conversationID)
	if err != nil {
		return nil, err
	}
	if err := os.MkdirAll(store.conversationDir(normalizedConversationID), 0o755); err != nil {
		return nil, fmt.Errorf("create conversation directory: %w", err)
	}
	release, err := acquireConversationLock(store.lockPath(normalizedConversationID))
	if err != nil {
		return nil, err
	}
	defer release()

	conversation, err := store.readConversationLocked(normalizedConversationID)
	if err != nil {
		return nil, err
	}
	if conversation == nil {
		if !createIfMissing {
			return nil, nil
		}
		conversation = &ConversationFile{
			SchemaVersion:      conversationSchemaVersion,
			ConversationID:     normalizedConversationID,
			RootConversationID: normalizedConversationID,
			NextTurnSeq:        1,
			NextEntrySeq:       1,
			Entries:            make([]HistoryEntry, 0, 16),
			CreatedAt:          time.Now().UTC(),
		}
	}
	if update == nil {
		return cloneConversationFile(conversation), nil
	}
	if err := update(conversation); err != nil {
		return nil, err
	}
	deriveConversationLoopState(conversation)
	if err := store.writeConversationLocked(normalizedConversationID, conversation); err != nil {
		return nil, err
	}
	return cloneConversationFile(conversation), nil
}

func (store *ConversationFileStore) readConversationLocked(conversationID string) (*ConversationFile, error) {
	stateBody, err := os.ReadFile(store.statePath(conversationID))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("read conversation state: %w", err)
	}
	var conversation ConversationFile
	if err := json.Unmarshal(stateBody, &conversation); err != nil {
		return nil, fmt.Errorf("decode conversation state %q: %w", conversationID, err)
	}
	conversation.stateRaw = stateBody
	context, err := store.readContextLocked(conversationID, conversation.ContextVersion)
	if err != nil {
		return nil, err
	}
	conversation.Entries = context
	normalizeLoadedConversation(conversationID, &conversation)
	return &conversation, nil
}

func (store *ConversationFileStore) readContextLocked(conversationID string, expectedContextVersion int64) ([]HistoryEntry, error) {
	if entries, hit := store.getCachedEntries(conversationID, expectedContextVersion); hit {
		return entries, nil
	}

	jsonlPath := store.contextJSONLPath(conversationID)
	if ok, _ := fileExists(jsonlPath); ok {
		entries, err := readContextJSONL(jsonlPath)
		if err != nil {
			return nil, err
		}
		version := expectedContextVersion
		if version <= 0 {
			version = contextVersionForEntries(entries)
		}
		store.updateCacheLocked(conversationID, version, entries)
		return entries, nil
	}

	legacyPath := store.contextPath(conversationID)
	if ok, _ := fileExists(legacyPath); ok {
		entries, err := readContextLegacyJSON(legacyPath)
		if err != nil {
			return nil, err
		}
		version := expectedContextVersion
		if version <= 0 {
			version = contextVersionForEntries(entries)
		}
		store.updateCacheLocked(conversationID, version, entries)
		return entries, nil
	}

	return make([]HistoryEntry, 0, 16), nil
}

func (store *ConversationFileStore) appendConversationEntriesLocked(conversationID string, conversation *ConversationFile, assigned []HistoryEntry) error {
	if conversation == nil {
		return fmt.Errorf("conversation is nil")
	}
	normalizeLoadedConversation(conversationID, conversation)

	jsonlPath := store.contextJSONLPath(conversationID)
	jsonlExists, _ := fileExists(jsonlPath)

	if jsonlExists && len(assigned) > 0 {
		if err := appendContextJSONL(jsonlPath, assigned); err != nil {
			return err
		}
		_ = os.Remove(store.contextPath(conversationID))
	} else if !jsonlExists {
		if err := writeContextJSONLAtomic(jsonlPath, conversation.Entries); err != nil {
			return err
		}
		_ = os.Remove(store.contextPath(conversationID))
	}

	store.updateCacheLocked(conversationID, conversation.ContextVersion, conversation.Entries)
	if err := store.writeConversationMetaLocked(conversationID, conversation); err != nil {
		return err
	}
	store.syncCursorTranscriptBestEffort(conversationID, conversation)
	return nil
}

func (store *ConversationFileStore) writeConversationLocked(conversationID string, conversation *ConversationFile) error {
	if conversation == nil {
		return fmt.Errorf("conversation is nil")
	}
	normalizeLoadedConversation(conversationID, conversation)
	// Transcript chỉ cần ghi lại khi nội dung thực sự đổi. Ranh giới model call chỉ
	// cập nhật metadata nên nếu ghi lại ở đây sẽ tốn I/O tỉ lệ với kích thước
	// context.jsonl (đã đo ~72ms mỗi 16MB).
	jsonlPath := store.contextJSONLPath(conversationID)
	jsonlExists, _ := fileExists(jsonlPath)
	if !store.contextMatchesDisk(conversationID, conversation.ContextVersion, len(conversation.Entries), jsonlExists) {
		if err := store.writeContextLocked(conversationID, conversation); err != nil {
			return err
		}
		store.updateCacheLocked(conversationID, conversation.ContextVersion, conversation.Entries)
	}
	if err := store.writeConversationMetaLocked(conversationID, conversation); err != nil {
		return err
	}
	store.syncCursorTranscriptBestEffort(conversationID, conversation)
	return nil
}

func (store *ConversationFileStore) writeConversationMetaLocked(conversationID string, conversation *ConversationFile) error {
	if conversation == nil {
		return fmt.Errorf("conversation is nil")
	}
	currentLoopID := conversation.CurrentLoopID
	currentLoopStatus := conversation.CurrentLoopStatus
	currentRequestID := conversation.CurrentRequestID
	currentTurnSeq := conversation.CurrentTurnSeq
	normalizeLoadedConversation(conversationID, conversation)
	if strings.TrimSpace(currentLoopStatus) != "" && (strings.TrimSpace(currentRequestID) == "" || conversationHasRequestEntry(conversation.Entries, currentRequestID, currentTurnSeq)) {
		conversation.CurrentLoopID = currentLoopID
		conversation.CurrentLoopStatus = currentLoopStatus
		conversation.CurrentRequestID = currentRequestID
		conversation.CurrentTurnSeq = currentTurnSeq
	}
	if err := refreshConversationRuntimeState(conversation); err != nil {
		return err
	}
	metadata := cloneConversationMetadata(conversation)
	metadata.SchemaVersion = conversationSchemaVersion
	metadata.ContextVersion = contextVersionForEntries(conversation.Entries)
	data, err := marshalJSONFilePayload(metadata, true)
	if err != nil {
		return err
	}
	// Ranh giới model call cập nhật metadata nhiều lần liên tiếp với cùng nội dung.
	// So với byte vừa đọc của state.json trong chính lượt đọc-sửa-ghi này để bỏ qua
	// lần ghi trùng, nhờ vậy không lấy file lock và không temp+rename.
	written := make([]byte, 0, len(data)+1)
	written = append(written, data...)
	written = append(written, '\n')
	if bytes.Equal(written, conversation.stateRaw) {
		return nil
	}
	store.stateWrites.Add(1)
	if err := writeJSONFileAtomicBytes(store.statePath(conversationID), data); err != nil {
		return err
	}
	// Từ lúc này nội dung trên đĩa chính là `written`.
	conversation.stateRaw = written
	return nil
}

func (store *ConversationFileStore) writeContextLocked(conversationID string, conversation *ConversationFile) error {
	store.contextWrites.Add(1)
	jsonlPath := store.contextJSONLPath(conversationID)
	if err := writeContextJSONLAtomic(jsonlPath, conversation.Entries); err != nil {
		return err
	}
	_ = os.Remove(store.contextPath(conversationID))
	return nil
}

func readContextJSONL(path string) ([]HistoryEntry, error) {
	file, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make([]HistoryEntry, 0, 16), nil
		}
		return nil, fmt.Errorf("open conversation context jsonl: %w", err)
	}
	defer file.Close()

	reader := bufio.NewReaderSize(file, 256*1024)
	entries := make([]HistoryEntry, 0, 32)
	lineNum := 0
	for {
		line, readErr := reader.ReadBytes('\n')
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) > 0 {
			lineNum++
			var entry HistoryEntry
			if jsonErr := json.Unmarshal(trimmed, &entry); jsonErr != nil {
				// Torn-write safety: if at EOF or reading has finished, drop incomplete trailing line
				if readErr != nil && (errors.Is(readErr, io.EOF) || errors.Is(readErr, io.ErrUnexpectedEOF)) {
					break
				}
				if _, peekErr := reader.Peek(1); peekErr != nil {
					break
				}
				continue
			}
			entries = append(entries, entry)
		}
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				break
			}
			return entries, fmt.Errorf("read conversation context jsonl at line %d: %w", lineNum, readErr)
		}
	}
	return entries, nil
}

func readContextLegacyJSON(path string) ([]HistoryEntry, error) {
	body, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return make([]HistoryEntry, 0, 16), nil
		}
		return nil, fmt.Errorf("read conversation legacy context: %w", err)
	}
	var context conversationContextFile
	if err := json.Unmarshal(body, &context); err != nil {
		return nil, fmt.Errorf("decode conversation legacy context: %w", err)
	}
	return append([]HistoryEntry(nil), context.Items...), nil
}

func writeContextJSONLAtomic(path string, entries []HistoryEntry) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	file, tempPath, err := openUniqueArtifactTempFile(path)
	if err != nil {
		return fmt.Errorf("open temp file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tempPath)
		}
	}()

	writer := bufio.NewWriterSize(file, 256*1024)
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			_ = file.Close()
			return fmt.Errorf("marshal entry: %w", err)
		}
		if _, err := writer.Write(data); err != nil {
			_ = file.Close()
			return fmt.Errorf("write entry json: %w", err)
		}
		if err := writer.WriteByte('\n'); err != nil {
			_ = file.Close()
			return fmt.Errorf("write newline: %w", err)
		}
	}
	if err := writer.Flush(); err != nil {
		_ = file.Close()
		return fmt.Errorf("flush temp file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := renameArtifactTempFile(tempPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	renamed = true
	return syncDirectory(filepath.Dir(path))
}

func appendContextJSONL(path string, entries []HistoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	file, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return fmt.Errorf("open append context jsonl: %w", err)
	}
	defer file.Close()

	writer := bufio.NewWriterSize(file, 64*1024)
	for _, entry := range entries {
		data, err := json.Marshal(entry)
		if err != nil {
			return fmt.Errorf("marshal entry: %w", err)
		}
		if _, err := writer.Write(data); err != nil {
			return fmt.Errorf("write entry json: %w", err)
		}
		if err := writer.WriteByte('\n'); err != nil {
			return fmt.Errorf("write newline: %w", err)
		}
	}
	if err := writer.Flush(); err != nil {
		return fmt.Errorf("flush append context jsonl: %w", err)
	}
	return file.Sync()
}

func conversationTranscriptSyncReady(conversation *ConversationFile) bool {
	if conversation == nil {
		return false
	}
	switch strings.TrimSpace(conversation.CurrentLoopStatus) {
	case "running", "waiting_tool", "checkpointing":
		return conversationHasCompletedTurnBefore(conversation.Entries, conversation.CurrentTurnSeq)
	default:
		return true
	}
}

func conversationHasCompletedTurnBefore(entries []HistoryEntry, currentTurnSeq int64) bool {
	if currentTurnSeq <= 0 {
		return false
	}
	for _, entry := range entries {
		if entry.TurnSeq <= 0 || entry.TurnSeq >= currentTurnSeq {
			continue
		}
		if _, ok := cursorTranscriptTurnStatus(entry); ok {
			return true
		}
	}
	return false
}

func conversationIsAtTerminalTurn(conversation *ConversationFile) bool {
	if conversation == nil {
		return true
	}
	switch strings.TrimSpace(conversation.CurrentLoopStatus) {
	case "idle", "completed", "failed", "canceled":
		return true
	}
	if len(conversation.Entries) > 0 {
		last := conversation.Entries[len(conversation.Entries)-1]
		if strings.TrimSpace(last.Kind) == "metadata" {
			var payload metadataPayload
			if err := json.Unmarshal(last.Payload, &payload); err == nil {
				switch strings.TrimSpace(payload.Type) {
				case "turn_completed", "provider_error", "failed", "control":
					return true
				}
			}
		}
	}
	return false
}

func (store *ConversationFileStore) syncCursorTranscriptBestEffort(conversationID string, conversation *ConversationFile) {
	if store == nil || conversation == nil || !conversationTranscriptSyncReady(conversation) {
		return
	}
	folder := normalizeAgentTranscriptsFolder(conversation.AgentTranscriptsFolder)
	if folder == "" {
		return
	}

	now := time.Now()
	isTerminal := conversationIsAtTerminalTurn(conversation)

	store.transcriptMu.Lock()
	if store.lastTranscriptSync == nil {
		store.lastTranscriptSync = make(map[string]time.Time)
	}
	if !isTerminal {
		if lastSync, ok := store.lastTranscriptSync[conversationID]; ok && now.Sub(lastSync) < transcriptSyncThrottle {
			store.transcriptMu.Unlock()
			return
		}
	}
	store.lastTranscriptSync[conversationID] = now
	store.transcriptMu.Unlock()

	snapshot := cloneConversationFile(conversation)
	targetVersion := snapshot.ContextVersion

	store.transcriptSyncWg.Add(1)
	go func() {
		defer store.transcriptSyncWg.Done()

		store.transcriptMu.Lock()
		defer store.transcriptMu.Unlock()

		if store.transcriptVersions == nil {
			store.transcriptVersions = make(map[string]int64)
		}
		if lastVersion, exists := store.transcriptVersions[conversationID]; exists && targetVersion < lastVersion {
			return
		}

		if err := store.syncCursorTranscript(conversationID, snapshot, folder); err != nil {
			log.Printf("forwarder transcript sync failed conversation_id=%s err=%v", strings.TrimSpace(conversationID), err)
			return
		}
		store.transcriptVersions[conversationID] = targetVersion
	}()
}

func (store *ConversationFileStore) syncCursorTranscript(conversationID string, conversation *ConversationFile, transcriptsFolder string) error {
	if store == nil || conversation == nil {
		return nil
	}
	path, err := cursorTranscriptPath(transcriptsFolder, conversationID)
	if err != nil {
		return err
	}
	data, err := projectCursorTranscriptJSONLWithLatestStatus(conversation, true)
	if err != nil {
		return err
	}
	if len(data) == 0 {
		return nil
	}
	data = preserveCursorAppendedTurnEnded(path, data)
	return writeCursorTranscriptAtomic(path, data)
}

func contextVersionForEntries(entries []HistoryEntry) int64 {
	var version int64
	for _, entry := range entries {
		if entry.Seq > version {
			version = entry.Seq
		}
	}
	return version
}

func deriveConversationLoopState(conversation *ConversationFile) {
	if conversation == nil {
		return
	}
	conversation.SchemaVersion = conversationSchemaVersion
	conversation.ContextVersion = contextVersionForEntries(conversation.Entries)
	fallbackStatus := firstNonEmpty(strings.TrimSpace(conversation.CurrentLoopStatus), "idle")
	requestID := strings.TrimSpace(conversation.CurrentRequestID)
	turnSeq := conversation.CurrentTurnSeq
	if requestID != "" && !conversationHasRequestEntry(conversation.Entries, requestID, turnSeq) {
		requestID = ""
		turnSeq = 0
		fallbackStatus = "idle"
	}
	for index := len(conversation.Entries) - 1; index >= 0; index-- {
		entry := conversation.Entries[index]
		if strings.TrimSpace(entry.RequestID) == "" {
			continue
		}
		if requestID == "" {
			requestID = strings.TrimSpace(entry.RequestID)
			turnSeq = entry.TurnSeq
		}
		break
	}
	status := deriveRequestLoopStatus(conversation.Entries, requestID, turnSeq, fallbackStatus)
	conversation.CurrentRequestID = requestID
	conversation.CurrentTurnSeq = turnSeq
	if requestID != "" {
		conversation.CurrentLoopID = fmt.Sprintf("%d:%s", turnSeq, requestID)
	}
	conversation.CurrentLoopStatus = status
}

func conversationHasRequestEntry(entries []HistoryEntry, requestID string, turnSeq int64) bool {
	requestID = strings.TrimSpace(requestID)
	if requestID == "" {
		return false
	}
	for _, entry := range entries {
		if strings.TrimSpace(entry.RequestID) != requestID {
			continue
		}
		if turnSeq > 0 && entry.TurnSeq > 0 && entry.TurnSeq != turnSeq {
			continue
		}
		return true
	}
	return false
}

func deriveRequestLoopStatus(entries []HistoryEntry, requestID string, turnSeq int64, fallbackStatus string) string {
	if strings.TrimSpace(requestID) == "" {
		return firstNonEmpty(strings.TrimSpace(fallbackStatus), "idle")
	}
	openToolCalls := make(map[string]struct{})
	terminalStatus := ""
	seenActivity := false
	for _, entry := range entries {
		if strings.TrimSpace(entry.RequestID) != strings.TrimSpace(requestID) {
			continue
		}
		if turnSeq > 0 && entry.TurnSeq > 0 && entry.TurnSeq != turnSeq {
			continue
		}
		switch strings.TrimSpace(entry.Kind) {
		case "tool_call":
			seenActivity = true
			toolCallID := historyEntryToolCallID(entry)
			if toolCallID == "" {
				toolCallID = fmt.Sprintf("entry:%d", entry.Seq)
			}
			openToolCalls[toolCallID] = struct{}{}
		case "tool_result", "assistant_text", "prompt_context", "request_context", "user_message":
			seenActivity = true
			if strings.TrimSpace(entry.Kind) == "tool_result" {
				if toolCallID := historyEntryToolCallID(entry); toolCallID != "" {
					delete(openToolCalls, toolCallID)
				}
			}
		case "metadata":
			var payload metadataPayload
			if err := json.Unmarshal(entry.Payload, &payload); err == nil {
				switch strings.TrimSpace(payload.Type) {
				case "turn_completed":
					terminalStatus = "completed"
				case "provider_error":
					terminalStatus = "provider_error"
				case "failed":
					terminalStatus = "failed"
				case "control":
					if strings.TrimSpace(readStringValue(payload.Value["status"])) == "canceled" {
						terminalStatus = "canceled"
					}
				case "run_request":
					seenActivity = true
				}
			}
		}
	}
	if terminalStatus != "" {
		return terminalStatus
	}
	if len(openToolCalls) > 0 {
		return "waiting_tool"
	}
	if seenActivity {
		return "running"
	}
	return firstNonEmpty(strings.TrimSpace(fallbackStatus), "idle")
}

func (store *ConversationFileStore) conversationDir(conversationID string) string {
	return filepath.Join(store.root, conversationID)
}

func (store *ConversationFileStore) statePath(conversationID string) string {
	return filepath.Join(store.conversationDir(conversationID), conversationStateFileName)
}

func (store *ConversationFileStore) contextPath(conversationID string) string {
	return filepath.Join(store.conversationDir(conversationID), conversationContextFileName)
}

func (store *ConversationFileStore) contextJSONLPath(conversationID string) string {
	return filepath.Join(store.conversationDir(conversationID), conversationContextJSONLFileName)
}

func (store *ConversationFileStore) lockPath(conversationID string) string {
	return filepath.Join(store.conversationDir(conversationID), "conversation.lock")
}

func appendEntriesInPlace(conversation *ConversationFile, entries []HistoryEntry) []HistoryEntry {
	if conversation == nil || len(entries) == 0 {
		return nil
	}
	now := time.Now().UTC()
	assigned := make([]HistoryEntry, 0, len(entries))
	existingIdempotencyKeys := make(map[string]struct{})
	for _, existing := range conversation.Entries {
		if key := strings.TrimSpace(existing.IdempotencyKey); key != "" {
			existingIdempotencyKeys[key] = struct{}{}
		}
	}
	maxTurnSeq := conversation.NextTurnSeq - 1
	for _, entry := range entries {
		next := entry
		if key := strings.TrimSpace(next.IdempotencyKey); key != "" {
			if _, exists := existingIdempotencyKeys[key]; exists {
				continue
			}
			existingIdempotencyKeys[key] = struct{}{}
		}
		if next.CreatedAt.IsZero() {
			next.CreatedAt = now
		}
		if next.Seq <= 0 {
			next.Seq = conversation.NextEntrySeq
			conversation.NextEntrySeq++
		} else if next.Seq >= conversation.NextEntrySeq {
			conversation.NextEntrySeq = next.Seq + 1
		}
		if next.TurnSeq > maxTurnSeq {
			maxTurnSeq = next.TurnSeq
		}
		conversation.Entries = append(conversation.Entries, next)
		assigned = append(assigned, next)
	}
	if maxTurnSeq+1 > conversation.NextTurnSeq {
		conversation.NextTurnSeq = maxTurnSeq + 1
	}
	if conversation.CreatedAt.IsZero() {
		conversation.CreatedAt = now
	}
	conversation.UpdatedAt = now
	conversation.ContextVersion = contextVersionForEntries(conversation.Entries)
	return assigned
}

func mergeConversationMetadata(target *ConversationFile, source *ConversationFile) {
	if target == nil || source == nil {
		return
	}
	if strings.TrimSpace(source.ConversationID) != "" {
		target.ConversationID = strings.TrimSpace(source.ConversationID)
	}
	if strings.TrimSpace(source.RootConversationID) != "" {
		target.RootConversationID = strings.TrimSpace(source.RootConversationID)
	}
	target.ParentConversationID = strings.TrimSpace(source.ParentConversationID)
	target.ParentToolCallID = strings.TrimSpace(source.ParentToolCallID)
	if strings.TrimSpace(source.Title) != "" {
		target.Title = strings.TrimSpace(source.Title)
	}
	if strings.TrimSpace(source.Name) != "" {
		target.Name = strings.TrimSpace(source.Name)
	}
	target.SubagentTypeName = strings.TrimSpace(source.SubagentTypeName)
	if folder := normalizeAgentTranscriptsFolder(source.AgentTranscriptsFolder); folder != "" {
		target.AgentTranscriptsFolder = folder
	}
	if strings.TrimSpace(source.Mode) != "" {
		target.Mode = strings.TrimSpace(source.Mode)
	}
	target.TokenDetailsUsedTokens = source.TokenDetailsUsedTokens
	if source.TokenDetailsMaxTokens > 0 {
		target.TokenDetailsMaxTokens = source.TokenDetailsMaxTokens
	}
	target.AutoCompactionPending = source.AutoCompactionPending
	target.AutoCompactionPromptTokens = source.AutoCompactionPromptTokens
	target.AutoCompactionReserveTokens = source.AutoCompactionReserveTokens
	target.AutoCompactionTriggeredAt = source.AutoCompactionTriggeredAt
	target.AutoCompactionSourceModelCallID = source.AutoCompactionSourceModelCallID
	target.CurrentPlanText = source.CurrentPlanText
	if len(source.WorkspacePaths) > 0 {
		target.WorkspacePaths = cloneStringSlice(source.WorkspacePaths)
	}
	target.CurrentPlans = clonePlanRegistryEntries(source.CurrentPlans)
	target.CurrentTodos = cloneTodoItems(source.CurrentTodos)
	target.MCPToolServers = cloneStringMap(source.MCPToolServers)
	target.MCPToolDefinitionPaths = cloneStringMap(source.MCPToolDefinitionPaths)
	target.ImportedTurnIDs = cloneByteSlices(source.ImportedTurnIDs)
	target.LatestRequestPrefix = cloneConversationRequestPrefix(source.LatestRequestPrefix)
	target.LastProviderCall = cloneConversationProviderCall(source.LastProviderCall)
	if !source.CreatedAt.IsZero() && (target.CreatedAt.IsZero() || source.CreatedAt.Before(target.CreatedAt)) {
		target.CreatedAt = source.CreatedAt
	}
	if !source.UpdatedAt.IsZero() && source.UpdatedAt.After(target.UpdatedAt) {
		target.UpdatedAt = source.UpdatedAt
	}
	if source.NextTurnSeq > target.NextTurnSeq {
		target.NextTurnSeq = source.NextTurnSeq
	}
	if source.NextEntrySeq > target.NextEntrySeq {
		target.NextEntrySeq = source.NextEntrySeq
	}
	target.CurrentLoopID = strings.TrimSpace(source.CurrentLoopID)
	target.CurrentLoopStatus = strings.TrimSpace(source.CurrentLoopStatus)
	target.CurrentRequestID = strings.TrimSpace(source.CurrentRequestID)
	target.CurrentTurnSeq = source.CurrentTurnSeq
}

func normalizeLoadedConversation(conversationID string, conversation *ConversationFile) {
	if conversation == nil {
		return
	}
	conversation.SchemaVersion = conversationSchemaVersion
	if strings.TrimSpace(conversation.ConversationID) == "" {
		conversation.ConversationID = conversationID
	}
	if strings.TrimSpace(conversation.RootConversationID) == "" {
		conversation.RootConversationID = conversation.ConversationID
	}
	if conversation.NextTurnSeq <= 0 {
		conversation.NextTurnSeq = 1
	}
	if conversation.NextEntrySeq <= 0 {
		conversation.NextEntrySeq = 1
	}
	if conversation.Entries == nil {
		conversation.Entries = make([]HistoryEntry, 0, 16)
	}
	conversation.AgentTranscriptsFolder = normalizeAgentTranscriptsFolder(conversation.AgentTranscriptsFolder)
	if conversation.AgentTranscriptsFolder == "" {
		conversation.AgentTranscriptsFolder = agentTranscriptsFolderFromEntries(conversation.Entries)
	}
	for _, entry := range conversation.Entries {
		if entry.Seq >= conversation.NextEntrySeq {
			conversation.NextEntrySeq = entry.Seq + 1
		}
		if entry.TurnSeq >= conversation.NextTurnSeq {
			conversation.NextTurnSeq = entry.TurnSeq + 1
		}
		if conversation.CreatedAt.IsZero() || (!entry.CreatedAt.IsZero() && entry.CreatedAt.Before(conversation.CreatedAt)) {
			conversation.CreatedAt = entry.CreatedAt
		}
		if !entry.CreatedAt.IsZero() && entry.CreatedAt.After(conversation.UpdatedAt) {
			conversation.UpdatedAt = entry.CreatedAt
		}
	}
	if conversation.CreatedAt.IsZero() {
		conversation.CreatedAt = time.Now().UTC()
	}
	if conversation.UpdatedAt.IsZero() {
		conversation.UpdatedAt = conversation.CreatedAt
	}
	deriveConversationLoopState(conversation)
}

func validateConversationID(conversationID string) (string, error) {
	normalized := strings.TrimSpace(conversationID)
	if normalized == "" {
		return "", fmt.Errorf("conversation_id is required")
	}
	if strings.Contains(normalized, "/") || strings.Contains(normalized, string(os.PathSeparator)) {
		return "", fmt.Errorf("conversation_id must not contain path separators")
	}
	return normalized, nil
}

func writeJSONFileAtomic(path string, payload any) error {
	return writeJSONFileAtomicWithIndent(path, payload, true)
}

func writeJSONFileAtomicCompact(path string, payload any) error {
	return writeJSONFileAtomicWithIndent(path, payload, false)
}

func writeJSONFileAtomicWithIndent(path string, payload any, indent bool) error {
	data, err := marshalJSONFilePayload(payload, indent)
	if err != nil {
		return err
	}
	return writeJSONFileAtomicBytes(path, data)
}

// marshalJSONFilePayload serialize payload đúng như cách writeJSONFileAtomicBytes
// ghi ra đĩa, để fingerprint tính trên cùng một chuỗi byte.
func marshalJSONFilePayload(payload any, indent bool) ([]byte, error) {
	data, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal json: %w", err)
	}
	if indent {
		var pretty bytes.Buffer
		if err := json.Indent(&pretty, data, "", "  "); err == nil {
			data = pretty.Bytes()
		}
	}
	return data, nil
}

// writeJSONFileAtomicBytes ghi payload đã serialize bằng cơ chế temp + rename.
func writeJSONFileAtomicBytes(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return fmt.Errorf("create parent directory: %w", err)
	}
	file, tempPath, err := openUniqueArtifactTempFile(path)
	if err != nil {
		return fmt.Errorf("open temp file: %w", err)
	}
	renamed := false
	defer func() {
		if !renamed {
			_ = os.Remove(tempPath)
		}
	}()
	if _, err := file.Write(append(data, '\n')); err != nil {
		file.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := file.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := renameArtifactTempFile(tempPath, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	renamed = true
	return syncDirectory(filepath.Dir(path))
}

func fileExists(path string) (bool, error) {
	_, err := os.Stat(path)
	if err == nil {
		return true, nil
	}
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}
	return false, err
}

func cloneConversationFile(conversation *ConversationFile) *ConversationFile {
	if conversation == nil {
		return nil
	}
	cloned := *conversation
	cloned.CurrentPlans = clonePlanRegistryEntries(conversation.CurrentPlans)
	cloned.CurrentTodos = cloneTodoItems(conversation.CurrentTodos)
	cloned.MCPToolServers = cloneStringMap(conversation.MCPToolServers)
	cloned.MCPToolDefinitionPaths = cloneStringMap(conversation.MCPToolDefinitionPaths)
	cloned.ImportedTurnIDs = cloneByteSlices(conversation.ImportedTurnIDs)
	cloned.WorkspacePaths = cloneStringSlice(conversation.WorkspacePaths)
	cloned.LatestRequestPrefix = cloneConversationRequestPrefix(conversation.LatestRequestPrefix)
	cloned.LastProviderCall = cloneConversationProviderCall(conversation.LastProviderCall)
	cloned.Entries = append([]HistoryEntry(nil), conversation.Entries...)
	return &cloned
}

func cloneConversationMetadata(conversation *ConversationFile) *ConversationFile {
	if conversation == nil {
		return nil
	}
	cloned := *conversation
	cloned.CurrentPlans = clonePlanRegistryEntries(conversation.CurrentPlans)
	cloned.CurrentTodos = cloneTodoItems(conversation.CurrentTodos)
	cloned.MCPToolServers = cloneStringMap(conversation.MCPToolServers)
	cloned.MCPToolDefinitionPaths = cloneStringMap(conversation.MCPToolDefinitionPaths)
	cloned.ImportedTurnIDs = cloneByteSlices(conversation.ImportedTurnIDs)
	cloned.WorkspacePaths = cloneStringSlice(conversation.WorkspacePaths)
	cloned.LatestRequestPrefix = cloneConversationRequestPrefix(conversation.LatestRequestPrefix)
	cloned.LastProviderCall = cloneConversationProviderCall(conversation.LastProviderCall)
	cloned.Entries = nil
	return &cloned
}

func cloneConversationRequestPrefix(prefix *ConversationRequestPrefix) *ConversationRequestPrefix {
	if prefix == nil {
		return nil
	}
	cloned := *prefix
	return &cloned
}

func cloneConversationProviderCall(call *ConversationProviderCall) *ConversationProviderCall {
	if call == nil {
		return nil
	}
	cloned := *call
	return &cloned
}

func cloneByteSlices(items [][]byte) [][]byte {
	if len(items) == 0 {
		return nil
	}
	cloned := make([][]byte, 0, len(items))
	for _, item := range items {
		cloned = append(cloned, append([]byte(nil), item...))
	}
	return cloned
}

func cloneStringSlice(items []string) []string {
	if len(items) == 0 {
		return nil
	}
	return append([]string(nil), items...)
}

func acquireConversationLock(lockPath string) (func(), error) {
	releaseProcessLock := acquireConversationProcessLock(lockPath)
	releaseFileLock, err := acquireConversationFileLock(lockPath)
	if err != nil {
		releaseProcessLock()
		return nil, err
	}
	return func() {
		releaseFileLock()
		releaseProcessLock()
	}, nil
}

func acquireConversationProcessLock(lockPath string) func() {
	key := filepath.Clean(lockPath)
	conversationProcessLocksMu.Lock()
	lock := conversationProcessLocks[key]
	if lock == nil {
		lock = &conversationProcessLock{}
		conversationProcessLocks[key] = lock
	}
	lock.refs++
	conversationProcessLocksMu.Unlock()

	lock.mu.Lock()
	return func() {
		lock.mu.Unlock()
		conversationProcessLocksMu.Lock()
		lock.refs--
		if lock.refs <= 0 {
			delete(conversationProcessLocks, key)
		}
		conversationProcessLocksMu.Unlock()
	}
}

func acquireConversationFileLock(lockPath string) (func(), error) {
	deadline := time.Now().Add(conversationLockAcquireTimeout)
	var staleRemoveDeadline time.Time
	var lastStaleRemoveErr error
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			owner := conversationLockOwnerToken()
			_, _ = file.WriteString(fmt.Sprintf("pid=%d\nowner=%s\ncreated_at=%s\n", os.Getpid(), owner, time.Now().UTC().Format(time.RFC3339Nano)))
			_ = file.Close()
			return func() {
				removeConversationLockIfOwner(lockPath, owner)
			}, nil
		}
		if !errors.Is(err, os.ErrExist) {
			return nil, fmt.Errorf("create history lock: %w", err)
		}
		if stale, staleErr := conversationLockIsStale(lockPath); staleErr != nil {
			return nil, staleErr
		} else if stale {
			removeErr := os.Remove(lockPath)
			if removeErr == nil || errors.Is(removeErr, os.ErrNotExist) {
				lastStaleRemoveErr = nil
				staleRemoveDeadline = time.Time{}
				continue
			}
			if staleRemoveDeadline.IsZero() {
				staleRemoveDeadline = time.Now().Add(staleConversationLockRemoveTimeout)
			}
			lastStaleRemoveErr = removeErr
		} else {
			lastStaleRemoveErr = nil
			staleRemoveDeadline = time.Time{}
		}
		waitDeadline := deadline
		if lastStaleRemoveErr != nil && staleRemoveDeadline.After(waitDeadline) {
			waitDeadline = staleRemoveDeadline
		}
		remaining := time.Until(waitDeadline)
		if remaining <= 0 {
			break
		}
		if remaining > conversationLockRetryInterval {
			remaining = conversationLockRetryInterval
		}
		time.Sleep(remaining)
	}
	if lastStaleRemoveErr != nil {
		return nil, fmt.Errorf("timeout acquiring history lock %q (stale lock remove failed: %w)", lockPath, lastStaleRemoveErr)
	}
	return nil, fmt.Errorf("timeout acquiring history lock %q", lockPath)
}

func conversationLockIsStale(lockPath string) (bool, error) {
	info, err := os.Stat(lockPath)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return true, nil
		}
		return false, err
	}
	if time.Since(info.ModTime()) > conversationLockStaleAfter {
		return true, nil
	}
	pid := readConversationLockPID(lockPath)
	if pid <= 0 {
		return time.Since(info.ModTime()) > legacyConversationLockStaleAfter, nil
	}
	if pid == os.Getpid() {
		if lockCreatedBeforeCurrentProcess(lockPath, info.ModTime()) {
			return true, nil
		}
		return false, nil
	}
	return !processLooksAlive(pid), nil
}

func lockCreatedBeforeCurrentProcess(lockPath string, modTime time.Time) bool {
	startedAt := conversationLockProcessStartedAt.Add(-time.Second)
	if createdAt := readConversationLockCreatedAt(lockPath); !createdAt.IsZero() {
		return createdAt.Before(startedAt)
	}
	return !modTime.IsZero() && modTime.Before(startedAt)
}

func readConversationLockPID(lockPath string) int {
	pid, _, _ := readConversationLockMetadata(lockPath)
	return pid
}

func readConversationLockCreatedAt(lockPath string) time.Time {
	_, createdAt, _ := readConversationLockMetadata(lockPath)
	return createdAt
}

func readConversationLockOwner(lockPath string) string {
	_, _, owner := readConversationLockMetadata(lockPath)
	return owner
}

func readConversationLockMetadata(lockPath string) (int, time.Time, string) {
	body, err := os.ReadFile(lockPath)
	if err != nil {
		return 0, time.Time{}, ""
	}
	var pid int
	var createdAt time.Time
	var owner string
	for _, line := range strings.Split(string(body), "\n") {
		key, value, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch strings.TrimSpace(key) {
		case "pid":
			parsedPID, err := strconv.Atoi(strings.TrimSpace(value))
			if err == nil && parsedPID > 0 {
				pid = parsedPID
			}
		case "created_at":
			parsedCreatedAt, err := time.Parse(time.RFC3339Nano, strings.TrimSpace(value))
			if err == nil {
				createdAt = parsedCreatedAt
			}
		case "owner":
			owner = strings.TrimSpace(value)
		}
	}
	return pid, createdAt, owner
}

func conversationLockOwnerToken() string {
	return fmt.Sprintf("%d-%d", os.Getpid(), time.Now().UnixNano())
}

func removeConversationLockIfOwner(lockPath string, owner string) {
	if strings.TrimSpace(owner) != "" {
		currentOwner := readConversationLockOwner(lockPath)
		if currentOwner != "" && currentOwner != owner {
			return
		}
	}
	_ = os.Remove(lockPath)
}

func processLooksAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	if pid == os.Getpid() {
		return true
	}
	return processExists(pid)
}

func syncDirectory(path string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	dir, err := os.Open(path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
