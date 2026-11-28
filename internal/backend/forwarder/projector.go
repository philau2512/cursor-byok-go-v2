// projector.go 负责把 JSON history 投影成 prompt replay 和 legacy checkpoint 视图。
package forwarder

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"strconv"
	"strings"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"cursor/gen/agentv1"
	modeladapter "cursor/internal/backend/agent/model"
	promptengine "cursor/internal/backend/agent/prompt"
)

const projectedConversationMaxTokens = 130000

type HistoryProjector struct {
}

type CheckpointBlob struct {
	ID   []byte
	Data []byte
}

type CheckpointProjection struct {
	State *agentv1.ConversationStateStructure
	Blobs []CheckpointBlob
}

type checkpointBlobGraph struct {
	blobs map[[sha256.Size]byte][]byte
	order [][sha256.Size]byte
}

func newCheckpointBlobGraph() *checkpointBlobGraph {
	return &checkpointBlobGraph{blobs: make(map[[sha256.Size]byte][]byte)}
}

func (graph *checkpointBlobGraph) add(data []byte) []byte {
	if graph == nil || len(data) == 0 {
		return nil
	}
	id := sha256.Sum256(data)
	if _, exists := graph.blobs[id]; !exists {
		graph.blobs[id] = append([]byte(nil), data...)
		graph.order = append(graph.order, id)
	}
	return append([]byte(nil), id[:]...)
}

func (graph *checkpointBlobGraph) list() []CheckpointBlob {
	if graph == nil || len(graph.order) == 0 {
		return nil
	}
	blobs := make([]CheckpointBlob, 0, len(graph.order))
	for _, id := range graph.order {
		blobs = append(blobs, CheckpointBlob{
			ID:   append([]byte(nil), id[:]...),
			Data: append([]byte(nil), graph.blobs[id]...),
		})
	}
	return blobs
}

// NewHistoryProjector 创建 history 投影器。
func NewHistoryProjector() *HistoryProjector {
	return &HistoryProjector{}
}

// ProjectPromptReplay 把 conversation history 还原为 provider 可消费的消息列表。
func (projector *HistoryProjector) ProjectPromptReplay(conversation *ConversationFile) ([]modeladapter.Message, error) {
	if conversation == nil {
		return nil, nil
	}
	entries := replayablePromptProjectionEntries(conversation.Entries)
	pruneScope := replayPruneScope{
		toolCallDistances: computeHistoricalToolResultDistances(conversation, entries),
		protectedPaths:    computeHistoricalProtectedToolPaths(conversation, entries),
	}
	messages := make([]modeladapter.Message, 0, len(entries)*2)
	seenToolCalls := make(map[string]struct{})
	openToolCalls := make(map[string]struct{})
	toolCallMessageIndexes := make(map[string]int)
	var lastEmittedStaticRequestContext string
	for entryIndex, entry := range entries {
		switch strings.TrimSpace(entry.Kind) {
		case "model_message":
			var payload modelMessageEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				return nil, fmt.Errorf("decode model_message entry: %w", err)
			}
			message := cloneReplayModelMessage(payload.Message)
			if strings.TrimSpace(message.Role) != "" {
				messages = append(messages, message)
			}
		case "compaction_summary", "compacted_summary":
			summary, ok := decodeCompactionSummaryEntry(entry)
			if ok {
				messages = append(messages, modeladapter.Message{
					Role:    "user",
					Content: "<conversation_summary>\n" + summary + "\n</conversation_summary>",
				})
			}
		case "user_message":
			userMessage := &agentv1.UserMessage{}
			if err := protojson.Unmarshal(entry.Payload, userMessage); err != nil {
				return nil, fmt.Errorf("decode user_message entry: %w", err)
			}
			message, ok := promptengine.BuildUserMessageReplayMessage(userMessage)
			if ok {
				messages = append(messages, toModelMessage(message))
			}
		case "request_context":
			requestContext := &agentv1.RequestContext{}
			if err := protojson.Unmarshal(entry.Payload, requestContext); err != nil {
				return nil, fmt.Errorf("decode request_context entry: %w", err)
			}
			for _, replay := range promptengine.BuildRequestContextReplayMessagesDeduplicated(requestContext, &lastEmittedStaticRequestContext) {
				messages = append(messages, toModelMessage(replay))
			}
		case "prompt_context":
			var payload promptContextEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				return nil, fmt.Errorf("decode prompt_context entry: %w", err)
			}
			context := normalizePromptContextMessage(PromptContextMessage{
				Source:      payload.Source,
				ContentHash: payload.ContentHash,
				Message: modeladapter.Message{
					Role:    firstNonEmpty(strings.TrimSpace(payload.Role), "user"),
					Content: strings.TrimSpace(payload.Content),
				},
				Persist: true,
			})
			if isReplayablePromptContext(context) {
				messages = append(messages, context.Message)
			}
		case "assistant_text":
			var payload assistantTextPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				return nil, fmt.Errorf("decode assistant_text entry: %w", err)
			}
			if strings.TrimSpace(payload.Text) == "" && strings.TrimSpace(payload.ReasoningContent) != "" && len(openToolCalls) > 0 {
				continue
			}
			if strings.TrimSpace(payload.Text) == "" && !hasReplayableReasoningPayload(payload.ReasoningContent, payload.ReasoningSignature, payload.ReasoningSignatureSource) {
				continue
			}
			messages = append(messages, modeladapter.Message{
				Role:                            "assistant",
				Content:                         strings.TrimSpace(payload.Text),
				ReasoningContent:                payload.ReasoningContent,
				ReasoningSignature:              payload.ReasoningSignature,
				ReasoningSignatureSource:        payload.ReasoningSignatureSource,
				OpenAIResponsesReasoningID:      payload.ReasoningItemID,
				OpenAIResponsesReasoningStatus:  payload.ReasoningStatus,
				OpenAIResponsesReasoningSummary: append(json.RawMessage(nil), payload.ReasoningSummary...),
			})
		case "tool_call":
			var payload toolCallEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				return nil, fmt.Errorf("decode tool_call entry: %w", err)
			}
			toolCall := &agentv1.ToolCall{}
			if err := protojson.Unmarshal(payload.ToolCall, toolCall); err != nil {
				return nil, fmt.Errorf("decode tool_call payload: %w", err)
			}
			replayMessage, ok := promptengine.BuildAssistantToolCallReplayMessage(payload.ToolCallID, toolCall)
			if !ok {
				continue
			}
			replayMessage.ReasoningContent = payload.ReasoningContent
			replayMessage.ReasoningSignature = payload.ReasoningSignature
			replayMessage.ReasoningSignatureSource = payload.ReasoningSignatureSource
			replayMessage.OpenAIResponsesReasoningID = payload.ReasoningItemID
			replayMessage.OpenAIResponsesReasoningStatus = payload.ReasoningStatus
			replayMessage.OpenAIResponsesReasoningSummary = append(json.RawMessage(nil), payload.ReasoningSummary...)
			applyPromptProviderMetadataToFirstToolCall(&replayMessage, payload.ProviderItemID, payload.ProviderCallID, payload.ProviderStatus)
			messages = append(messages, toModelMessage(replayMessage))
			if toolCallID := strings.TrimSpace(payload.ToolCallID); toolCallID != "" {
				toolCallMessageIndexes[toolCallID] = len(messages) - 1
				seenToolCalls[toolCallID] = struct{}{}
				openToolCalls[toolCallID] = struct{}{}
			}
		case "tool_result":
			var payload toolResultEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				return nil, fmt.Errorf("decode tool_result entry: %w", err)
			}
			historicalToolResult := isHistoricalReplayToolResult(conversation, entry)
			toolCallID := strings.TrimSpace(payload.ToolCallID)
			if _, ok := seenToolCalls[toolCallID]; ok {
				delete(openToolCalls, toolCallID)
				if index, found := toolCallMessageIndexes[toolCallID]; found && index >= 0 && index < len(messages) {
					overrideModelToolReplayFromEntry(&messages[index], payload.ToolName, payload.Arguments)
					delete(toolCallMessageIndexes, toolCallID)
				}
				var toolCall *agentv1.ToolCall
				if len(payload.ToolCall) > 0 {
					decoded := &agentv1.ToolCall{}
					if err := protojson.Unmarshal(payload.ToolCall, decoded); err == nil {
						toolCall = decoded
					}
				}
				toolName := strings.TrimSpace(payload.ToolName)
				if toolName == "" && toolCall != nil {
					toolName = inferToolName(toolCall)
				}
				if toolCallID == "" || toolName == "" {
					continue
				}
				if isLegacyPlainWriteReplay(toolName, len(payload.ToolCall) > 0) {
					continue
				}
				contentToTest := payload.ResultText
				var replayMessage promptengine.Message
				hasReplayMessage := false
				if toolCall != nil {
					replayMessage, hasReplayMessage = promptengine.BuildToolResultReplayMessage(toolCallID, toolCall)
					if hasReplayMessage {
						contentToTest = replayMessage.Content
					}
				}
				if prunedText, pruned := historicalToolResultPruneStub(conversation, entry, entryIndex, pruneScope, toolName, contentToTest, payload.Arguments); pruned {
					messages = append(messages, modeladapter.Message{
						Role:       "tool",
						Name:       toolName,
						ToolCallID: toolCallID,
						Content:    prunedText,
					})
					continue
				}
				if hasReplayMessage {
					replayMessage.Name = toolName
					replayMessage.Content = limitProjectedToolResultReplayWithOptions(toolName, replayMessage.Content, payload.ResultText, true, historicalToolResult, false)
					messages = append(messages, toModelMessage(replayMessage))
					continue
				}
				messages = append(messages, modeladapter.Message{
					Role:       "tool",
					Name:       toolName,
					ToolCallID: toolCallID,
					Content:    limitProjectedToolResultReplayWithOptions(toolName, payload.ResultText, "", false, historicalToolResult, false),
				})
				continue
			}
			if len(payload.ToolCall) > 0 {
				toolCall := &agentv1.ToolCall{}
				if err := protojson.Unmarshal(payload.ToolCall, toolCall); err != nil {
					return nil, fmt.Errorf("decode tool_result tool_call entry: %w", err)
				}
				replayMessages, ok := promptengine.BuildToolCallReplayMessages(payload.ToolCallID, toolCall)
				if !ok {
					continue
				}
				overrideToolReplayFromEntry(replayMessages, payload.ToolName, payload.Arguments)
				for index := range replayMessages {
					if strings.TrimSpace(replayMessages[index].Role) != "assistant" || len(replayMessages[index].ToolCalls) == 0 {
						continue
					}
					replayMessages[index].ReasoningContent = payload.ReasoningContent
					replayMessages[index].ReasoningSignature = payload.ReasoningSignature
					replayMessages[index].ReasoningSignatureSource = payload.ReasoningSignatureSource
					replayMessages[index].OpenAIResponsesReasoningID = payload.ReasoningItemID
					replayMessages[index].OpenAIResponsesReasoningStatus = payload.ReasoningStatus
					replayMessages[index].OpenAIResponsesReasoningSummary = append(json.RawMessage(nil), payload.ReasoningSummary...)
					applyPromptProviderMetadataToFirstToolCall(&replayMessages[index], payload.ProviderItemID, payload.ProviderCallID, payload.ProviderStatus)
				}
				for _, replay := range replayMessages {
					if strings.TrimSpace(replay.Role) == "tool" {
						toolName := firstNonEmpty(strings.TrimSpace(replay.Name), strings.TrimSpace(payload.ToolName))
						if prunedText, pruned := historicalToolResultPruneStub(conversation, entry, entryIndex, pruneScope, toolName, replay.Content, payload.Arguments); pruned {
							replay.Content = prunedText
						} else {
							replay.Content = limitProjectedToolResultReplayWithOptions(toolName, replay.Content, payload.ResultText, true, historicalToolResult, false)
						}
					}
					messages = append(messages, toModelMessage(replay))
				}
				continue
			}
			if strings.TrimSpace(payload.ToolCallID) == "" || strings.TrimSpace(payload.ToolName) == "" {
				continue
			}
			if isLegacyPlainWriteReplay(strings.TrimSpace(payload.ToolName), len(payload.ToolCall) > 0) {
				continue
			}
			if !hasReplayableReasoningPayload(payload.ReasoningContent, payload.ReasoningSignature, payload.ReasoningSignatureSource) {
				continue
			}
			effectiveToolName := effectiveReplayToolName(strings.TrimSpace(payload.ToolName), strings.TrimSpace(payload.ToolName))
			effectiveArguments := firstNonEmpty(strings.TrimSpace(payload.Arguments), "{}")
			if isLegacyPatchEditToolName(payload.ToolName) {
				effectiveArguments = "{}"
			}
			toolContent := limitProjectedToolResultReplayWithOptions(payload.ToolName, payload.ResultText, "", false, historicalToolResult, false)
			if prunedText, pruned := historicalToolResultPruneStub(conversation, entry, entryIndex, pruneScope, payload.ToolName, payload.ResultText, payload.Arguments); pruned {
				toolContent = prunedText
			}
			messages = append(messages,
				modeladapter.Message{
					Role:                            "assistant",
					ReasoningContent:                payload.ReasoningContent,
					ReasoningSignature:              payload.ReasoningSignature,
					ReasoningSignatureSource:        payload.ReasoningSignatureSource,
					OpenAIResponsesReasoningID:      payload.ReasoningItemID,
					OpenAIResponsesReasoningStatus:  payload.ReasoningStatus,
					OpenAIResponsesReasoningSummary: append(json.RawMessage(nil), payload.ReasoningSummary...),
					ToolCalls: []modeladapter.ToolCallDescriptor{{
						ID:                    strings.TrimSpace(payload.ToolCallID),
						Type:                  "function",
						OpenAIResponsesID:     strings.TrimSpace(payload.ProviderItemID),
						OpenAIResponsesCallID: strings.TrimSpace(payload.ProviderCallID),
						OpenAIResponsesStatus: strings.TrimSpace(payload.ProviderStatus),
						Function: modeladapter.ToolCallFunctionShape{
							Name:      effectiveToolName,
							Arguments: effectiveArguments,
						},
					}},
				},
				modeladapter.Message{
					Role:       "tool",
					Name:       effectiveToolName,
					ToolCallID: strings.TrimSpace(payload.ToolCallID),
					Content:    toolContent,
				},
			)
		}
	}
	return normalizeReplayMessageSequence(messages), nil
}

