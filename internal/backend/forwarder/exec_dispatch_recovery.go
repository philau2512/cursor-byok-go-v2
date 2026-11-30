package forwarder

import (
	"fmt"
	"log"
	"strings"
	"time"

	runtimecore "cursor/internal/backend/agent/core"
)

// execDispatchRecoveryTimeout là trần thời gian chờ một exec KHÔNG phải shell trả kết
// quả từ client. Shell đã có watchdog riêng (streamTimerShellDispatch/Foreground); các
// exec khác (Read/Grep/Glob/Ls/ReadLints/Write/Delete/...) trước đây KHÔNG có deadline,
// nên nếu client throw trước khi gửi result hoặc control message, pending exec treo ở
// TurnPhaseWaitingExternal vô hạn cho tới khi user cancel (đúng lớp bug AwaitShell).
const execDispatchRecoveryTimeout = 30 * time.Second

const execRecoveryReasonDispatchDeadline = "exec_dispatch_deadline_exceeded"

func isShellExecKind(kind string) bool {
	return strings.TrimSpace(kind) == "shell"
}

// isWatchdogEligibleExecKind giới hạn watchdog vào các exec nhanh, đơn-result,
// terminal-expected. Loại shell (đã có watchdog riêng) và task/mcp (có thể chạy rất
// lâu một cách hợp lệ) để tránh tổng hợp thất giả cho những exec còn đang tiến triển.
func isWatchdogEligibleExecKind(kind string) bool {
	switch strings.TrimSpace(kind) {
	case "read", "glob", "grep", "ls", "diagnostics":
		return true
	default:
		return false
	}
}

// scheduleExecDispatchRecovery đặt một deadline có chặn cho exec non-shell. Shell bỏ
// qua vì đã có đường recovery riêng.
func (service *Service) scheduleExecDispatchRecovery(requestID string, pending runtimecore.PendingExec) {
	if service == nil || strings.TrimSpace(requestID) == "" || strings.TrimSpace(pending.ExecID) == "" {
		return
	}
	if !isWatchdogEligibleExecKind(pending.ExecKind) {
		return
	}
	stream, ok := service.broker.Get(requestID)
	if !ok || stream == nil {
		return
	}
	service.scheduleStreamTimer(
		stream,
		providerTimerKey(streamTimerExecDispatch, pending.ExecID),
		execDispatchRecoveryTimeout,
		streamTimerExecDispatch,
		pending.ExecID,
		pending.MessageID,
		execRecoveryReasonDispatchDeadline,
	)
}

// recoverExecDispatchDeadline tổng hợp một terminal tool_result cho exec non-shell vẫn
// còn pending khi deadline tới, để lượt hội thoại hội tụ thay vì treo. Nếu exec đã được
// client trả lời (không còn trong PendingExecs) thì no-op.
func (service *Service) recoverExecDispatchDeadline(stream *ActiveStream, execID string, messageID uint32) error {
	if stream == nil || strings.TrimSpace(execID) == "" {
		return nil
	}
	current, status, found := snapshotPendingExecWithStatus(stream, execID)
	if !found || current.MessageID != messageID || isTerminalStreamStatus(status) || isShellExecKind(current.ExecKind) {
		return nil
	}
	markExecCompleted(stream, current)
	toolName := deriveToolNameFromPendingExec(current)
	payload := buildSyntheticExecDispatchPayload(toolName)
	log.Printf(
		"forwarder exec dispatch deadline request_id=%s tool_call_id=%s message_id=%d exec_id=%s exec_kind=%s timeout_ms=%d",
		strings.TrimSpace(stream.RequestID),
		strings.TrimSpace(current.ToolCallID),
		current.MessageID,
		strings.TrimSpace(current.ExecID),
		strings.TrimSpace(current.ExecKind),
		execDispatchRecoveryTimeout.Milliseconds(),
	)
	if err := service.appendToolResult(stream, current.ToolCallID, toolName, current.ArgsJSON, payload, current.ReasoningContent, nil); err != nil {
		return err
	}
	if _, err := service.appendConversationEntries(stream, stream.ConversationID, []HistoryEntry{
		newMetadataEntry(stream.TurnSeq, stream.RequestID, "exec_dispatch_stalled", map[string]any{
			"tool_call_id": current.ToolCallID,
			"message_id":   current.MessageID,
			"exec_id":      current.ExecID,
			"exec_kind":    current.ExecKind,
			"tool_name":    toolName,
			"reason":       execRecoveryReasonDispatchDeadline,
			"timeout_ms":   execDispatchRecoveryTimeout.Milliseconds(),
		}),
	}); err != nil {
		return err
	}
	if err := service.syncSummaryCarryForward(stream.ConversationID, stream.RequestID, current.ModelCallID); err != nil {
		return err
	}
	if err := service.publishToolCallCompleted(stream.RequestID, current.ToolCallID, current.ModelCallID, nil); err != nil {
		return err
	}
	if err := service.publishCheckpoint(stream.RequestID, stream.ConversationID); err != nil {
		return err
	}
	return service.reconcileStream(stream)
}

func buildSyntheticExecDispatchPayload(toolName string) string {
	name := strings.TrimSpace(toolName)
	if name == "" {
		name = "tool"
	}
	return fmt.Sprintf("<tool-incomplete>\n%s did not complete: the local Cursor client returned no result within %dms. The operation may not have run; retry it or check the client.\n</tool-incomplete>", name, execDispatchRecoveryTimeout.Milliseconds())
}
