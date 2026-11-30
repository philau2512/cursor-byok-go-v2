package config

import (
	"strings"
	"testing"
)

func testModelAdapter(displayName string, sortValue int) ModelAdapterConfig {
	return ModelAdapterConfig{
		Sort:            sortValue,
		DisplayName:     displayName,
		Type:            "openai",
		BaseURL:         "https://api.example.com/v1",
		APIKey:          "test-key",
		TooltipData:     displayName,
		ModelID:         displayName,
		ReasoningEffort: "medium",
		OpenAIEndpoint:  "/v1/responses",
	}
}

func TestNormalizeModelAdapterConfigsPreservesLegacyArrayOrder(t *testing.T) {
	adapters, err := NormalizeModelAdapterConfigs([]ModelAdapterConfig{
		testModelAdapter("first", 0),
		testModelAdapter("second", 0),
		testModelAdapter("third", 0),
	})
	if err != nil {
		t.Fatalf("NormalizeModelAdapterConfigs returned error: %v", err)
	}

	for index, expectedName := range []string{"first", "second", "third"} {
		if adapters[index].DisplayName != expectedName {
			t.Fatalf("adapter %d = %q, want %q", index, adapters[index].DisplayName, expectedName)
		}
		if adapters[index].Sort != index+1 {
			t.Fatalf("adapter %d sort = %d, want %d", index, adapters[index].Sort, index+1)
		}
	}
}

func TestNormalizeModelAdapterConfigsUsesStableExplicitSort(t *testing.T) {
	adapters, err := NormalizeModelAdapterConfigs([]ModelAdapterConfig{
		testModelAdapter("legacy", 0),
		testModelAdapter("third", 30),
		testModelAdapter("first", 10),
		testModelAdapter("second-a", 20),
		testModelAdapter("second-b", 20),
	})
	if err != nil {
		t.Fatalf("NormalizeModelAdapterConfigs returned error: %v", err)
	}

	expectedNames := []string{"first", "second-a", "second-b", "third", "legacy"}
	for index, expectedName := range expectedNames {
		if adapters[index].DisplayName != expectedName {
			t.Fatalf("adapter %d = %q, want %q", index, adapters[index].DisplayName, expectedName)
		}
		if adapters[index].Sort != index+1 {
			t.Fatalf("adapter %d sort = %d, want %d", index, adapters[index].Sort, index+1)
		}
	}
}

func TestNormalizeModelAdapterConfigsAllowsBlankReasoningEffort(t *testing.T) {
	adapter := testModelAdapter("non-reasoning-model", 1)
	adapter.ReasoningEffort = ""

	adapters, err := NormalizeModelAdapterConfigs([]ModelAdapterConfig{adapter})
	if err != nil {
		t.Fatalf("NormalizeModelAdapterConfigs returned error: %v", err)
	}
	if got := adapters[0].ReasoningEffort; got != "" {
		t.Fatalf("ReasoningEffort = %q, want blank", got)
	}
}

func TestNormalizeModelAdapterConfigsRejectsUnknownReasoningEffort(t *testing.T) {
	adapter := testModelAdapter("invalid-reasoning-effort", 1)
	adapter.ReasoningEffort = "unsupported"

	if _, err := NormalizeModelAdapterConfigs([]ModelAdapterConfig{adapter}); err == nil {
		t.Fatal("NormalizeModelAdapterConfigs should reject an unknown reasoning effort")
	}
}