func compactedPromptProjectionEntries(entries []HistoryEntry) []HistoryEntry {
	if len(entries) == 0 {
		return nil
	}
	compactionIndex := -1
	for index := len(entries) - 1; index >= 0; index-- {
		if isCompactionSummaryKind(entries[index].Kind) {
			compactionIndex = index
			break
		}
	}
	if compactionIndex < 0 {
		return entries
	}
	var compactionPayload compactionSummaryEntryPayload
	_ = json.Unmarshal(entries[compactionIndex].Payload, &compactionPayload)
	preservedIndexes := map[int]struct{}{}
	if compactionPayload.PreserveCurrentTurnInputs {
		latestToolCallID := latestCompletedToolCallIDForTurn(entries, compactionPayload.CurrentTurnSeq, compactionPayload.CurrentRequestID)
		preservedIndexes = autoCompactionPreservedEntryIndexes(entries, compactionPayload.CurrentTurnSeq, compactionPayload.CurrentRequestID, latestToolCallID)
	}
	filtered := make([]HistoryEntry, 0, len(entries)-compactionIndex+len(preservedIndexes))
	for index := 0; index < compactionIndex; index++ {
		if !isPromptReplayEntryKind(entries[index].Kind) {
			filtered = append(filtered, entries[index])
		}
	}
	filtered = append(filtered, entries[compactionIndex])
	for index := 0; index < compactionIndex; index++ {
		if _, ok := preservedIndexes[index]; !ok || isCompactionSummaryKind(entries[index].Kind) {
			continue
		}
		entry := entries[index]
		if rewritten, ok := compactedProjectionPreservedEntry(entry); ok {
			entry = rewritten
		}
		filtered = append(filtered, entry)
	}
	filtered = append(filtered, entries[compactionIndex+1:]...)
	return filtered
}

func replayablePromptProjectionEntries(entries []HistoryEntry) []HistoryEntry {
	return sanitizeCanceledReplayEntries(compactedPromptProjectionEntries(entries))
}

func checkpointProjectionEntries(entries []HistoryEntry) []HistoryEntry {
	return sanitizeCanceledReplayEntries(entries)
}

const (
	cancelReplayPolicyDropTurn        = "drop_turn"
	cancelReplayPolicyDropUnstarted   = "drop_unstarted_turn"
	cancelReplayPolicyKeepStableInput = "keep_stable_input"
	cancelReplayPolicyKeepInterrupted = "keep_interrupted_output"
)

func sanitizeCanceledReplayEntries(entries []HistoryEntry) []HistoryEntry {
	if len(entries) == 0 {
		return nil
	}
	canceledTurns := canceledReplayPolicies(entries)
	if len(canceledTurns) == 0 {
		return entries
	}
	activeCanceledTurns := canceledReplayActivityTurns(entries)
	filtered := make([]HistoryEntry, 0, len(entries))
	for _, entry := range entries {
		if entry.TurnSeq > 0 {
			if policy, canceled := canceledTurns[entry.TurnSeq]; canceled {
				if policy == cancelReplayPolicyKeepInterrupted {
					filtered = append(filtered, entry)
					continue
				}
				if policy != cancelReplayPolicyDropTurn {
					if _, active := activeCanceledTurns[entry.TurnSeq]; active {
						filtered = append(filtered, entry)
						continue
					}
				}
				if policy == cancelReplayPolicyDropUnstarted {
					policy = cancelReplayPolicyDropTurn
				}
				if policy == cancelReplayPolicyDropTurn || !isStableCanceledTurnInputEntry(entry) {
					continue
				}
			}
		}
		filtered = append(filtered, entry)
	}
	return filtered
}

func canceledReplayPolicies(entries []HistoryEntry) map[int64]string {
	canceledTurns := make(map[int64]string)
	for _, entry := range entries {
		if entry.TurnSeq <= 0 {
			continue
		}
		policy, ok := canceledReplayPolicyForEntry(entry)
		if !ok {
			continue
		}
		if policy == cancelReplayPolicyDropTurn {
			canceledTurns[entry.TurnSeq] = policy
			continue
		}
		if _, exists := canceledTurns[entry.TurnSeq]; !exists {
			canceledTurns[entry.TurnSeq] = policy
		}
	}
	return canceledTurns
}

func canceledReplayActivityTurns(entries []HistoryEntry) map[int64]struct{} {
	activeTurns := make(map[int64]struct{})
	for _, entry := range entries {
		if entry.TurnSeq <= 0 || !isCanceledTurnActivityEntry(entry) {
			continue
		}
		activeTurns[entry.TurnSeq] = struct{}{}
	}
	return activeTurns
}

func canceledReplayPolicyForEntry(entry HistoryEntry) (string, bool) {
	if strings.TrimSpace(entry.Kind) != "metadata" {
		return "", false
	}
	var payload metadataPayload
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		return "", false
	}
	if strings.TrimSpace(payload.Type) != "control" {
		return "", false
	}
	if strings.TrimSpace(readStringValue(payload.Value["status"])) != "canceled" {
		return "", false
	}
	return normalizeCancelReplayPolicy(
		readStringValue(payload.Value["replay_policy"]),
		readStringValue(payload.Value["reason"]),
	), true
}

func normalizeCancelReplayPolicy(policy string, reason string) string {
	switch strings.TrimSpace(policy) {
	case cancelReplayPolicyDropTurn:
		if strings.Contains(strings.ToLower(strings.TrimSpace(reason)), "superseded by newer request") {
			return cancelReplayPolicyDropUnstarted
		}
		return cancelReplayPolicyDropTurn
	case cancelReplayPolicyDropUnstarted:
		return cancelReplayPolicyDropUnstarted
	case cancelReplayPolicyKeepStableInput:
		return cancelReplayPolicyKeepStableInput
	case cancelReplayPolicyKeepInterrupted:
		return cancelReplayPolicyKeepInterrupted
	default:
		return cancelReplayPolicyForReason(reason)
	}
}

func cancelReplayPolicyForReason(reason string) string {
	normalized := strings.ToLower(strings.TrimSpace(reason))
	switch {
	case strings.Contains(normalized, "superseded by newer request"):
		return cancelReplayPolicyDropUnstarted
	default:
		return cancelReplayPolicyKeepStableInput
	}
}

func isStableCanceledTurnInputEntry(entry HistoryEntry) bool {
	switch strings.TrimSpace(entry.Kind) {
	case "request_context", "user_message", "prompt_context":
		return true
	default:
		return false
	}
}

func isCanceledTurnActivityEntry(entry HistoryEntry) bool {
	switch strings.TrimSpace(entry.Kind) {
	case "model_message", "assistant_text", "tool_call", "tool_result":
		return true
	default:
		return false
	}
}

func compactedProjectionPreservedEntry(entry HistoryEntry) (HistoryEntry, bool) {
	if strings.TrimSpace(entry.Kind) != "tool_result" {
		return entry, false
	}
	if rewritten, ok := rewriteAutoCompactionToolResultEntry(entry, autoCompactionPreservedToolResultLimitBytes, false); ok {
		return rewritten, true
	}
	return entry, true
}

func isPromptReplayEntryKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "model_message", "compaction_summary", "compacted_summary", "user_message", "request_context", "prompt_context", "assistant_text", "tool_call", "tool_result":
		return true
	default:
		return false
	}
}

func decodeCompactionSummaryEntry(entry HistoryEntry) (string, bool) {
	var payload compactionSummaryEntryPayload
	if err := json.Unmarshal(entry.Payload, &payload); err != nil {
		return "", false
	}
	text := strings.TrimSpace(payload.Summary)
	return text, text != ""
}

