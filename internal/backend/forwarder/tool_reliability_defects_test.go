package forwarder

import (
	"crypto/sha256"
	"errors"
	"strings"
	"testing"
	"time"

	modeladapter "cursor/internal/backend/agent/model"
	runtimecore "cursor/internal/backend/agent/core"
)

// #4: mất blob ảnh chỉ được làm HƯ một message (placeholder chữ), không được trả error
// làm fail cả Compile -> mọi lượt sau của hội thoại chết vĩnh viễn.
type failingReadImageBlobStore struct{}

func (failingReadImageBlobStore) Get(id []byte) ([]byte, error) {
	return nil, errors.New("blob missing")
}

func TestProviderReadImageDegradesWhenBlobMissing(t *testing.T) {
	blobID := sha256.Sum256([]byte("never-stored"))
	conversation := readImageConversation(t, blobID[:], 123)
	messages := []modeladapter.Message{{Role: "tool", ToolCallID: "call-1", Name: "Read", Content: "read binary bytes"}}

	got, err := enrichProviderReadImages(messages, conversation, failingReadImageBlobStore{})
	if err != nil {
		t.Fatalf("missing blob must degrade per-entry, not fail the whole compile: %v", err)
	}
	if len(got) != 1 {
		t.Fatalf("message count = %d, want 1", len(got))
	}
	if !strings.Contains(got[0].Content, "unavailable") {
		t.Fatalf("degraded message should carry an 'unavailable' placeholder, got %q", got[0].Content)
	}
	if len(got[0].ContentParts) != 0 {
		t.Fatalf("degraded message should drop image parts, got %#v", got[0].ContentParts)
	}
}

// #8: watchdog dispatch phải tổng hợp terminal tool_result cho exec non-shell còn treo,
// để lượt hội thoại hội tụ thay vì kẹt ở TurnPhaseWaitingExternal.
func TestExecDispatchDeadlineSynthesizesTerminalResult(t *testing.T) {
	service, stream, _ := testShellRecoveryFixture(t, "opened")
	pending := initializePendingExecForTracking(runtimecore.PendingExec{
		MessageID:   201,
		ExecID:      "exec-read-201",
		ExecKind:    "read",
		ToolCallID:  "tool-read-201",
		ModelCallID: "model-201",
		ArgsJSON:    []byte(`{"path":"a.go"}`),
		OpenedAt:    time.Now().UTC(),
		StreamState: "opened",
	})
	stream.mu.Lock()
	stream.PendingExecs = map[string]runtimecore.PendingExec{pending.ExecID: pending}
	stream.mu.Unlock()

	if err := service.recoverExecDispatchDeadline(stream, pending.ExecID, pending.MessageID); err != nil {
		t.Fatalf("recoverExecDispatchDeadline error = %v", err)
	}
	if _, found := snapshotPendingExec(stream, pending.ExecID); found {
		t.Fatal("watchdog left the exec pending; it must converge the turn")
	}
	if !shellHistoryContains(stream, "did not complete") {
		t.Fatal("synthetic terminal tool_result was not persisted")
	}
}

// #8: khi exec đã được client trả lời (không còn pending), watchdog phải no-op, không
// tổng hợp kết quả trùng.
func TestExecDispatchDeadlineNoOpWhenAlreadyResolved(t *testing.T) {
	service, stream, _ := testShellRecoveryFixture(t, "opened")

	if err := service.recoverExecDispatchDeadline(stream, "exec-already-gone", 999); err != nil {
		t.Fatalf("recoverExecDispatchDeadline on resolved exec error = %v", err)
	}
	if shellHistoryContains(stream, "did not complete") {
		t.Fatal("watchdog synthesized a result for an exec that was never pending")
	}
}

// #8: phạm vi watchdog chỉ gồm các exec nhanh, terminal-expected; shell/task/mcp loại.
func TestExecDispatchWatchdogEligibility(t *testing.T) {
	for _, kind := range []string{"read", "glob", "grep", "ls", "diagnostics"} {
		if !isWatchdogEligibleExecKind(kind) {
			t.Errorf("kind %q should be watchdog-eligible", kind)
		}
	}
	for _, kind := range []string{"shell", "task", "mcp", "list_mcp_resources", "read_mcp_resource", ""} {
		if isWatchdogEligibleExecKind(kind) {
			t.Errorf("kind %q must NOT be watchdog-eligible", kind)
		}
	}
}
