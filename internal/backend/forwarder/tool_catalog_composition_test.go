package forwarder

import (
	"encoding/json"
	"slices"
	"strings"
	"testing"

	"cursor/gen/agentv1"
	promptassets "cursor/prompt"
)

// Danh sách vàng dưới đây là ảnh chụp catalog THỰC TẾ gửi cho provider TRƯỚC khi gộp
// modes/*.json sang extends/exclude. Refactor nào cũng phải giữ nguyên từng tên và thứ tự.
// Nguồn chụp: Load(mode, "") và Load(AGENT, <subagent type>) trên code hiện hành.

var goldenAgentCatalog = []string{
	"AskQuestion", "CallMcpTool", "Delete", "FetchMcpResource", "Glob", "Grep", "Read", "ReadLints",
	"Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell", "PatchEdit", "SwitchMode",
	"Task", "TodoWrite", "WebFetch", "WebSearch", "CreatePlan", "Write", "GenerateImage",
	"SaveMemory", "SearchMemory",
}

var goldenAskCatalog = []string{
	"AskQuestion", "CallMcpTool", "Delete", "FetchMcpResource", "Glob", "Grep", "Read", "ReadLints",
	"Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell", "PatchEdit", "Task",
	"TodoWrite", "WebFetch", "WebSearch", "Write", "SaveMemory", "SearchMemory",
}

var goldenPlanCatalog = []string{
	"AskQuestion", "CallMcpTool", "Delete", "FetchMcpResource", "Glob", "Grep", "Read", "ReadLints",
	"Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell", "PatchEdit", "Task",
	"TodoWrite", "WebFetch", "WebSearch", "CreatePlan", "Write", "SaveMemory", "SearchMemory",
}

var goldenMultitaskCatalog = []string{
	"AskQuestion", "CallMcpTool", "Delete", "FetchMcpResource", "Glob", "Grep", "Read", "ReadLints",
	"Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell", "PatchEdit", "SwitchMode",
	"Task", "TodoWrite", "WebFetch", "WebSearch", "Write", "GenerateImage", "SaveMemory", "SearchMemory",
}

func TestModeCatalogCompositionIsUnchangedByManifestInheritance(t *testing.T) {
	cases := []struct {
		mode     agentv1.AgentMode
		typeName string
		want     []string
	}{
		{agentv1.AgentMode_AGENT_MODE_AGENT, "", goldenAgentCatalog},
		{agentv1.AgentMode_AGENT_MODE_ASK, "", goldenAskCatalog},
		{agentv1.AgentMode_AGENT_MODE_DEBUG, "", goldenAskCatalog}, // debug dùng chung tập với ask
		{agentv1.AgentMode_AGENT_MODE_PLAN, "", goldenPlanCatalog},
		{agentv1.AgentMode_AGENT_MODE_MULTITASK, "", goldenMultitaskCatalog},
		{agentv1.AgentMode_AGENT_MODE_AGENT, "generalPurpose", withoutName(goldenAgentCatalog, "AskQuestion")},
		{agentv1.AgentMode_AGENT_MODE_AGENT, "explore", []string{"Glob", "Grep", "Read", "ReadLints", "SearchMemory"}},
		// Thứ tự là thứ tự của manifest agent, không phải thứ tự trong map scope.
		{agentv1.AgentMode_AGENT_MODE_AGENT, "shell", []string{"Glob", "Grep", "Read", "ReadLints", "Shell", "AwaitShell", "WriteShellStdin", "ForceBackgroundShell"}},
	}
	for _, testCase := range cases {
		_, names, err := NewToolCatalog().Load(testCase.mode, testCase.typeName)
		if err != nil {
			t.Fatalf("Load(%s, %q): %v", testCase.mode, testCase.typeName, err)
		}
		if !slices.Equal(names, testCase.want) {
			t.Fatalf("catalog drift cho %s/%q:\n got %v\nwant %v", testCase.mode, testCase.typeName, names, testCase.want)
		}
	}
}

func withoutName(names []string, drop string) []string {
	out := make([]string, 0, len(names))
	for _, name := range names {
		if name != drop {
			out = append(out, name)
		}
	}
	return out
}

