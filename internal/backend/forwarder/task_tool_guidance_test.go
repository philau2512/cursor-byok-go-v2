package forwarder

import (
	"encoding/json"
	"strings"
	"testing"

	promptassets "cursor/prompt"
)

// Task là kênh duy nhất model chọn subagent. Capture sống so với Trae cho thấy Trae đặt
// luật "when NOT to use" ngay trong description của tool search (1.724 chars, chỉ rõ tool
// nào thay thế), còn ta chỉ có một dòng phủ định chung -> model delegate quá dễ.
// Test này giữ các câu luật không bị mất khi ai đó re-import manifest từ client.

func TestTaskToolDescriptionCarriesAgentSelectionRules(t *testing.T) {
	catalog := subscriptionToolCatalog(promptassets.ModeAgent)
	definition, ok := catalog["Task"]
	if !ok {
		t.Fatal("Task missing from tools.json catalog")
	}
	description := definition.GetDescription()
	required := []string{
		"When NOT to use",
		"Read (or ReadLints) beats a worker",
		"Grep beats a worker",
		"One command answers it",
		"Choosing subagent_type",
		"explore: qualitative questions",
		"generalPurpose: multi-step research",
		"Done Criteria",
	}
	for _, needle := range required {
		if !strings.Contains(description, needle) {
			t.Fatalf("Task description lost the rule %q; description starts: %q", needle, firstChars(description, 120))
		}
	}
	if len(description) < 1500 {
		t.Fatalf("Task description shrank to %d chars, expected the full decision rules", len(description))
	}
}

func TestTaskToolDescriptionDoesNotAdvertiseUnbackedSubagentTypes(t *testing.T) {
	// subagentTypeProtoFromString nhận debug/bash/computer-use/cursor-guide, nhưng không có
	// consumer nào trong forwarder -> quảng bá chúng là hứa hẹn năng lực ta không có.
	catalog := subscriptionToolCatalog(promptassets.ModeAgent)
	description := catalog["Task"].GetDescription()
	for _, banned := range []string{"computer-use", "cursor-guide", "- debug:", "- bash:"} {
		if strings.Contains(description, banned) {
			t.Fatalf("Task description advertises unbacked subagent type %q", banned)
		}
	}
}

func TestTaskSubagentTypeParamDescribesBackedTypes(t *testing.T) {
	raw, err := promptassets.ReadTools(promptassets.ModeAgent)
	if err != nil {
		t.Fatalf("ReadTools: %v", err)
	}
	var items []struct {
		Function struct {
			Name       string `json:"name"`
			Parameters struct {
				Properties map[string]struct {
					Description string `json:"description"`
				} `json:"properties"`
			} `json:"parameters"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &items); err != nil {
		t.Fatalf("unmarshal tools: %v", err)
	}
	var paramDescription string
	for _, item := range items {
		if item.Function.Name != "Task" {
			continue
		}
		paramDescription = item.Function.Parameters.Properties["subagent_type"].Description
	}
	if paramDescription == "" {
		t.Fatal("Task.subagent_type has no description")
	}
	for _, needle := range []string{"explore", "shell", "browser-use", "leave unset for generalPurpose", "<subagents>"} {
		if !strings.Contains(paramDescription, needle) {
			t.Fatalf("subagent_type description missing %q: %q", needle, paramDescription)
		}
	}
}

func firstChars(value string, count int) string {
	if len(value) <= count {
		return value
	}
	return value[:count]
}
