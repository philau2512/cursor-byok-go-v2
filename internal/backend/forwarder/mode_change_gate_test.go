package forwarder

import (
	"encoding/json"
	"testing"

	"cursor/gen/agentv1"
)

// Capture sống cho thấy block "mode_change" bị persist MỖI turn với nội dung byte-identical,
// dù mode không đổi, và văn bản còn khẳng định "the active mode changed" sai sự thật.
// Nguyên nhân: run intent nào cũng HasExplicitMode vì client gửi mode kèm mọi message.

func modeChangePromptContextCount(t *testing.T, entries []HistoryEntry) int {
	t.Helper()
	count := 0
	for _, entry := range entries {
		if entry.Kind != "prompt_context" {
			continue
		}
		var payload promptContextEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatalf("decode prompt_context payload: %v", err)
		}
		if payload.Source == "mode_change" {
			count++
		}
	}
	return count
}

func recordedModeAliases(entries []HistoryEntry) []string {
	var aliases []string
	for _, entry := range entries {
		if entry.Kind != "metadata" {
			continue
		}
		var payload metadataPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			continue
		}
		if payload.Type != "mode" {
			continue
		}
		if alias, ok := payload.Value["mode"].(string); ok {
			aliases = append(aliases, alias)
		}
	}
	return aliases
}

func explicitModeIntent(mode agentv1.AgentMode) InboundIntent {
	return InboundIntent{
		RequestID:       "req-mode-gate",
		UserMessage:     &agentv1.UserMessage{MessageId: "msg-mode-gate", Text: "tiep tuc di"},
		HasExplicitMode: true,
		Mode:            mode,
	}
}

func TestModeChangePromptContextSuppressedWhenModeUnchanged(t *testing.T) {
	history, err := newModeMetadataEntry(1, "req-prev", agentv1.AgentMode_AGENT_MODE_AGENT, false, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := buildRunEntries(explicitModeIntent(agentv1.AgentMode_AGENT_MODE_AGENT), agentv1.AgentMode_AGENT_MODE_AGENT, 2, []HistoryEntry{history})
	if err != nil {
		t.Fatal(err)
	}
	if got := modeChangePromptContextCount(t, entries); got != 0 {
		t.Fatalf("mode_change must not repeat when the mode did not change, got %d entries", got)
	}
	// metadata mode vẫn phải ghi đều mỗi turn: đó là nguồn cho modeChangedSince của turn sau.
	if got := recordedModeAliases(entries); len(got) != 1 || got[0] != "agent" {
		t.Fatalf("mode metadata must still be recorded every turn, got %v", got)
	}
}

func TestModeChangePromptContextEmittedOnRealSwitch(t *testing.T) {
	history, err := newModeMetadataEntry(1, "req-prev", agentv1.AgentMode_AGENT_MODE_AGENT, false, "")
	if err != nil {
		t.Fatal(err)
	}
	entries, err := buildRunEntries(explicitModeIntent(agentv1.AgentMode_AGENT_MODE_PLAN), agentv1.AgentMode_AGENT_MODE_PLAN, 2, []HistoryEntry{history})
	if err != nil {
		t.Fatal(err)
	}
	if got := modeChangePromptContextCount(t, entries); got != 1 {
		t.Fatalf("agent -> plan must emit exactly one mode_change block, got %d", got)
	}
}

func TestModeChangePromptContextEmittedOnFirstTurn(t *testing.T) {
	entries, err := buildRunEntries(explicitModeIntent(agentv1.AgentMode_AGENT_MODE_AGENT), agentv1.AgentMode_AGENT_MODE_AGENT, 1, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := modeChangePromptContextCount(t, entries); got != 1 {
		t.Fatalf("first turn has no recorded mode and must inform the model, got %d", got)
	}
}

func TestLastRecordedModeAliasUsesLatestModeEntry(t *testing.T) {
	agent, err := newModeMetadataEntry(1, "req-1", agentv1.AgentMode_AGENT_MODE_AGENT, true, "")
	if err != nil {
		t.Fatal(err)
	}
	plan, err := newModeMetadataEntry(2, "req-2", agentv1.AgentMode_AGENT_MODE_PLAN, true, "")
	if err != nil {
		t.Fatal(err)
	}
	noise := newMetadataEntry(3, "req-3", "run_request", map[string]any{"model": "gemini"})
	if got := lastRecordedModeAlias([]HistoryEntry{agent, noise, plan}); got != "plan" {
		t.Fatalf("expected the newest mode alias, got %q", got)
	}
	if got := lastRecordedModeAlias([]HistoryEntry{noise}); got != "" {
		t.Fatalf("metadata khác loại không được tính là mode, got %q", got)
	}
	if !modeChangedSince([]HistoryEntry{noise}, agentv1.AgentMode_AGENT_MODE_PLAN) {
		t.Fatal("chưa từng ghi mode -> phải coi là đã đổi")
	}
	if modeChangedSince([]HistoryEntry{plan}, agentv1.AgentMode_AGENT_MODE_PLAN) {
		t.Fatal("mode trùng lần ghi gần nhất -> không đổi")
	}
}