func isHistoricalReplayToolResult(conversation *ConversationFile, entry HistoryEntry) bool {
	if conversation == nil || entry.TurnSeq <= 0 {
		return false
	}
	currentTurnSeq := conversation.NextTurnSeq - 1
	return currentTurnSeq > 0 && entry.TurnSeq < currentTurnSeq
}

func isHistoricalReplayToolResultDistance(conversation *ConversationFile, entry HistoryEntry, threshold int64) bool {
	if conversation == nil || entry.TurnSeq <= 0 {
		return false
	}
	currentTurnSeq := conversation.NextTurnSeq - 1
	return currentTurnSeq > 0 && (currentTurnSeq-entry.TurnSeq) >= threshold
}

// computeHistoricalToolResultDistances tính khoảng cách theo số lượng tool_result đã hoàn tất
// trước ranh giới turn hiện tại (entry.TurnSeq < currentTurnSeq). Vì chỉ đếm các turn đã đóng,
// khoảng cách này bất biến trong suốt mọi provider pass của turn hiện tại -> giữ nguyên prefix cache.
func computeHistoricalToolResultDistances(conversation *ConversationFile, entries []HistoryEntry) map[int]int64 {
	if conversation == nil || len(entries) == 0 {
		return nil
	}
	currentTurnSeq := conversation.NextTurnSeq - 1
	if currentTurnSeq <= 0 {
		return nil
	}
	historicalIndexes := make([]int, 0, len(entries)/2)
	for index, entry := range entries {
		if strings.TrimSpace(entry.Kind) != "tool_result" {
			continue
		}
		if entry.TurnSeq > 0 && entry.TurnSeq < currentTurnSeq {
			historicalIndexes = append(historicalIndexes, index)
		}
	}
	if len(historicalIndexes) == 0 {
		return nil
	}
	distances := make(map[int]int64, len(historicalIndexes))
	total := len(historicalIndexes)
	for pos, entryIndex := range historicalIndexes {
		distances[entryIndex] = int64(total - 1 - pos)
	}
	return distances
}

// replayPruneScope gom hai dẫn xuất của history mà quyết định prune cần: khoảng cách theo
// số tool_result đã đóng, và tập path thuộc "vòng tác vụ".
type replayPruneScope struct {
	toolCallDistances map[int]int64
	protectedPaths    []protectedToolPath
}

type protectedToolPath struct {
	normalized string
	turnSeq    int64
}

// computeHistoricalProtectedToolPaths đánh dấu đường nào thuộc vòng làm việc: path được user
// attach trong request_context/selected_context của một turn, hoặc bị ghi/sửa bởi một edit tool.
// Read/diff của những path này dùng ngưỡng prune dài hơn (taskFilePrune*) thay vì ngưỡng mặc định.
//
// Hiệu năng: vòng chiếu này chạy 2-3 lần mỗi request và payload request_context là payload
// lớn nhất (thân file hàng chục KB). Đo trên benchmark nội bộ (10 turn x 132KB payload):
// protojson.Unmarshal đầy đủ tốn 7.8MB alloc, token-walk chỉ còn 5.0MB vì thân file được
// ăn qua mà không cấp phát string; cửa sổ quét giữ mức alloc PHẲNG theo tuổi session
// (12.8MB ở 24 turn, 13.4MB ở 96 turn) thay vì tăng tuyến tính.
//
// Prefix cache: kết quả chỉ nhìn entry đã đóng (TurnSeq < currentTurnSeq) và mỗi path lưu kèm
// turnSeq lần chạm, nên quyết định của một entry chỉ phụ thuộc dữ liệu turn <= turn của nó. Turn
// mới mở ra không thể un-prune một entry đã prune -> history append-only, prefix ổn định.
func computeHistoricalProtectedToolPaths(conversation *ConversationFile, entries []HistoryEntry) []protectedToolPath {
	if conversation == nil || len(entries) == 0 {
		return nil
	}
	currentTurnSeq := conversation.NextTurnSeq - 1
	if currentTurnSeq <= 0 {
		return nil
	}
	// Early-out rẻ: không có tool_result lịch sử nào đủ dài để bị prune thì khỏi cần biết path
	// nào thuộc vòng làm việc.
	prunable := false
	for _, entry := range entries {
		if entry.TurnSeq <= 0 || entry.TurnSeq >= currentTurnSeq {
			continue
		}
		if strings.TrimSpace(entry.Kind) == "tool_result" && len(entry.Payload) > 2000 {
			prunable = true
			break
		}
	}
	if !prunable {
		return nil
	}
	// Chỉ quét các payload còn có thể ảnh hưởng quyết định. Một Read ở turn T được nới ngưỡng
	// khi currentTurnSeq - T < taskFilePruneTurnDistance, và nó chỉ được bảo vệ bởi lần chạm
	// trong taskFileProtectionTurnSpan turn trước đó, nên mọi lần chạm cần xét nằm trong
	// taskPathScanWindowTurns gần nhất. Payload cũ hơn thì không đọc -> cắt được chi phí quét
	// theo tuổi session thay vì quét toàn bộ lịch sử mỗi lần chiếu.
	scanFrom := currentTurnSeq - taskPathScanWindowTurns
	if scanFrom < 1 {
		scanFrom = 1
	}
	// Lưu MỌI cặp (path, turn) chạm, không chỉ turn đầu hay turn cuối: path chạm ở turn 1 rồi
	// turn 10 phải vẫn được bảo vệ cho entry ở turn 5. Giữ theo thứ tự entry đã duyệt nên tập
	// này chỉ lớn dần (append-only) -> quyết định của một entry không bao giờ đổi.
	touches := make([]protectedToolPath, 0, 8)
	seen := make(map[string]struct{}, 8)
	record := func(rawPath string, turnSeq int64) {
		normalized := normalizeProtectedToolPath(rawPath)
		if normalized == "" || turnSeq <= 0 {
			return
		}
		key := normalized + "\x00" + strconv.FormatInt(turnSeq, 10)
		if _, exists := seen[key]; exists {
			return
		}
		seen[key] = struct{}{}
		touches = append(touches, protectedToolPath{normalized: normalized, turnSeq: turnSeq})
	}
	for _, entry := range entries {
		if entry.TurnSeq < scanFrom || entry.TurnSeq >= currentTurnSeq {
			continue
		}
		switch strings.TrimSpace(entry.Kind) {
		case "request_context":
			for _, path := range extractAttachedFilePaths(entry.Payload) {
				record(path, entry.TurnSeq)
			}
		case "user_message":
			// File user attach trực tiếp vào message (@-reference) cũng thuộc vòng làm việc.
			for _, path := range extractAttachedFilePaths(entry.Payload) {
				record(path, entry.TurnSeq)
			}
		case "tool_result":
			// Pre-filter byte trước khi decode: payload tool_result của Read mang nguyên thân
			// file, trong khi Grep/Shell/Ls không bao giờ tạo ra path được bảo vệ.
			if !mentionsEditToolName(entry.Payload) {
				continue
			}
			var payload toolResultEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				continue
			}
			if !isEditToolReplayName(payload.ToolName) {
				continue
			}
			if path := extractPathFromArgs(payload.Arguments); path != "" {
				record(path, entry.TurnSeq)
				continue
			}
			record(extractEditedPathFromResult(payload.ResultText), entry.TurnSeq)
		}
	}
	if len(touches) == 0 {
		return nil
	}
	return touches
}

// mentionsEditToolName kiểm tra nhanh payload có nhắc edit tool nào không. Chuỗi khớp cả trong
// value cũng chỉ làm thừa một lần decode chứ không làm sai tập path (isEditToolReplayName vẫn lọc
// lại sau đó), trong khi bỏ qua payload không chứa cái tên nào là chắc chắn an toàn.
func mentionsEditToolName(payload []byte) bool {
	for _, name := range []string{"PatchEditLines", "PatchEditSpan", "PatchEdit", "Write", "Edit"} {
		if bytes.Contains(payload, []byte(name)) {
			return true
		}
	}
	return false
}

// extractAttachedFilePaths lấy danh sách path file được attach mà không dựng cả message proto.
// Nó đọc key của object `fileContents`/`file_contents` và value của `path`/`relativePath` trong
// mảng `selected_context.files`. Toàn bộ thân file được Skip (không cấp phát string).
//
// Đi theo cấu trúc JSON (thay vì tìm chuỗi con) nên không thể khớp nhầm vào nội dung file: text
// "fileContents" nằm bên trong một value sẽ không bao giờ được coi là key.
func extractAttachedFilePaths(payload []byte) []string {
	if len(payload) == 0 {
		return nil
	}
	decoder := json.NewDecoder(bytes.NewReader(payload))
	if !consumeObjectOpen(decoder) {
		return nil
	}
	paths := make([]string, 0, 4)
	for decoder.More() {
		key, ok := nextObjectKey(decoder)
		if !ok {
			return paths
		}
		switch key {
		case "fileContents", "file_contents":
			nested, ok := readObjectKeys(decoder)
			if !ok {
				return paths
			}
			paths = append(paths, nested...)
		case "selectedContext", "selected_context":
			found, ok := readSelectedContextPaths(decoder)
			if !ok {
				return paths
			}
			paths = append(paths, found...)
		default:
			if ok := skipJSONValue(decoder); !ok {
				return paths
			}
		}
	}
	return paths
}

func consumeObjectOpen(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	return ok && delim == '{'
}

func nextObjectKey(decoder *json.Decoder) (string, bool) {
	token, err := decoder.Token()
	if err != nil {
		return "", false
	}
	key, ok := token.(string)
	return key, ok
}

// skipJSONValue tieu thu tron ven mot value ma khong cap phat noi dung. encoding/json
// khong co Skip, nen de quy theo Delim; do sau long cua payload proto huu han.
// mở đầu và ăn tới token đóng tương ứng, nên object/array lồng nhau không cần đệ quy tay.
func skipJSONValue(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, isDelim := token.(json.Delim)
	if !isDelim {
		return true // scalar da bi tieu thu chinh boi Token()
	}
	switch delim {
	case '{':
		for decoder.More() {
			if _, ok := nextObjectKey(decoder); !ok {
				return false
			}
			if !skipJSONValue(decoder) {
				return false
			}
		}
	case '[':
		for decoder.More() {
			if !skipJSONValue(decoder) {
				return false
			}
		}
	default:
		return false // Delim dong roi le
	}
	_, err = decoder.Token() // token dong cua object/array
	return err == nil
}

// readObjectKeys đọc danh sách key của object ngay trước mắt rồi ăn hết value của chúng.
func readObjectKeys(decoder *json.Decoder) ([]string, bool) {
	if !consumeObjectOpen(decoder) {
		return nil, false
	}
	keys := make([]string, 0, 4)
	for decoder.More() {
		key, ok := nextObjectKey(decoder)
		if !ok {
			return keys, false
		}
		keys = append(keys, key)
		if ok := skipJSONValue(decoder); !ok {
			return keys, false
		}
	}
	// ăn token đóng '}'
	if _, err := decoder.Token(); err != nil {
		return keys, false
	}
	return keys, true
}

