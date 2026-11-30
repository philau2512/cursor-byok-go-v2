package forwarder

import (
	"fmt"
	"strings"
	"time"

	"cursor/gen/agentv1"
)

func newRuntimeConversation(conversationID string, mode agentv1.AgentMode) (*ConversationFile, error) {
	now := time.Now().UTC()
	normalizedID := strings.TrimSpace(conversationID)
	alias, err := modeAlias(mode)
	if err != nil {
		return nil, err
	}
	return &ConversationFile{
		ConversationID:     normalizedID,
		RootConversationID: normalizedID,
		Mode:               alias,
		CreatedAt:          now,
		UpdatedAt:          now,
		NextTurnSeq:        1,
		NextEntrySeq:       1,
		Entries:            make([]HistoryEntry, 0, 16),
	}, nil
}

func (service *Service) bootstrapRuntimeConversation(intent InboundIntent) (*ConversationFile, agentv1.AgentMode, int64, []HistoryEntry, error) {
	if service == nil {
		return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, fmt.Errorf("forwarder service is nil")
	}
	contextWindowTokens := service.resolveContextWindowTokens(intent.ModelID)
	if intent.RequestedContextTokens > 0 {
		contextWindowTokens = intent.RequestedContextTokens
	}
	var conversation *ConversationFile
	var err error
	if service.store != nil {
		conversation, err = service.store.LoadConversation(intent.ConversationID)
		if err != nil {
			return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
		}
	}
	if conversation == nil {
		conversation, err = newRuntimeConversation(intent.ConversationID, intent.Mode)
		if err != nil {
			return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
		}
	}
	importedEntries := []HistoryEntry(nil)
	if len(conversation.Entries) == 0 && intent.ConversationState != nil {
		importedEntries, err = service.importConversationState(conversation, intent.ConversationState, intent.PreFetchedBlobs)
		if err != nil {
			return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
		}
	}
	if strings.TrimSpace(conversation.ConversationID) == "" {
		conversation.ConversationID = strings.TrimSpace(intent.ConversationID)
	}
	if strings.TrimSpace(conversation.RootConversationID) == "" {
		conversation.RootConversationID = strings.TrimSpace(conversation.ConversationID)
	}
	if intent.HasExplicitMode {
		alias, err := modeAlias(intent.Mode)
		if err != nil {
			return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
		}
		conversation.Mode = alias
	} else if strings.TrimSpace(conversation.Mode) == "" {
		alias, err := modeAlias(intent.Mode)
		if err != nil {
			return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
		}
		conversation.Mode = alias
	}
	if strings.TrimSpace(intent.SubagentTypeName) != "" {
		conversation.SubagentTypeName = strings.TrimSpace(intent.SubagentTypeName)
	}
	// Workspace paths đổi theo window làm việc của client; giữ slug scope cho
	// project memory (root đầu tiên). Chỉ ghi khi client báo lên danh sách mới.
	if workspacePaths := compactWorkspacePaths(
		intent.RequestContext.GetEnv().GetWorkspacePaths(),
		intent.RequestContext.GetEnv().GetProjectFolder(),
	); len(workspacePaths) > 0 {
		conversation.WorkspacePaths = workspacePaths
	}
	if contextWindowTokens > 0 {
		conversation.TokenDetailsMaxTokens = contextWindowTokens
	} else if conversation.TokenDetailsMaxTokens == 0 {
		conversation.TokenDetailsMaxTokens = projectedConversationMaxTokens
	}
	turnSeq := conversation.NextTurnSeq
	if turnSeq <= 0 {
		turnSeq = 1
	}
	effectiveMode, err := parseModeAlias(conversation.Mode)
	if err != nil {
		return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
	}
	entries, err := buildRunEntries(intent, effectiveMode, turnSeq, conversation.Entries)
	if err != nil {
		return nil, agentv1.AgentMode_AGENT_MODE_AGENT, 0, nil, err
	}
	conversation.CurrentRequestID = strings.TrimSpace(intent.RequestID)
	conversation.CurrentTurnSeq = turnSeq
	conversation.CurrentLoopID = fmt.Sprintf("%d:%s", turnSeq, strings.TrimSpace(intent.RequestID))
	conversation.CurrentLoopStatus = "running"
	if conversation.NextTurnSeq <= turnSeq {
		conversation.NextTurnSeq = turnSeq + 1
	}
	return conversation, effectiveMode, turnSeq, append(importedEntries, entries...), nil
}