func TestNormalizeConfigKeepsCommitMessageModelFields(t *testing.T) {
	input := DefaultConfig()
	input.CommitMessageModel = "  gemini-flash  "
	input.LastExplorerModelHash = " hash-123 "

	normalized, err := NormalizeConfig(input)
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if normalized.CommitMessageModel != "gemini-flash" {
		t.Fatalf("CommitMessageModel = %q, want trimmed value", normalized.CommitMessageModel)
	}
	if normalized.LastExplorerModelHash != "hash-123" {
		t.Fatalf("LastExplorerModelHash = %q, want trimmed value", normalized.LastExplorerModelHash)
	}

	blank, err := NormalizeConfig(DefaultConfig())
	if err != nil {
		t.Fatalf("NormalizeConfig default: %v", err)
	}
	if !strings.EqualFold(blank.CommitMessageModel, "") || !strings.EqualFold(blank.LastExplorerModelHash, "") {
		t.Fatal("new fields must default to empty")
	}
}

// TestNormalizeConfigResponseLanguage chốt chuẩn hoá ngôn ngữ khoá cứng: các bí danh quy về
// nhãn chuẩn, rỗng/"auto" về "" (mirror), giá trị lạ giữ nguyên để thêm ngôn ngữ không sửa code.
func TestNormalizeConfigResponseLanguage(t *testing.T) {
	cases := []struct{ in, want string }{
		{"", ""},
		{"auto", ""},
		{"  AUTO  ", ""},
		{"vi", "Vietnamese"},
		{"Vietnamese", "Vietnamese"},
		{"tiếng việt", "Vietnamese"},
		{"EN", "English"},
		{" english ", "English"},
		{"Français", "Français"}, // giá trị lạ giữ nguyên
	}
	for _, c := range cases {
		input := DefaultConfig()
		input.ResponseLanguage = c.in
		normalized, err := NormalizeConfig(input)
		if err != nil {
			t.Fatalf("NormalizeConfig(%q): %v", c.in, err)
		}
		if normalized.ResponseLanguage != c.want {
			t.Fatalf("normalizeResponseLanguage(%q) = %q, want %q", c.in, normalized.ResponseLanguage, c.want)
		}
	}
}

// TestNormalizeConfigPreservesAutoStart bảo đảm ý-định autostart được giữ nguyên qua normalize
// (SaveUserConfig dựa vào nó để quyết định ghi/xoá registry).
func TestNormalizeConfigPreservesAutoStart(t *testing.T) {
	on := DefaultConfig()
	on.AutoStart = true
	normalized, err := NormalizeConfig(on)
	if err != nil {
		t.Fatal(err)
	}
	if !normalized.AutoStart {
		t.Fatal("AutoStart=true must survive normalize")
	}
	off, err := NormalizeConfig(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if off.AutoStart {
		t.Fatal("AutoStart must default to false")
	}
}

func TestNormalizeConfigMemoryDefaults(t *testing.T) {
	disabled := false
	input := DefaultConfig()
	input.MemoryEnabled = &disabled
	input.MemoryAutoCapture = nil
	input.MemoryOverviewMaxBytes = 100
	normalized, err := NormalizeConfig(input)
	if err != nil {
		t.Fatalf("NormalizeConfig: %v", err)
	}
	if normalized.MemoryEnabled == nil || *normalized.MemoryEnabled {
		t.Fatal("explicit false must survive normalize")
	}
	if normalized.MemoryAutoCapture != nil {
		t.Fatal("nil flag must stay nil (default-true semantics)")
	}
	if normalized.MemoryOverviewMaxBytes != 512 {
		t.Fatalf("low value must clamp to 512, got %d", normalized.MemoryOverviewMaxBytes)
	}

	high := DefaultConfig()
	high.MemoryOverviewMaxBytes = 999999
	highNormalized, err := NormalizeConfig(high)
	if err != nil {
		t.Fatal(err)
	}
	if highNormalized.MemoryOverviewMaxBytes != 16384 {
		t.Fatalf("high value must clamp to 16384, got %d", highNormalized.MemoryOverviewMaxBytes)
	}

	blank, err := NormalizeConfig(DefaultConfig())
	if err != nil {
		t.Fatal(err)
	}
	if blank.MemoryOverviewMaxBytes != 4096 {
		t.Fatalf("unset must default to 4096, got %d", blank.MemoryOverviewMaxBytes)
	}
}