// readSelectedContextPaths tìm mảng files trong selected_context và lấy path/relativePath của
// từng phần tử. Các field khác (rules, commands...) được Skip.
func readSelectedContextPaths(decoder *json.Decoder) ([]string, bool) {
	if !consumeObjectOpen(decoder) {
		return nil, false
	}
	paths := make([]string, 0, 4)
	for decoder.More() {
		key, ok := nextObjectKey(decoder)
		if !ok {
			return paths, false
		}
		if key != "files" {
			if ok := skipJSONValue(decoder); !ok {
				return paths, false
			}
			continue
		}
		if !consumeArrayOpen(decoder) {
			return paths, false
		}
		for decoder.More() {
			found, ok := readPathStringsFromObject(decoder)
			if !ok {
				return paths, false
			}
			paths = append(paths, found...)
		}
		if _, err := decoder.Token(); err != nil {
			return paths, false
		}
	}
	if _, err := decoder.Token(); err != nil {
		return paths, false
	}
	return paths, true
}

func consumeArrayOpen(decoder *json.Decoder) bool {
	token, err := decoder.Token()
	if err != nil {
		return false
	}
	delim, ok := token.(json.Delim)
	return ok && delim == '['
}

// readPathStringsFromObject đọc một object phần tử, gom value string của path/relativePath rồi
// ăn phần còn lại.
func readPathStringsFromObject(decoder *json.Decoder) ([]string, bool) {
	if !consumeObjectOpen(decoder) {
		// Phần tử có thể không phải object: bỏ qua nếu là scalar, trả lỗi nếu Delim lạ.
		if ok := skipJSONValue(decoder); !ok {
			return nil, false
		}
		return nil, true
	}
	values := make([]string, 0, 2)
	for decoder.More() {
		key, ok := nextObjectKey(decoder)
		if !ok {
			return values, false
		}
		switch key {
		case "path", "relativePath", "relative_path":
			token, err := decoder.Token()
			if err != nil {
				return values, false
			}
			if text, isString := token.(string); isString && strings.TrimSpace(text) != "" {
				values = append(values, text)
			}
		default:
			if ok := skipJSONValue(decoder); !ok {
				return values, false
			}
		}
	}
	if _, err := decoder.Token(); err != nil {
		return values, false
	}
	return values, true
}

// payloadMentionsAny là bộ lọc tiền kiểm rẻ trên byte đã lưu, dùng để bỏ qua protojson.Unmarshal
// cho những entry chắc chắn không chứa field cần đọc. So khớp một phần tên field (không cần
// biết camelCase hay snake_case) nên vẫn bắt được cả hai kiểu payload history.
func payloadMentionsAny(payload []byte, fragments ...string) bool {
	if len(payload) == 0 {
		return false
	}
	for _, fragment := range fragments {
		if bytes.Contains(payload, []byte(fragment)) {
			return true
		}
	}
	return false
}

// isTaskFilePath báo path có thuộc vòng làm việc của session không (được user attach hoặc bị
// edit tool ghi ở turn <= entryTurnSeq).
//
// Đây CHỈ là điều kiện chọn NGƯỠNG prune dài hơn, không phải miễn dịch vĩnh viễn: nếu miễn
// dịch vĩnh viễn thì mỗi file từng chạm tới sẽ giữ nguyên nội dung tới hết session (50 file ×
// ~8KB ≈ 400KB tool-result bị đóng băng, mà projectedConversationMaxTokens không phải bộ trim).
// Ngưỡng dài hơn vẫn phân rã theo khoảng cách nên history luôn tiến về stub.
func (scope replayPruneScope) isTaskFilePath(rawPath string, entryTurnSeq int64) bool {
	normalized := normalizeProtectedToolPath(rawPath)
	if normalized == "" || len(scope.protectedPaths) == 0 {
		return false
	}
	for _, candidate := range scope.protectedPaths {
		if candidate.turnSeq > entryTurnSeq {
			continue
		}
		// Lần chạm phải còn "ấm" so với turn của entry, nếu không một file attach từ turn 1
		// sẽ được coi là đang làm việc tới hết session.
		if entryTurnSeq-candidate.turnSeq > taskFileProtectionTurnSpan {
			continue
		}
		if taskFilePathsMatch(candidate.normalized, normalized) {
			return true
		}
	}
	return false
}

// taskFilePathsMatch khớp path theo BIÊN SEGMENT và từ chối khớp basename trần.
//
// Khớp đuôi tự do từng khiến "Row.tsx" bảo vệ luôn src/Row.tsx, frontend/Row.tsx và
// tests/Row.tsx; với các basename phổ biến (index.tsx, types.go, main.go) đây là over-match
// hàng loạt. Cho phép một phía tương đối (args của Read) khớp với phía tuyệt đối
// (request_context) nhưng phía ngắn hơn phải còn ít nhất một dấu '/', tức là một thư mục.
func taskFilePathsMatch(candidate string, path string) bool {
	if candidate == path {
		return true
	}
	shorter, longer := candidate, path
	if len(path) < len(candidate) {
		shorter, longer = path, candidate
	}
	if !strings.Contains(shorter, "/") {
		return false
	}
	return strings.HasSuffix(longer, "/"+shorter)
}

func normalizeProtectedToolPath(rawPath string) string {
	trimmed := strings.TrimSpace(filepath.ToSlash(rawPath))
	if trimmed == "" {
		return ""
	}
	trimmed = strings.ToLower(trimmed)
	for len(trimmed) > 1 && strings.HasSuffix(trimmed, "/") {
		trimmed = strings.TrimSuffix(trimmed, "/")
	}
	// Bỏ drive letter Windows để c:/proj/app.tsx và /proj/app.tsx so khớp được với nhau.
	if len(trimmed) >= 2 && trimmed[1] == ':' {
		trimmed = trimmed[2:]
	}
	for strings.HasPrefix(trimmed, "./") {
		trimmed = strings.TrimPrefix(trimmed, "./")
	}
	return trimmed
}

func isEditToolReplayName(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "Write", "Edit", "PatchEdit", "PatchEditLines", "PatchEditSpan":
		return true
	default:
		return false
	}
}

// extractEditedPathFromResult đọc path từ JSON result của edit tool khi arguments không có.
func extractEditedPathFromResult(resultText string) string {
	trimmed := strings.TrimSpace(resultText)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"path", "file_path", "filePath"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	if success, ok := payload["success"].(map[string]any); ok {
		for _, key := range []string{"path", "file_path", "filePath"} {
			if value, ok := success[key].(string); ok && strings.TrimSpace(value) != "" {
				return strings.TrimSpace(value)
			}
		}
	}
	return ""
}

const (
	skillReadPruneTurnDistance     = 2
	skillReadPruneToolCallDistance = 4
	// taskFilePrune* là ngưỡng dành cho file nằm trong vòng làm việc (được attach hoặc được
	// edit). File khám phá vẫn prune ở 4 turn / 8 tool result; file nhiệm vụ sống tới 12 turn /
	// 24 tool result: đủ để model không mù code giữa một refactor, nhưng vẫn phân rã để session
	// dài không giữ vĩnh viễn.
	taskFilePruneTurnDistance     = 12
	taskFilePruneToolCallDistance = 24
	// taskFileProtectionTurnSpan: lần chạm path phải xảy ra không xa hơn span này tính tới turn
	// của entry đang xét. Không có nó thì một file attach ở turn 1 sẽ được coi là "đang làm
	// việc" cho tới hết session.
	taskFileProtectionTurnSpan = 12
	// taskPathScanWindowTurns là trần số turn mà vòng dẫn xuất phải quét payload, suy ra từ hai
	// ngưỡng trên: entry cần bảo vệ có turn cách currentTurnSeq < taskFilePruneTurnDistance, và
	// lần chạm hợp lệ cách entry đó <= taskFileProtectionTurnSpan.
	taskPathScanWindowTurns = taskFilePruneTurnDistance + taskFileProtectionTurnSpan
)

// isSkillInstructionRead nhận hợp đồng skill của một Read.
//
// Ưu tiên ĐƯỜNG DẪN. Bản cũ chỉ xét nội dung nên khớp cả file thường tình cờ nhắc tới
// "/skills/" (README, script, file test) -> những file nhiệm vụ đó bị prune theo nhịp của
// skill. Chuỗi "\skills\" không cần thiết nữa vì normalizeProtectedToolPath đã đổi
// separator về '/'.
func isSkillInstructionRead(entryPath string, content string) bool {
	normalized := normalizeProtectedToolPath(entryPath)
	if strings.Contains(normalized, "/skills/") || strings.HasSuffix(normalized, "/skill.md") {
		return true
	}
	// Fallback theo nội dung: chỉ tin front-matter đặc trưng của skill trong repo này.
	return strings.Contains(content, "name: ak-")
}

func historicalToolResultPruneStub(conversation *ConversationFile, entry HistoryEntry, entryIndex int, scope replayPruneScope, toolName string, contentToTest string, arguments string) (string, bool) {
	if conversation == nil || entry.TurnSeq <= 0 || len(scope.toolCallDistances) == 0 {
		return "", false
	}
	toolCallDistance, ok := scope.toolCallDistances[entryIndex]
	if !ok {
		return "", false
	}
	currentTurnSeq := conversation.NextTurnSeq - 1
	if currentTurnSeq <= 0 || entry.TurnSeq >= currentTurnSeq {
		return "", false
	}
	turnDistance := currentTurnSeq - entry.TurnSeq
	if len(contentToTest) <= 2000 {
		return "", false
	}

	trimmedTool := strings.TrimSpace(toolName)
	// Chỉ Read/edit mới có khái niệm "file nhiệm vụ"; parse args + tra map cho mọi tool_result
	// là lãng phí vì Grep/Shell/Ls không bao giờ được bảo vệ theo path.
	entryPath := ""
	if strings.EqualFold(trimmedTool, "Read") || isEditToolReplayName(trimmedTool) {
		entryPath = extractPathFromArgs(arguments)
	}
	// File trong vòng làm việc được nới ngưỡng chứ không miễn dịch: đây là fix trực tiếp cho
	// việc model "không còn nhìn thấy code" giữa refactor (snapshot cũ stub file mục tiêu tới
	// 4 lần), đồng thời vẫn đảm bảo history phân rã khi task đã qua.
	turnThreshold := int64(4)
	toolCallThreshold := int64(8)
	if entryPath != "" && scope.isTaskFilePath(entryPath, entry.TurnSeq) {
		turnThreshold = taskFilePruneTurnDistance
		toolCallThreshold = taskFilePruneToolCallDistance
	}
	switch {
	case strings.EqualFold(trimmedTool, "Grep"):
		if turnDistance >= 2 || toolCallDistance >= 4 {
			return "[Previous grep output truncated to save context]", true
		}
	case strings.EqualFold(trimmedTool, "Glob"):
		if turnDistance >= 2 || toolCallDistance >= 4 {
			return "[Previous glob output truncated to save context]", true
		}
	case strings.EqualFold(trimmedTool, "Shell"):
		if turnDistance >= 4 || toolCallDistance >= 6 {
			cmd := extractShellCommandFromArgs(arguments)
			if len(cmd) > 60 {
				cmd = cmd[:60] + "..."
			}
			if cmd != "" {
				return fmt.Sprintf("[Previous shell output of %q truncated to save context]", cmd), true
			}
			return "[Previous shell output truncated to save context]", true
		}
	case strings.EqualFold(trimmedTool, "Ls") || strings.EqualFold(trimmedTool, "DirectoryList"):
		if turnDistance >= 4 || toolCallDistance >= 6 {
			return "[Previous directory listing truncated to save context]", true
		}
	case strings.EqualFold(trimmedTool, "Read"):
		if strings.Contains(contentToTest, "data_blob_id") || strings.Contains(contentToTest, "dataBlobId") {
			return "", false
		}
		if isSkillInstructionRead(entryPath, contentToTest) {
			if turnDistance >= skillReadPruneTurnDistance || toolCallDistance >= skillReadPruneToolCallDistance {
				return "[Previous skill instructions omitted to save context]", true
			}
			return "", false
		}
		if turnDistance >= turnThreshold || toolCallDistance >= toolCallThreshold {
			if entryPath != "" {
				return fmt.Sprintf("[Previous Read of %q truncated to save context; re-read if needed]", entryPath), true
			}
			return "[Previous Read output truncated to save context; re-read if needed]", true
		}
	case trimmedTool == "CallMcpTool" || trimmedTool == "FetchMcpResource" || trimmedTool == "ListMcpResources" || trimmedTool == "WebFetch" || trimmedTool == "WebSearch":
		if turnDistance >= 4 || toolCallDistance >= 8 {
			return fmt.Sprintf("[Previous %s output truncated to save context]", trimmedTool), true
		}
	case isEditToolReplayName(trimmedTool):
		if turnDistance >= turnThreshold || toolCallDistance >= toolCallThreshold {
			if entryPath != "" {
				return fmt.Sprintf("[Previous %s diff for %q truncated to save context]", trimmedTool, entryPath), true
			}
			return fmt.Sprintf("[Previous %s diff truncated to save context]", trimmedTool), true
		}
	}
	return "", false
}

