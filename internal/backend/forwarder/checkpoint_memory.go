package forwarder

import (
	"fmt"
	"strings"
	"time"

	runtimecore "cursor/internal/backend/agent/core"
)

func (service *Service) replaceCheckpointConversation(stream *ActiveStream, conversation *ConversationFile) error {
	if stream == nil {
		return fmt.Errorf("active stream is required")
	}
	if conversation == nil {
		return fmt.Errorf("checkpoint conversation is required")
	}
	stream.mu.Lock()
	stream.CheckpointConversation = cloneConversationFile(conversation)
	stream.mu.Unlock()
	return nil
}

func checkpointConversationInitialized(stream *ActiveStream) bool {
	if stream == nil {
		return false
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	return stream.CheckpointConversation != nil
}

func (service *Service) appendCheckpointEntries(stream *ActiveStream, entries []HistoryEntry) error {
	if len(entries) == 0 {
		return nil
	}
	if stream == nil {
		return fmt.Errorf("active stream is required")
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.CheckpointConversation == nil {
		return fmt.Errorf("checkpoint conversation is not initialized")
	}
	appendEntriesInPlace(stream.CheckpointConversation, entries)
	return nil
}

func (service *Service) snapshotCheckpointConversation(stream *ActiveStream) (*ConversationFile, []runtimecore.PendingExec, []runtimecore.PendingInteraction, error) {
	if stream == nil {
		return nil, nil, nil, fmt.Errorf("active stream is required")
	}
	stream.mu.Lock()
	defer stream.mu.Unlock()
	if stream.CheckpointConversation == nil {
		return nil, nil, nil, fmt.Errorf("checkpoint conversation is not initialized")
	}
	conversation := cloneConversationFile(stream.CheckpointConversation)
	pendingExecs := make([]runtimecore.PendingExec, 0, len(stream.PendingExecs))
	for _, pending := range stream.PendingExecs {
		pendingExecs = append(pendingExecs, pending)
	}
	pendingInteractions := make([]runtimecore.PendingInteraction, 0, len(stream.PendingInteractions))
	for _, pending := range stream.PendingInteractions {
		pendingInteractions = append(pendingInteractions, pending)
	}
	return conversation, pendingExecs, pendingInteractions, nil
}

// appendConversationEntries nối entry mới vào transcript. checkpointWriteMu giữ thứ tự
// ghi tuần tự, còn stream.mu chỉ bọc phần in-memory: lời gọi store có thể phải chờ
// conversation.lock và không được chặn broker.Publish / ReadFromCursor của request này.
func (service *Service) appendConversationEntries(stream *ActiveStream, conversationID string, entries []HistoryEntry) ([]HistoryEntry, error) {
	if len(entries) == 0 {
		return nil, nil
	}
	if stream == nil {
		return nil, fmt.Errorf("active stream is required")
	}
	stream.checkpointWriteMu.Lock()
	defer stream.checkpointWriteMu.Unlock()

	stream.mu.Lock()
	if stream.CheckpointConversation == nil {
		stream.mu.Unlock()
		return nil, fmt.Errorf("checkpoint conversation is not initialized")
	}
	working := cloneConversationFile(stream.CheckpointConversation)
	stream.mu.Unlock()

	if service.store != nil {
		persisted, assigned, err := service.store.AppendEntries(conversationID, resetEntrySequences(entries))
		if err != nil {
			return nil, err
		}
		if persisted != nil {
			working = persisted
		} else {
			appendEntriesInPlace(working, assigned)
		}
		stream.mu.Lock()
		stream.CheckpointConversation = working
		stream.UpdatedAt = time.Now().UTC()
		stream.mu.Unlock()
		return assigned, nil
	}
	assigned := appendEntriesInPlace(working, entries)
	stream.mu.Lock()
	stream.CheckpointConversation = working
	stream.UpdatedAt = time.Now().UTC()
	stream.mu.Unlock()
	return assigned, nil
}

func resetEntrySequences(entries []HistoryEntry) []HistoryEntry {
	if len(entries) == 0 {
		return nil
	}
	reset := make([]HistoryEntry, 0, len(entries))
	for _, entry := range entries {
		next := entry
		next.Seq = 0
		reset = append(reset, next)
	}
	return reset
}

func firstWorkspacePath(paths []string) string {
	for _, path := range paths {
		if strings.TrimSpace(path) != "" {
			return strings.TrimSpace(path)
		}
	}
	return ""
}

// updateConversationMetaAndCheckpoint áp dụng một bản vá metadata lên snapshot in-memory
// rồi ghi xuống đĩa. checkpointWriteMu giữ thứ tự ghi tuần tự, còn stream.mu chỉ được giữ
// trong các đoạn in-memory: broker.Publish và ReadFromCursor dùng chính mutex đó, nên giữ
// nó qua disk I/O (đặc biệt khi chờ conversation.lock) sẽ chặn cả đường relay event.
func (service *Service) updateConversationMetaAndCheckpoint(stream *ActiveStream, conversationID string, update func(*ConversationFile) error) (*ConversationFile, error) {
	if stream == nil {
		return nil, fmt.Errorf("active stream is required")
	}
	stream.checkpointWriteMu.Lock()
	defer stream.checkpointWriteMu.Unlock()

	stream.mu.Lock()
	if stream.CheckpointConversation == nil {
		stream.mu.Unlock()
		return nil, fmt.Errorf("checkpoint conversation is not initialized")
	}
	conversation := cloneConversationFile(stream.CheckpointConversation)
	err := update(conversation)
	stream.mu.Unlock()
	if err != nil {
		return nil, err
	}

	if err := service.syncConversationRecord(conversationID, conversation); err != nil {
		return nil, err
	}

	stream.mu.Lock()
	stream.CheckpointConversation = conversation
	stream.UpdatedAt = time.Now().UTC()
	stream.mu.Unlock()
	return cloneConversationFile(conversation), nil
}
