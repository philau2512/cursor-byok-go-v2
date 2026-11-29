package forwarder

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"cursor/gen/agentv1"
)

// Subagent chạy context cô lập và lạnh: khai báo tool không thừa hưởng cache từ conversation
// cha, nên phát nguyên catalog agent (23 tool, ~35KB) cho một worker chỉ đi tìm code là lãng phí
// thật. Trước đây mọi loại worker đều nhận catalog agent vì isToolAllowedInMode bỏ qua
// modes/subagent.json và dùng thẳng agentModeToolNames.

func catalogNamesFor(t *testing.T, subagentTypeName string) ([]string, int) {
	t.Helper()
	raw, names, err := NewToolCatalog().Load(agentv1.AgentMode_AGENT_MODE_AGENT, subagentTypeName)
	if err != nil {
		t.Fatalf("Load(%q): %v", subagentTypeName, err)
	}
	total := 0
	for _, item := range raw {
		total += len(item)
	}
	sorted := append([]string(nil), names...)
	slices.Sort(sorted)
	return sorted, total
}

func TestExploreSubagentCatalogIsScopedToSearchTools(t *testing.T) {
	names, bytes := catalogNamesFor(t, "explore")
	want := []string{"Glob", "Grep", "Read", "ReadLints", "SearchMemory"}
	if !slices.Equal(names, want) {
		t.Fatalf("explore catalog = %v, want exactly %v", names, want)
	}
	agentNames, agentBytes := catalogNamesFor(t, "")
	if bytes >= agentBytes/2 {
		t.Fatalf("explore catalog should be far smaller than the agent catalog: %d vs %d", bytes, agentBytes)
	}
	if len(agentNames) < 20 {
		t.Fatalf("agent catalog unexpectedly small: %v", agentNames)
	}
}

func TestShellSubagentCatalogIsScopedToCommandTools(t *testing.T) {
	names, _ := catalogNamesFor(t, "shell")
	for _, required := range []string{"Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell", "Read", "Grep", "Glob"} {
		if !slices.Contains(names, required) {
			t.Fatalf("shell catalog missing %q: %v", required, names)
		}
	}
	for _, forbidden := range []string{"Write", "PatchEdit", "Delete", "Task", "CreatePlan", "GenerateImage"} {
		if slices.Contains(names, forbidden) {
			t.Fatalf("shell catalog must not expose edit/nesting tool %q: %v", forbidden, names)
		}
	}
}

func TestGeneralPurposeAndCustomSubagentsKeepAgentCatalog(t *testing.T) {
	// Baseline là child KHÔNG có scope: agent set trừ AskQuestion (hành vi cũ, phải giữ nguyên).
	// Không so với Load(AGENT, "") vì đó là path conversation cha, vẫn còn AskQuestion.
	baseline, baselineBytes := catalogNamesFor(t, "generalPurpose")
	if slices.Contains(baseline, "AskQuestion") {
		t.Fatalf("AskQuestion must stay disallowed for every child conversation: %v", baseline)
	}
	for _, required := range []string{"Write", "PatchEdit", "Task", "Shell", "CreatePlan", "CallMcpTool"} {
		if !slices.Contains(baseline, required) {
			t.Fatalf("unscoped worker must keep full agent capability %q: %v", required, baseline)
		}
	}
	for _, typeName := range []string{"advisor", "code-reviewer", "browser-use", "debug", "EXPLORER-general"} {
		names, size := catalogNamesFor(t, typeName)
		if !slices.Equal(names, baseline) {
			t.Fatalf("%q catalog differs from the unscoped child baseline: got %v want %v", typeName, names, baseline)
		}
		if size != baselineBytes {
			t.Fatalf("%q catalog bytes changed: %d vs %d", typeName, size, baselineBytes)
		}
	}
}

func TestSubagentToolNamesForTypeNormalizesAliases(t *testing.T) {
	for _, alias := range []string{"explore", "Explore", " explorer ", "EXPLORER", "explorer"} {
		if subagentToolNamesForType(alias) == nil {
			t.Fatalf("alias %q must resolve to the explore scope", alias)
		}
	}
	for _, unset := range []string{"", "   ", "generalPurpose", "advisor", "code-reviewer"} {
		if got := subagentToolNamesForType(unset); got != nil {
			t.Fatalf("%q must have no scope (fallback to agent set), got %v", unset, got)
		}
	}
}

func TestExploreWorkerDispatchRejectsWriteAndNestedTask(t *testing.T) {
	// Cùng predicate mà service.go dùng để chặn thực thi: catalog và dispatch phải khớp nhau.
	for _, forbidden := range []string{"Write", "PatchEdit", "Delete", "Task", "Shell", "CreatePlan", "CallMcpTool", "AskQuestion"} {
		if isToolAllowedInMode(agentv1.AgentMode_AGENT_MODE_AGENT, "explore", forbidden) {
			t.Fatalf("explore worker must not be allowed to dispatch %q", forbidden)
		}
	}
	for _, allowed := range []string{"Glob", "Grep", "Read", "ReadLints", "SearchMemory"} {
		if !isToolAllowedInMode(agentv1.AgentMode_AGENT_MODE_AGENT, "explore", allowed) {
			t.Fatalf("explore worker must keep %q", allowed)
		}
	}
}

// TestScopedSubagentToolNamesExistInAgentManifest bắt lớp lỗi drift mà "Ls" vừa lộ ra:
// tên có trong code gate nhưng vắng trong prompt/modes/agent.json thì Load âm thầm trả về
// ít tool hơn dự kiến, và catalog bị thu gọn mà không ai biết.
func TestScopedSubagentToolNamesExistInAgentManifest(t *testing.T) {
	agentNames, _ := catalogNamesFor(t, "")
	for typeName, scoped := range subagentToolNamesByType {
		for name := range scoped {
			if !slices.Contains(agentNames, name) {
				t.Fatalf("scope %q references tool %q that the agent manifest never exposes (manifest=%v)", typeName, name, agentNames)
			}
		}
	}
}

func TestExploreCatalogItemsAreValidToolDeclarations(t *testing.T) {
	raw, names, err := NewToolCatalog().Load(agentv1.AgentMode_AGENT_MODE_AGENT, "explore")
	if err != nil {
		t.Fatal(err)
	}
	if len(raw) != len(names) {
		t.Fatalf("raw items %d != names %d", len(raw), len(names))
	}
	for i, item := range raw {
		name, err := extractToolName(item)
		if err != nil {
			t.Fatalf("item %d: %v", i, err)
		}
		if name != names[i] {
			t.Fatalf("item %d name mismatch: %q vs %q", i, name, names[i])
		}
		var wrapper struct {
			Function struct {
				Name        string          `json:"name"`
				Description string          `json:"description"`
				Parameters  json.RawMessage `json:"parameters"`
			} `json:"function"`
		}
		if err := json.Unmarshal(item, &wrapper); err != nil {
			t.Fatalf("item %d decode: %v", i, err)
		}
		if strings.TrimSpace(wrapper.Function.Description) == "" || len(wrapper.Function.Parameters) == 0 {
			t.Fatalf("explore tool %q has empty description or parameters", name)
		}
	}
}