func extractPathFromArgs(argsStr string) string {
	if strings.TrimSpace(argsStr) == "" {
		return ""
	}
	var args struct {
		Path     string `json:"path"`
		FilePath string `json:"file_path"`
	}
	if err := json.Unmarshal([]byte(argsStr), &args); err == nil {
		return firstNonEmpty(strings.TrimSpace(args.Path), strings.TrimSpace(args.FilePath))
	}
	return ""
}

func extractShellCommandFromArgs(argsStr string) string {
	if strings.TrimSpace(argsStr) == "" {
		return ""
	}
	var args struct {
		Command string `json:"command"`
	}
	if err := json.Unmarshal([]byte(argsStr), &args); err == nil {
		return strings.TrimSpace(args.Command)
	}
	return ""
}

// ProjectLegacyCheckpoint 按需从 JSON history 投影出兼容旧客户端的 checkpoint 结构。
func (projector *HistoryProjector) ProjectLegacyCheckpoint(conversation *ConversationFile) (*agentv1.ConversationStateStructure, error) {
	projection, err := projector.ProjectCheckpointProjection(conversation)
	if err != nil || projection == nil {
		return nil, err
	}
	return projection.State, nil
}

// ProjectCheckpointProjection 同时返回 checkpoint 状态及其引用的内容寻址 Blob。
func (projector *HistoryProjector) ProjectCheckpointProjection(conversation *ConversationFile) (*CheckpointProjection, error) {
	blobs := newCheckpointBlobGraph()
	state := &agentv1.ConversationStateStructure{
		TokenDetails: &agentv1.ConversationTokenDetails{
			UsedTokens: conversationTokenDetailsUsedTokens(conversation),
			MaxTokens:  conversationTokenDetailsMaxTokens(conversation),
		},
		Summary:          latestCompactionSummaryBytes(conversation),
		SummaryArchive:   previousCompactionSummaryBytes(conversation),
		SummaryArchives:  compactionSummaryArchives(conversation),
		SelfSummaryCount: uint32(len(compactionSummaryTexts(conversation))),
	}
	if conversation == nil {
		mode := agentv1.AgentMode_AGENT_MODE_AGENT
		state.Mode = &mode
		return &CheckpointProjection{State: state}, nil
	}
	mode, err := parseModeAlias(conversation.Mode)
	if err != nil {
		return nil, err
	}
	state.Mode = &mode
	structuredState, err := projectConversationStructuredState(conversation)
	if err != nil {
		return nil, err
	}
	if structuredState.HasPlan {
		state.Plan = encodeConversationPlanBytes(structuredState.PlanText)
	}
	state.Plans = clonePlanRegistryEntries(structuredState.Plans)
	if structuredState.HasTodos {
		state.Todos = encodeConversationTodoBytes(structuredState.Todos)
	}
	turnIDs, err := projectCheckpointTurnBlobs(conversation, blobs)
	if err != nil {
		return nil, err
	}
	state.Turns = append(cloneByteSlices(conversation.ImportedTurnIDs), turnIDs...)
	replayMessages, err := projector.ProjectPromptReplay(conversation)
	if err != nil {
		return nil, err
	}
	promptReplay := make([]promptengine.Message, 0, len(replayMessages))
	for _, message := range replayMessages {
		promptReplay = append(promptReplay, promptengine.Message{
			Role:                            message.Role,
			Content:                         message.Content,
			ContentParts:                    toPromptContentParts(message.ContentParts),
			ReasoningContent:                message.ReasoningContent,
			ReasoningSignature:              message.ReasoningSignature,
			ReasoningSignatureSource:        message.ReasoningSignatureSource,
			OpenAIResponsesReasoningID:      message.OpenAIResponsesReasoningID,
			OpenAIResponsesReasoningStatus:  message.OpenAIResponsesReasoningStatus,
			OpenAIResponsesReasoningSummary: append(json.RawMessage(nil), message.OpenAIResponsesReasoningSummary...),
			ToolCalls:                       toPromptToolCalls(message.ToolCalls),
			ToolCallID:                      message.ToolCallID,
			Name:                            message.Name,
		})
	}
	promptReplay = filterCheckpointPersistentToolReplay(promptReplay)
	rootPromptMessages, err := promptengine.EncodeReplayMessages(promptReplay)
	if err != nil {
		return nil, err
	}
	state.RootPromptMessagesJson = rootPromptMessages
	return &CheckpointProjection{State: state, Blobs: blobs.list()}, nil
}

func projectCheckpointTurnBlobs(conversation *ConversationFile, blobs *checkpointBlobGraph) ([][]byte, error) {
	if conversation == nil || blobs == nil {
		return nil, nil
	}
	grouped := make(map[int64][]HistoryEntry)
	order := make([]int64, 0, conversation.NextTurnSeq)
	for _, entry := range checkpointProjectionEntries(conversation.Entries) {
		if entry.TurnSeq <= 0 {
			continue
		}
		if _, ok := grouped[entry.TurnSeq]; !ok {
			order = append(order, entry.TurnSeq)
		}
		grouped[entry.TurnSeq] = append(grouped[entry.TurnSeq], entry)
	}
	logicalTurns := make([][]HistoryEntry, 0, len(order))
	for _, turnSeq := range order {
		entries := grouped[turnSeq]
		if checkpointTurnHasUserMessage(entries) {
			logicalTurns = append(logicalTurns, append([]HistoryEntry(nil), entries...))
			continue
		}
		if len(logicalTurns) == 0 {
			continue
		}
		last := len(logicalTurns) - 1
		logicalTurns[last] = append(logicalTurns[last], entries...)
	}

	turnIDs := make([][]byte, 0, len(logicalTurns))
	for _, entries := range logicalTurns {
		completedToolCalls, err := collectCheckpointCompletedToolCalls(entries)
		if err != nil {
			return nil, err
		}
		var userMessageID []byte
		var turnRequestID string
		steps := make([]*agentv1.ConversationStep, 0, len(entries))
		seenToolCalls := make(map[string]struct{})
		openToolCalls := make(map[string]struct{})
		for _, entry := range entries {
			if turnRequestID == "" {
				turnRequestID = strings.TrimSpace(entry.RequestID)
			}
			switch strings.TrimSpace(entry.Kind) {
			case "user_message":
				userMessage := &agentv1.UserMessage{}
				if err := protojson.Unmarshal(entry.Payload, userMessage); err != nil {
					return nil, fmt.Errorf("decode checkpoint user_message: %w", err)
				}
				payload, err := proto.Marshal(userMessage)
				if err != nil {
					return nil, err
				}
				userMessageID = blobs.add(payload)
			case "assistant_text":
				var payload assistantTextPayload
				if err := json.Unmarshal(entry.Payload, &payload); err != nil {
					return nil, err
				}
				if strings.TrimSpace(payload.Text) == "" && strings.TrimSpace(payload.ReasoningContent) != "" && len(openToolCalls) > 0 {
					continue
				}
				if strings.TrimSpace(payload.ReasoningContent) != "" {
					steps = append(steps, &agentv1.ConversationStep{
						Message: &agentv1.ConversationStep_ThinkingMessage{
							ThinkingMessage: &agentv1.ThinkingMessage{Text: payload.ReasoningContent},
						},
					})
				}
				if strings.TrimSpace(payload.Text) == "" {
					continue
				}
				steps = append(steps, &agentv1.ConversationStep{
					Message: &agentv1.ConversationStep_AssistantMessage{
						AssistantMessage: &agentv1.AssistantMessage{Text: strings.TrimSpace(payload.Text)},
					},
				})
			case "tool_call":
				var payload toolCallEntryPayload
				if err := json.Unmarshal(entry.Payload, &payload); err != nil {
					return nil, err
				}
				if strings.TrimSpace(payload.ReasoningContent) != "" {
					steps = append(steps, &agentv1.ConversationStep{
						Message: &agentv1.ConversationStep_ThinkingMessage{
							ThinkingMessage: &agentv1.ThinkingMessage{Text: payload.ReasoningContent},
						},
					})
				}
				toolCall := &agentv1.ToolCall{}
				toolCallID := strings.TrimSpace(payload.ToolCallID)
				if err := protojson.Unmarshal(payload.ToolCall, toolCall); err != nil {
					return nil, err
				}
				if completedPayload := completedToolCalls[toolCallID]; len(completedPayload) > 0 {
					completedToolCall := &agentv1.ToolCall{}
					if err := protojson.Unmarshal(completedPayload, completedToolCall); err != nil {
						return nil, err
					}
					proto.Merge(toolCall, completedToolCall)
				}
				steps = append(steps, &agentv1.ConversationStep{
					Message: &agentv1.ConversationStep_ToolCall{ToolCall: toolCall},
				})
				if toolCallID != "" {
					seenToolCalls[toolCallID] = struct{}{}
					openToolCalls[toolCallID] = struct{}{}
				}
			case "tool_result":
				var payload toolResultEntryPayload
				if err := json.Unmarshal(entry.Payload, &payload); err != nil {
					return nil, err
				}
				toolCallID := strings.TrimSpace(payload.ToolCallID)
				if toolCallID != "" {
					delete(openToolCalls, toolCallID)
				}
				if _, ok := seenToolCalls[toolCallID]; ok {
					continue
				}
				if strings.TrimSpace(payload.ReasoningContent) != "" {
					steps = append(steps, &agentv1.ConversationStep{
						Message: &agentv1.ConversationStep_ThinkingMessage{
							ThinkingMessage: &agentv1.ThinkingMessage{Text: payload.ReasoningContent},
						},
					})
				}
				if len(payload.ToolCall) == 0 {
					continue
				}
				toolCall := &agentv1.ToolCall{}
				if err := protojson.Unmarshal(payload.ToolCall, toolCall); err != nil {
					return nil, err
				}
				steps = append(steps, &agentv1.ConversationStep{
					Message: &agentv1.ConversationStep_ToolCall{ToolCall: toolCall},
				})
			}
		}
		if len(userMessageID) == 0 {
			continue
		}
		stepIDs := make([][]byte, 0, len(steps))
		for _, step := range steps {
			stepID, err := addCheckpointStepBlob(blobs, step)
			if err != nil {
				return nil, err
			}
			stepIDs = append(stepIDs, stepID)
		}
		agentTurn := &agentv1.AgentConversationTurnStructure{
			UserMessage: userMessageID,
			Steps:       stepIDs,
		}
		if turnRequestID != "" {
			agentTurn.RequestId = &turnRequestID
		}
		turnPayload, err := proto.Marshal(&agentv1.ConversationTurnStructure{
			Turn: &agentv1.ConversationTurnStructure_AgentConversationTurn{
				AgentConversationTurn: agentTurn,
			},
		})
		if err != nil {
			return nil, err
		}
		turnIDs = append(turnIDs, blobs.add(turnPayload))
	}
	return turnIDs, nil
}