// TestModeManifestIsSubsetOfModeGate khoá chặt lớp lỗi AUD-03/AUD-05: manifest quảng bá tool
// mà gate backend từ chối thì tool đó biến mất thầm lặng ở mọi request của mode; gate nhận
// tool mà manifest không cấp thì model không bao giờ gọi được. Cả hai chiều phải bằng 0.
func TestModeManifestIsSubsetOfModeGate(t *testing.T) {
	cases := []struct {
		mode         agentv1.AgentMode
		manifestMode promptassets.Mode
		gate         map[string]struct{}
	}{
		{agentv1.AgentMode_AGENT_MODE_AGENT, promptassets.ModeAgent, agentModeToolNames},
		{agentv1.AgentMode_AGENT_MODE_ASK, promptassets.ModeAsk, askModeToolNames},
		{agentv1.AgentMode_AGENT_MODE_DEBUG, promptassets.ModeDebug, debugModeToolNames},
		{agentv1.AgentMode_AGENT_MODE_MULTITASK, promptassets.ModeMultitask, multitaskModeToolNames},
		{agentv1.AgentMode_AGENT_MODE_PLAN, promptassets.ModePlan, planModeToolNames},
	}
	for _, testCase := range cases {
		raw, err := promptassets.ReadTools(testCase.manifestMode)
		if err != nil {
			t.Fatalf("ReadTools(%s): %v", testCase.manifestMode, err)
		}
		var items []json.RawMessage
		if err := json.Unmarshal(raw, &items); err != nil {
			t.Fatalf("decode %s: %v", testCase.manifestMode, err)
		}
		manifestNames := make([]string, 0, len(items))
		for _, item := range items {
			name, err := extractToolName(item)
			if err != nil {
				t.Fatal(err)
			}
			manifestNames = append(manifestNames, name)
		}
		var advertisedButBlocked, gatedButNotAdvertised []string
		for _, name := range manifestNames {
			if _, ok := testCase.gate[name]; !ok {
				advertisedButBlocked = append(advertisedButBlocked, name)
			}
		}
		for name := range testCase.gate {
			if !slices.Contains(manifestNames, name) {
				gatedButNotAdvertised = append(gatedButNotAdvertised, name)
			}
		}
		slices.Sort(advertisedButBlocked)
		slices.Sort(gatedButNotAdvertised)
		if len(advertisedButBlocked) > 0 {
			t.Errorf("%s: manifest quảng bá tool mà gate chặn (model không bao giờ thấy): %v", testCase.mode, advertisedButBlocked)
		}
		// gate rộng hơn manifest là hợp lệ có chủ đích: tool do client gửi tới (ToolCall_LsToolCall)
		// vẫn phải execute được dù ta không quảng bá. Danh sách này phải là tập đã biết.
		acceptedExtraGateNames := map[string]struct{}{"Ls": {}}
		for _, name := range gatedButNotAdvertised {
			if _, ok := acceptedExtraGateNames[name]; !ok {
				t.Errorf("%s: gate nhận tool mà manifest không cấp (tool chết): %s", testCase.mode, name)
			}
		}
	}
}

func TestManifestExtendsCycleIsRejected(t *testing.T) {
	// Kiểm qua behaviour thật: mọi mode mà normalizeMode nhận phải resolve được, không cycle.
	// Lưu ý: prompt/modes/compaction.json KHÔNG có Mode tương ứng trong normalizeMode ->
	// không ai đọc được nó (finding AUD-07), nên không nằm trong vòng lặp này.
	for _, mode := range []promptassets.Mode{
		promptassets.ModeAgent, promptassets.ModeAsk, promptassets.ModePlan,
		promptassets.ModeDebug, promptassets.ModeMultitask, promptassets.ModeSubagent,
	} {
		if _, err := promptassets.ReadTools(mode); err != nil {
			if strings.Contains(err.Error(), "extends cycle") {
				t.Fatalf("mode %s: %v", mode, err)
			}
			t.Fatalf("ReadTools(%s): %v", mode, err)
		}
	}
}