func (service *Service) syncConversationRecord(conversationID string, conversation *ConversationFile) error {
	if service == nil || service.store == nil || conversation == nil {
		return nil
	}
	if _, err := parseModeAlias(conversation.Mode); err != nil {
		return err
	}
	// Trước đây hàm này gọi CreateConversation rồi UpdateConversationMeta, và
	// CreateConversation ghi lại toàn bộ context.jsonl dù transcript không đổi.
	// Ranh giới model call chỉ cần đồng bộ metadata nên dùng đường meta-only.
	_, err := service.store.SyncConversationMetadata(conversationID, func(item *ConversationFile) error {
		if item == nil {
			return nil
		}
		item.ConversationID = conversation.ConversationID
		item.RootConversationID = conversation.RootConversationID
		item.ParentConversationID = conversation.ParentConversationID
		item.ParentToolCallID = conversation.ParentToolCallID
		item.SubagentTypeName = conversation.SubagentTypeName
		item.Mode = conversation.Mode
		item.TokenDetailsUsedTokens = conversation.TokenDetailsUsedTokens
		item.TokenDetailsMaxTokens = conversation.TokenDetailsMaxTokens
		item.AutoCompactionPending = conversation.AutoCompactionPending
		item.AutoCompactionPromptTokens = conversation.AutoCompactionPromptTokens
		item.AutoCompactionReserveTokens = conversation.AutoCompactionReserveTokens
		item.AutoCompactionTriggeredAt = conversation.AutoCompactionTriggeredAt
		item.AutoCompactionSourceModelCallID = conversation.AutoCompactionSourceModelCallID
		item.ImportedTurnIDs = cloneByteSlices(conversation.ImportedTurnIDs)
		item.LatestRequestPrefix = cloneConversationRequestPrefix(conversation.LatestRequestPrefix)
		item.LastProviderCall = cloneConversationProviderCall(conversation.LastProviderCall)
		item.CreatedAt = conversation.CreatedAt
		item.UpdatedAt = conversation.UpdatedAt
		item.NextTurnSeq = conversation.NextTurnSeq
		item.NextEntrySeq = conversation.NextEntrySeq
		item.CurrentLoopID = conversation.CurrentLoopID
		item.CurrentLoopStatus = conversation.CurrentLoopStatus
		item.CurrentRequestID = conversation.CurrentRequestID
		item.CurrentTurnSeq = conversation.CurrentTurnSeq
		return nil
	})
	return err
}

func (service *Service) syncSummaryCarryForward(_ string, requestID string, modelCallID string) error {
	if service == nil || strings.TrimSpace(requestID) == "" || strings.TrimSpace(modelCallID) == "" {
		return nil
	}
	stream, ok := service.broker.Get(requestID)
	if !ok || stream == nil {
		return nil
	}
	conversation, _, _, err := service.snapshotCheckpointConversation(stream)
	if err != nil {
		return err
	}
	return service.syncSummarySnapshot(stream, conversation, requestID, modelCallID)
}

func (service *Service) syncSummarySnapshot(stream *ActiveStream, conversation *ConversationFile, requestID string, modelCallID string) error {
	if service == nil || conversation == nil || strings.TrimSpace(requestID) == "" || strings.TrimSpace(modelCallID) == "" {
		return nil
	}
	return service.syncConversationRecord(conversation.ConversationID, conversation)
}