func checkpointTurnHasUserMessage(entries []HistoryEntry) bool {
	for _, entry := range entries {
		if strings.TrimSpace(entry.Kind) == "user_message" {
			return true
		}
	}
	return false
}

func collectCheckpointCompletedToolCalls(entries []HistoryEntry) (map[string]json.RawMessage, error) {
	completed := make(map[string]json.RawMessage)
	for _, entry := range entries {
		if strings.TrimSpace(entry.Kind) != "tool_result" {
			continue
		}
		var payload toolResultEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			return nil, err
		}
		if toolCallID := strings.TrimSpace(payload.ToolCallID); toolCallID != "" && len(payload.ToolCall) > 0 {
			completed[toolCallID] = payload.ToolCall
		}
	}
	return completed, nil
}

func addCheckpointStepBlob(blobs *checkpointBlobGraph, step *agentv1.ConversationStep) ([]byte, error) {
	payload, err := proto.Marshal(step)
	if err != nil {
		return nil, err
	}
	return blobs.add(payload), nil
}

func conversationTokenDetailsUsedTokens(conversation *ConversationFile) uint32 {
	if conversation == nil {
		return 0
	}
	return conversation.TokenDetailsUsedTokens
}

func conversationTokenDetailsMaxTokens(conversation *ConversationFile) uint32 {
	if conversation == nil || conversation.TokenDetailsMaxTokens == 0 {
		return projectedConversationMaxTokens
	}
	return conversation.TokenDetailsMaxTokens
}

func latestCompactionSummaryBytes(conversation *ConversationFile) []byte {
	texts := compactionSummaryTexts(conversation)
	if len(texts) == 0 {
		return nil
	}
	return encodeConversationSummaryBytes(texts[len(texts)-1])
}

func previousCompactionSummaryBytes(conversation *ConversationFile) []byte {
	texts := compactionSummaryTexts(conversation)
	if len(texts) < 2 {
		return nil
	}
	return encodeConversationSummaryBytes(texts[len(texts)-2])
}

func compactionSummaryArchives(conversation *ConversationFile) [][]byte {
	texts := compactionSummaryTexts(conversation)
	if len(texts) == 0 {
		return nil
	}
	archives := make([][]byte, 0, len(texts))
	for _, text := range texts {
		if encoded := encodeConversationSummaryBytes(text); len(encoded) > 0 {
			archives = append(archives, encoded)
		}
	}
	return archives
}

func compactionSummaryTexts(conversation *ConversationFile) []string {
	if conversation == nil || len(conversation.Entries) == 0 {
		return nil
	}
	texts := make([]string, 0)
	for _, entry := range conversation.Entries {
		if !isCompactionSummaryKind(entry.Kind) {
			continue
		}
		if text, ok := decodeCompactionSummaryEntry(entry); ok {
			texts = append(texts, text)
		}
	}
	return texts
}

func isCompactionSummaryKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "compaction_summary", "compacted_summary":
		return true
	default:
		return false
	}
}

func applyPromptProviderMetadataToFirstToolCall(message *promptengine.Message, providerItemID string, providerCallID string, providerStatus string) {
	if message == nil || len(message.ToolCalls) == 0 {
		return
	}
	message.ToolCalls[0].OpenAIResponsesID = strings.TrimSpace(providerItemID)
	message.ToolCalls[0].OpenAIResponsesCallID = strings.TrimSpace(providerCallID)
	message.ToolCalls[0].OpenAIResponsesStatus = strings.TrimSpace(providerStatus)
}

func normalizeReplayMessageSequence(messages []modeladapter.Message) []modeladapter.Message {
	if len(messages) == 0 {
		return nil
	}
	normalized := make([]modeladapter.Message, 0, len(messages))
	for _, item := range messages {
		message := cloneReplayModelMessage(item)
		if mergeReplayAssistantToolCalls(&normalized, message) {
			continue
		}
		normalized = append(normalized, message)
	}
	normalized = filterProviderSuppressedToolReplayMessages(normalized)
	normalized = coalesceInterleavedReplayToolBatches(normalized)
	return trimReplayDanglingAssistantToolCalls(normalized)
}

func filterProviderSuppressedToolReplayMessages(messages []modeladapter.Message) []modeladapter.Message {
	if len(messages) == 0 {
		return nil
	}
	filtered := make([]modeladapter.Message, 0, len(messages))
	skippedToolCallIDs := make(map[string]struct{})
	for _, item := range messages {
		message := cloneReplayModelMessage(item)
		if strings.TrimSpace(message.Role) == "assistant" && len(message.ToolCalls) > 0 {
			nextToolCalls := make([]modeladapter.ToolCallDescriptor, 0, len(message.ToolCalls))
			for _, toolCall := range message.ToolCalls {
				if isProviderPromptReplaySuppressedToolName(toolCall.Function.Name) {
					if toolCallID := strings.TrimSpace(toolCall.ID); toolCallID != "" {
						skippedToolCallIDs[toolCallID] = struct{}{}
					}
					continue
				}
				toolCall.Index = len(nextToolCalls)
				nextToolCalls = append(nextToolCalls, toolCall)
			}
			if len(nextToolCalls) == 0 && strings.TrimSpace(message.Content) == "" && len(message.ContentParts) == 0 && !hasReplayableReasoningPayload(message.ReasoningContent, message.ReasoningSignature, message.ReasoningSignatureSource) {
				continue
			}
			message.ToolCalls = nextToolCalls
			filtered = append(filtered, message)
			continue
		}
		if strings.TrimSpace(message.Role) == "tool" {
			if _, ok := skippedToolCallIDs[strings.TrimSpace(message.ToolCallID)]; ok {
				continue
			}
			if isProviderPromptReplaySuppressedToolName(message.Name) {
				continue
			}
		}
		filtered = append(filtered, message)
	}
	return filtered
}

func isProviderPromptReplaySuppressedToolName(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "GenerateImage":
		return true
	default:
		return false
	}
}

func cloneReplayModelMessage(message modeladapter.Message) modeladapter.Message {
	cloned := message
	if len(message.ContentParts) > 0 {
		cloned.ContentParts = append([]modeladapter.ContentPart(nil), message.ContentParts...)
	}
	if len(message.ToolCalls) > 0 {
		cloned.ToolCalls = append([]modeladapter.ToolCallDescriptor(nil), message.ToolCalls...)
	}
	if len(message.OpenAIResponsesReasoningSummary) > 0 {
		cloned.OpenAIResponsesReasoningSummary = append(json.RawMessage(nil), message.OpenAIResponsesReasoningSummary...)
	}
	return cloned
}

func mergeReplayAssistantToolCalls(messages *[]modeladapter.Message, message modeladapter.Message) bool {
	if len(*messages) == 0 {
		return false
	}
	last := &(*messages)[len(*messages)-1]
	if !canMergeReplayAssistantToolCalls(*last, message) {
		return false
	}
	startIndex := len(last.ToolCalls)
	for index, toolCall := range message.ToolCalls {
		item := toolCall
		item.Index = startIndex + index
		last.ToolCalls = append(last.ToolCalls, item)
	}
	last.ReasoningContent = mergeReplayReasoning(last.ReasoningContent, message.ReasoningContent)
	mergeReplayReasoningMetadata(last, message)
	return true
}

func canMergeReplayAssistantToolCalls(last modeladapter.Message, current modeladapter.Message) bool {
	if strings.TrimSpace(last.Role) != "assistant" || strings.TrimSpace(current.Role) != "assistant" {
		return false
	}
	if len(last.ToolCalls) == 0 || len(current.ToolCalls) == 0 {
		return false
	}
	if strings.TrimSpace(last.ToolCallID) != "" || strings.TrimSpace(last.Name) != "" {
		return false
	}
	if strings.TrimSpace(current.ToolCallID) != "" || strings.TrimSpace(current.Name) != "" {
		return false
	}
	if strings.TrimSpace(current.Content) != "" || len(current.ContentParts) > 0 {
		return false
	}
	return true
}

func coalesceInterleavedReplayToolBatches(messages []modeladapter.Message) []modeladapter.Message {
	if len(messages) == 0 {
		return nil
	}
	normalized := make([]modeladapter.Message, 0, len(messages))
	for index := 0; index < len(messages); index++ {
		message := cloneReplayModelMessage(messages[index])
		groupID := replayAssistantToolGroupID(message)
		if groupID == "" {
			normalized = append(normalized, message)
			continue
		}

		batch := message
		toolResults := make(map[string]modeladapter.Message)
		toolResultOrder := make([]string, 0)
		changed := false
		nextIndex := index + 1
		for nextIndex < len(messages) {
			next := cloneReplayModelMessage(messages[nextIndex])
			if strings.TrimSpace(next.Role) == "tool" && replayToolCallGroupID(next.ToolCallID) == groupID {
				toolCallID := strings.TrimSpace(next.ToolCallID)
				if _, ok := toolResults[toolCallID]; !ok {
					toolResultOrder = append(toolResultOrder, toolCallID)
				}
				toolResults[toolCallID] = next
				changed = true
				nextIndex++
				continue
			}
			if replayAssistantToolGroupID(next) == groupID && canMergeReplayAssistantToolCalls(batch, next) {
				startIndex := len(batch.ToolCalls)
				for toolIndex, toolCall := range next.ToolCalls {
					item := toolCall
					item.Index = startIndex + toolIndex
					batch.ToolCalls = append(batch.ToolCalls, item)
				}
				batch.ReasoningContent = mergeReplayReasoning(batch.ReasoningContent, next.ReasoningContent)
				mergeReplayReasoningMetadata(&batch, next)
				changed = true
				nextIndex++
				continue
			}
			break
		}

		if !changed {
			normalized = append(normalized, message)
			continue
		}
		normalized = append(normalized, batch)
		emittedResults := make(map[string]struct{}, len(toolResults))
		for _, toolCall := range batch.ToolCalls {
			toolCallID := strings.TrimSpace(toolCall.ID)
			result, ok := toolResults[toolCallID]
			if !ok {
				continue
			}
			normalized = append(normalized, result)
			emittedResults[toolCallID] = struct{}{}
		}
		for _, toolCallID := range toolResultOrder {
			if _, ok := emittedResults[toolCallID]; ok {
				continue
			}
			normalized = append(normalized, toolResults[toolCallID])
		}
		index = nextIndex - 1
	}
	return normalized
}

func replayAssistantToolGroupID(message modeladapter.Message) string {
	if strings.TrimSpace(message.Role) != "assistant" || len(message.ToolCalls) == 0 {
		return ""
	}
	groupID := ""
	for _, toolCall := range message.ToolCalls {
		nextGroupID := replayToolCallGroupID(toolCall.ID)
		if nextGroupID == "" {
			return ""
		}
		if groupID == "" {
			groupID = nextGroupID
			continue
		}
		if groupID != nextGroupID {
			return ""
		}
	}
	return groupID
}

func replayToolCallGroupID(toolCallID string) string {
	trimmed := strings.TrimSpace(toolCallID)
	if trimmed == "" {
		return ""
	}
	if namespace, _, ok := strings.Cut(trimmed, "::"); ok {
		return strings.TrimSpace(namespace)
	}
	if strings.HasPrefix(trimmed, "tc_") {
		parts := strings.SplitN(trimmed, "_", 3)
		if len(parts) >= 2 && strings.TrimSpace(parts[1]) != "" {
			return "tc_" + strings.TrimSpace(parts[1])
		}
	}
	return ""
}

func mergeReplayReasoning(left string, right string) string {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	switch {
	case left == "":
		return right
	case right == "", right == left:
		return left
	default:
		return left + "\n\n" + right
	}
}

func mergeReplayReasoningSignature(left string, right string) string {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	switch {
	case left == "":
		return right
	case right == "", right == left:
		return left
	default:
		return ""
	}
}

func mergeReplayReasoningSignatureSource(left string, right string) string {
	left = strings.TrimSpace(left)
	right = strings.TrimSpace(right)
	switch {
	case left == "":
		return right
	case right == "", right == left:
		return left
	default:
		return ""
	}
}

func mergeReplayReasoningMetadata(last *modeladapter.Message, current modeladapter.Message) {
	if last == nil {
		return
	}
	leftSignature := strings.TrimSpace(last.ReasoningSignature)
	rightSignature := strings.TrimSpace(current.ReasoningSignature)
	mergedSignature := mergeReplayReasoningSignature(leftSignature, rightSignature)
	last.ReasoningSignature = mergedSignature
	if mergedSignature == "" {
		last.ReasoningSignatureSource = ""
		last.OpenAIResponsesReasoningID = ""
		last.OpenAIResponsesReasoningStatus = ""
		last.OpenAIResponsesReasoningSummary = nil
		return
	}
	if leftSignature == "" && rightSignature != "" {
		last.ReasoningSignatureSource = strings.TrimSpace(current.ReasoningSignatureSource)
		last.OpenAIResponsesReasoningID = current.OpenAIResponsesReasoningID
		last.OpenAIResponsesReasoningStatus = current.OpenAIResponsesReasoningStatus
		last.OpenAIResponsesReasoningSummary = append(json.RawMessage(nil), current.OpenAIResponsesReasoningSummary...)
		return
	}
	if leftSignature == rightSignature {
		last.ReasoningSignatureSource = mergeReplayReasoningSignatureSource(last.ReasoningSignatureSource, current.ReasoningSignatureSource)
		if strings.TrimSpace(last.OpenAIResponsesReasoningID) == "" {
			last.OpenAIResponsesReasoningID = current.OpenAIResponsesReasoningID
		}
		if strings.TrimSpace(last.OpenAIResponsesReasoningStatus) == "" {
			last.OpenAIResponsesReasoningStatus = current.OpenAIResponsesReasoningStatus
		}
		if len(last.OpenAIResponsesReasoningSummary) == 0 {
			last.OpenAIResponsesReasoningSummary = append(json.RawMessage(nil), current.OpenAIResponsesReasoningSummary...)
		}
	}
}

// replayToolResponseWindowEnd 返回 assistant tool-call 消息的响应收集窗口右边界（不含）。
// 窗口内除了 tool 结果消息，还允许出现同轮穿插的纯文本 assistant 消息：
// 部分模型（如 gpt-5.3-codex-spark）会在同一条响应里先输出 function_call 再输出说明文本，
// 落盘顺序为 tool_call → assistant_text → tool_result，若只收集紧邻的 tool 消息，
// 会把有结果回放的调用误判为悬空。
func replayToolResponseWindowEnd(messages []modeladapter.Message, index int) int {
	end := index + 1
	for end < len(messages) {
		candidate := messages[end]
		switch {
		case strings.TrimSpace(candidate.Role) == "tool":
			end++
		case strings.TrimSpace(candidate.Role) == "assistant" && len(candidate.ToolCalls) == 0:
			end++
		default:
			return end
		}
	}
	return end
}

func trimReplayDanglingAssistantToolCalls(messages []modeladapter.Message) []modeladapter.Message {
	if len(messages) == 0 {
		return nil
	}
	survivingToolCallIDs := make(map[string]struct{})
	for index, message := range messages {
		if strings.TrimSpace(message.Role) != "assistant" || len(message.ToolCalls) == 0 {
			continue
		}
		responded := make(map[string]struct{}, len(message.ToolCalls))
		for scan := index + 1; scan < replayToolResponseWindowEnd(messages, index); scan++ {
			if strings.TrimSpace(messages[scan].Role) != "tool" {
				continue
			}
			if toolCallID := strings.TrimSpace(messages[scan].ToolCallID); toolCallID != "" {
				responded[toolCallID] = struct{}{}
			}
		}
		for _, toolCall := range message.ToolCalls {
			if toolCallID := strings.TrimSpace(toolCall.ID); toolCallID != "" {
				if _, ok := responded[toolCallID]; ok {
					survivingToolCallIDs[toolCallID] = struct{}{}
				}
			}
		}
	}
	trimmed := make([]modeladapter.Message, 0, len(messages))
	for _, item := range messages {
		message := cloneReplayModelMessage(item)
		if strings.TrimSpace(message.Role) == "assistant" && len(message.ToolCalls) > 0 {
			nextToolCalls := make([]modeladapter.ToolCallDescriptor, 0, len(message.ToolCalls))
			for _, toolCall := range message.ToolCalls {
				if _, ok := survivingToolCallIDs[strings.TrimSpace(toolCall.ID)]; !ok {
					continue
				}
				toolCall.Index = len(nextToolCalls)
				nextToolCalls = append(nextToolCalls, toolCall)
			}
			if len(nextToolCalls) == 0 {
				if strings.TrimSpace(message.Content) == "" && len(message.ContentParts) == 0 && !hasReplayableReasoningPayload(message.ReasoningContent, message.ReasoningSignature, message.ReasoningSignatureSource) {
					continue
				}
				message.ToolCalls = nil
			} else {
				message.ToolCalls = nextToolCalls
			}
			trimmed = append(trimmed, message)
			continue
		}
		if strings.TrimSpace(message.Role) == "tool" && strings.TrimSpace(message.ToolCallID) != "" {
			if _, ok := survivingToolCallIDs[strings.TrimSpace(message.ToolCallID)]; !ok {
				continue
			}
		}
		trimmed = append(trimmed, message)
	}
	return trimmed
}

func shouldPersistCheckpointReplayToolResultName(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "PatchEdit", "PatchEditLines", "PatchEditSpan", "Edit", "Write", "GenerateImage":
		return true
	default:
		return false
	}
}

func filterCheckpointPersistentToolReplay(messages []promptengine.Message) []promptengine.Message {
	if len(messages) == 0 {
		return nil
	}
	filtered := make([]promptengine.Message, 0, len(messages))
	skippedToolCallIDs := make(map[string]struct{})
	for _, message := range messages {
		if strings.TrimSpace(message.Role) == "assistant" && len(message.ToolCalls) > 0 {
			nextToolCalls := make([]promptengine.ToolCallDescriptor, 0, len(message.ToolCalls))
			for _, toolCall := range message.ToolCalls {
				if !shouldPersistCheckpointReplayToolResultName(toolCall.Function.Name) {
					skippedToolCallIDs[strings.TrimSpace(toolCall.ID)] = struct{}{}
					continue
				}
				nextToolCalls = append(nextToolCalls, toolCall)
			}
			if len(nextToolCalls) == 0 && strings.TrimSpace(message.Content) == "" && !hasReplayableReasoningPayload(message.ReasoningContent, message.ReasoningSignature, message.ReasoningSignatureSource) {
				continue
			}
			message.ToolCalls = nextToolCalls
			filtered = append(filtered, message)
			continue
		}
		if strings.TrimSpace(message.Role) == "tool" {
			if _, ok := skippedToolCallIDs[strings.TrimSpace(message.ToolCallID)]; ok {
				continue
			}
			if !shouldPersistCheckpointReplayToolResultName(message.Name) {
				continue
			}
		}
		filtered = append(filtered, message)
	}
	return filtered
}

func restoreImportedReplayUserMessages(messages []promptengine.Message, importedTurns [][]byte, blobs importedBlobStore) []promptengine.Message {
	if len(messages) == 0 || len(importedTurns) == 0 {
		return messages
	}
	cursor := 0
	for _, rawTurn := range importedTurns {
		if len(rawTurn) == 0 {
			continue
		}
		turn, _, err := decodeImportedTurn(rawTurn, blobs)
		if err != nil || turn == nil {
			continue
		}
		agentTurn := turn.GetAgentConversationTurn()
		if agentTurn == nil || len(agentTurn.GetUserMessage()) == 0 {
			continue
		}
		userMessage, err := decodeImportedUserMessage(agentTurn.GetUserMessage(), blobs)
		if err != nil {
			continue
		}
		replay, ok := promptengine.BuildUserMessageReplayMessage(userMessage)
		if !ok || len(replay.ContentParts) == 0 {
			continue
		}
		for cursor < len(messages) {
			if strings.TrimSpace(messages[cursor].Role) == "user" &&
				strings.TrimSpace(messages[cursor].Content) == strings.TrimSpace(replay.Content) {
				if len(messages[cursor].ContentParts) == 0 {
					messages[cursor].ContentParts = replay.ContentParts
				}
				if strings.TrimSpace(messages[cursor].Content) == "" {
					messages[cursor].Content = replay.Content
				}
				cursor++
				break
			}
			cursor++
		}
	}
	return messages
}

func isLegacyPlainWriteReplay(toolName string, hasStructuredToolCall bool) bool {
	return !hasStructuredToolCall && strings.TrimSpace(toolName) == "Write"
}

func overrideToolReplayFromEntry(messages []promptengine.Message, toolName string, arguments string) {
	overrideName := strings.TrimSpace(toolName)
	overrideArgs := strings.TrimSpace(arguments)
	if overrideName == "" || len(messages) == 0 {
		return
	}
	for index := range messages {
		switch strings.TrimSpace(messages[index].Role) {
		case "assistant":
			if len(messages[index].ToolCalls) == 0 {
				continue
			}
			for toolIndex := range messages[index].ToolCalls {
				currentName := strings.TrimSpace(messages[index].ToolCalls[toolIndex].Function.Name)
				effectiveName := effectiveReplayToolName(currentName, overrideName)
				effectiveArgs := firstNonEmpty(
					overrideArgs,
					strings.TrimSpace(messages[index].ToolCalls[toolIndex].Function.Arguments),
					"{}",
				)
				if isLegacyPatchEditToolName(overrideName) {
					effectiveArgs = firstNonEmpty(strings.TrimSpace(messages[index].ToolCalls[toolIndex].Function.Arguments), "{}")
				}
				messages[index].ToolCalls[toolIndex].Function.Name = effectiveName
				messages[index].ToolCalls[toolIndex].Function.Arguments = firstNonEmpty(effectiveArgs, "{}")
			}
		case "tool":
			messages[index].Name = effectiveReplayToolName(strings.TrimSpace(messages[index].Name), overrideName)
		}
	}
}

func overrideModelToolReplayFromEntry(message *modeladapter.Message, toolName string, arguments string) {
	if message == nil {
		return
	}
	overrideName := strings.TrimSpace(toolName)
	overrideArgs := strings.TrimSpace(arguments)
	if overrideName == "" {
		return
	}
	switch strings.TrimSpace(message.Role) {
	case "assistant":
		if len(message.ToolCalls) == 0 {
			return
		}
		for index := range message.ToolCalls {
			currentName := strings.TrimSpace(message.ToolCalls[index].Function.Name)
			effectiveName := effectiveReplayToolName(currentName, overrideName)
			effectiveArgs := firstNonEmpty(
				overrideArgs,
				strings.TrimSpace(message.ToolCalls[index].Function.Arguments),
				"{}",
			)
			if isLegacyPatchEditToolName(overrideName) {
				effectiveArgs = firstNonEmpty(strings.TrimSpace(message.ToolCalls[index].Function.Arguments), "{}")
			}
			message.ToolCalls[index].Function.Name = effectiveName
			message.ToolCalls[index].Function.Arguments = firstNonEmpty(effectiveArgs, "{}")
		}
	case "tool":
		message.Name = effectiveReplayToolName(strings.TrimSpace(message.Name), overrideName)
	}
}

func effectiveReplayToolName(currentName string, overrideName string) string {
	if isLegacyPatchEditToolName(currentName) || isLegacyPatchEditToolName(overrideName) {
		return "Edit"
	}
	switch strings.TrimSpace(currentName) {
	case "PatchEdit", "Edit", "Write":
		switch strings.TrimSpace(overrideName) {
		case "PatchEdit":
			return strings.TrimSpace(overrideName)
		case "Edit":
			return "Edit"
		case "Write":
			return "Write"
		}
		return strings.TrimSpace(currentName)
	default:
		return strings.TrimSpace(overrideName)
	}
}

func isLegacyPatchEditToolName(name string) bool {
	switch strings.TrimSpace(name) {
	case "PatchEditLines", "PatchEditSpan":
		return true
	default:
		return false
	}
}

func isLegacyPlainWriteToolCall(toolCall promptengine.ToolCallDescriptor) bool {
	if strings.TrimSpace(toolCall.Function.Name) != "Write" {
		return false
	}
	args := strings.TrimSpace(toolCall.Function.Arguments)
	return args == "" || args == "{}" || args == "null"
}

func filterLegacyPlainWriteReplay(messages []promptengine.Message) []promptengine.Message {
	if len(messages) == 0 {
		return nil
	}
	filtered := make([]promptengine.Message, 0, len(messages))
	skippedToolCallIDs := make(map[string]struct{})
	for _, message := range messages {
		if strings.TrimSpace(message.Role) == "assistant" && len(message.ToolCalls) > 0 {
			nextToolCalls := make([]promptengine.ToolCallDescriptor, 0, len(message.ToolCalls))
			for _, toolCall := range message.ToolCalls {
				if isLegacyPlainWriteToolCall(toolCall) {
					skippedToolCallIDs[strings.TrimSpace(toolCall.ID)] = struct{}{}
					continue
				}
				nextToolCalls = append(nextToolCalls, toolCall)
			}
			if len(nextToolCalls) == 0 && strings.TrimSpace(message.Content) == "" && !hasReplayableReasoningPayload(message.ReasoningContent, message.ReasoningSignature, message.ReasoningSignatureSource) {
				continue
			}
			message.ToolCalls = nextToolCalls
			filtered = append(filtered, message)
			continue
		}
		if strings.TrimSpace(message.Role) == "tool" {
			if _, ok := skippedToolCallIDs[strings.TrimSpace(message.ToolCallID)]; ok {
				continue
			}
		}
		filtered = append(filtered, message)
	}
	return filtered
}

func filterInternalPromptContextReplay(messages []promptengine.Message) []promptengine.Message {
	if len(messages) == 0 {
		return nil
	}
	filtered := make([]promptengine.Message, 0, len(messages))
	for _, message := range messages {
		if isInternalPromptContextReplayMessage(message) {
			continue
		}
		filtered = append(filtered, message)
	}
	return filtered
}

func isInternalPromptContextReplayMessage(message promptengine.Message) bool {
	if strings.TrimSpace(message.Role) != "user" {
		return false
	}
	if strings.TrimSpace(message.Name) != "" || strings.TrimSpace(message.ToolCallID) != "" || len(message.ToolCalls) > 0 || len(message.ContentParts) > 0 {
		return false
	}
	if strings.TrimSpace(message.ReasoningContent) != "" || strings.TrimSpace(message.ReasoningSignature) != "" {
		return false
	}
	return isInternalPromptContextContent(message.Content)
}

func isInternalPromptContextContent(content string) bool {
	trimmed := strings.TrimSpace(content)
	switch {
	case trimmed == strings.TrimSpace(todoSectionReminderMessage):
		return true
	case strings.HasPrefix(trimmed, "<system_reminder>") &&
		strings.HasSuffix(trimmed, "</system_reminder>") &&
		strings.Contains(trimmed, "You recently successfully edited ") &&
		strings.Contains(trimmed, "latest source of truth is the most recent successful"):
		return true
	default:
		return false
	}
}

// toModelMessage 把 promptengine 的消息结构转换为 modeladapter 消息结构。
func toModelMessage(message promptengine.Message) modeladapter.Message {
	return modeladapter.Message{
		Role:                            message.Role,
		Content:                         message.Content,
		ContentParts:                    toModelContentParts(message.ContentParts),
		ReasoningContent:                message.ReasoningContent,
		ReasoningSignature:              message.ReasoningSignature,
		ReasoningSignatureSource:        message.ReasoningSignatureSource,
		OpenAIResponsesReasoningID:      message.OpenAIResponsesReasoningID,
		OpenAIResponsesReasoningStatus:  message.OpenAIResponsesReasoningStatus,
		OpenAIResponsesReasoningSummary: append(json.RawMessage(nil), message.OpenAIResponsesReasoningSummary...),
		ToolCalls:                       toModelToolCalls(message.ToolCalls),
		ToolCallID:                      message.ToolCallID,
		Name:                            message.Name,
	}
}

func toModelContentParts(items []promptengine.ContentPart) []modeladapter.ContentPart {
	if len(items) == 0 {
		return nil
	}
	output := make([]modeladapter.ContentPart, 0, len(items))
	for _, item := range items {
		part := modeladapter.ContentPart{
			Type: item.Type,
			Text: item.Text,
		}
		if item.Image != nil {
			part.Image = &modeladapter.ImageContent{
				MIMEType: item.Image.MIMEType,
				Path:     item.Image.Path,
				Data:     item.Image.Data,
			}
		}
		output = append(output, part)
	}
	return output
}

func toPromptContentParts(items []modeladapter.ContentPart) []promptengine.ContentPart {
	if len(items) == 0 {
		return nil
	}
	output := make([]promptengine.ContentPart, 0, len(items))
	for _, item := range items {
		part := promptengine.ContentPart{
			Type: item.Type,
			Text: item.Text,
		}
		if item.Image != nil {
			part.Image = &promptengine.ImageContent{
				MIMEType: item.Image.MIMEType,
				Path:     item.Image.Path,
				Data:     item.Image.Data,
			}
		}
		output = append(output, part)
	}
	return output
}

// toModelToolCalls 把 promptengine 的 tool call 描述转换为 modeladapter 版本。
func toModelToolCalls(items []promptengine.ToolCallDescriptor) []modeladapter.ToolCallDescriptor {
	output := make([]modeladapter.ToolCallDescriptor, 0, len(items))
	for _, item := range items {
		output = append(output, modeladapter.ToolCallDescriptor{
			ID:                    item.ID,
			Index:                 item.Index,
			Type:                  item.Type,
			OpenAIResponsesID:     item.OpenAIResponsesID,
			OpenAIResponsesCallID: item.OpenAIResponsesCallID,
			OpenAIResponsesStatus: item.OpenAIResponsesStatus,
			Function: modeladapter.ToolCallFunctionShape{
				Name:      item.Function.Name,
				Arguments: item.Function.Arguments,
			},
		})
	}
	return output
}

// toPromptToolCalls 把 modeladapter 的 tool call 描述转换回 promptengine 版本。
func toPromptToolCalls(items []modeladapter.ToolCallDescriptor) []promptengine.ToolCallDescriptor {
	output := make([]promptengine.ToolCallDescriptor, 0, len(items))
	for _, item := range items {
		output = append(output, promptengine.ToolCallDescriptor{
			ID:                    item.ID,
			Index:                 item.Index,
			Type:                  item.Type,
			OpenAIResponsesID:     item.OpenAIResponsesID,
			OpenAIResponsesCallID: item.OpenAIResponsesCallID,
			OpenAIResponsesStatus: item.OpenAIResponsesStatus,
			Function: promptengine.ToolCallFunctionShape{
				Name:      item.Function.Name,
				Arguments: item.Function.Arguments,
			},
		})
	}
	return output
}
