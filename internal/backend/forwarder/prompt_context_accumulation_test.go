package forwarder

import (
	"encoding/json"
	"sort"
	"strings"
	"testing"

	agentv1 "cursor/gen/agentv1"
)

// accumulationCapM overrides trần số bản persist của một nguồn. Mặc định mọi nguồn là 1:
// text hằng số mà gate thì chỉ cần một bản, vì projector replay nó cho mọi turn sau.
//
// debug_mode_reminder = 2 không phải lỗ rò: turn đầu phát bản "initial" đầy đủ, từ turn sau
// phát bản gọn hơn (hasPreviousPromptContextSource đổi nội dung), hai hash khác nhau nên gate
// cho qua đúng một lần mỗi biến thể.
var accumulationCapM = map[string]int{
	promptContextSourceDebugModeReminder: 2,
}

func accumulationCap(source string) int {
	if cap, ok := accumulationCapM[source]; ok {
		return cap
	}
	return 1
}

// TestPromptContextSourcesDoNotAccumulateAcrossTurns là chốt chặn chung cho lớp lỗi "block
// hằng số nhân bản mỗi turn" trên TOÀN BỘ mode, thay vì từng nguồn một.
//
// Lý do lớp lỗi này tồn tại: compiler.DerivePromptContexts ép Persist=true cho mọi candidate
// (kể cả TailMessages), còn filterCurrentTurnPromptContexts chỉ chống lặp trong cùng turn
// (NextTurnSeq-1). Vì vậy mỗi turn lại nối thêm một bản y hệt và request thứ k mang k bản.
// Đo trước khi gate (8 turn): plan_turn_contract rác 4.830 token, debug_mode_reminder 3.766,
// subagent_contract 1.176, active_mode_contract tới 959, latest_user_intent 231.
func TestPromptContextSourcesDoNotAccumulateAcrossTurns(t *testing.T) {
	type scenario struct {
		name     string
		mode     agentv1.AgentMode
		subagent string
		userText string
		turns    int
	}
	scenarios := []scenario{
		{name: "agent", mode: agentv1.AgentMode_AGENT_MODE_AGENT, userText: "fix the bug please", turns: 8},
		{name: "plan", mode: agentv1.AgentMode_AGENT_MODE_PLAN, userText: "lap ke hoach refactor", turns: 8},
		{name: "ask", mode: agentv1.AgentMode_AGENT_MODE_ASK, userText: "giai thich code nay", turns: 8},
		{name: "debug", mode: agentv1.AgentMode_AGENT_MODE_DEBUG, userText: "tai sao no crash", turns: 8},
		{name: "review-intent", mode: agentv1.AgentMode_AGENT_MODE_AGENT, userText: "review cái file này giúp tôi", turns: 8},
		{name: "child-explore", mode: agentv1.AgentMode_AGENT_MODE_AGENT, subagent: "explore", userText: "tim cho toi noi dung ham Inject", turns: 8},
	}
	for _, sc := range scenarios {
		compiler := NewPromptCompiler(NewHistoryProjector(), NewToolCatalog(), NewReminderInjector(), nil)
		conversation := &ConversationFile{ConversationID: "accumulate-" + sc.name, NextTurnSeq: 2}
		if sc.subagent != "" {
			conversation.SubagentTypeName = sc.subagent
		}
		for turn := 0; turn < sc.turns; turn++ {
			derived, err := compiler.DerivePromptContexts(conversation, sc.mode, sc.userText)
			if err != nil {
				t.Fatalf("%s: %v", sc.name, err)
			}
			for _, context := range derived {
				persistPromptContextEntry(conversation, context)
			}
			conversation.NextTurnSeq++
		}
		counts := map[string]int{}
		tokens := map[string]int64{}
		for _, entry := range conversation.Entries {
			if entry.Kind != "prompt_context" {
				continue
			}
			var payload promptContextEntryPayload
			if err := json.Unmarshal(entry.Payload, &payload); err != nil {
				t.Fatalf("%s: %v", sc.name, err)
			}
			counts[payload.Source]++
			tokens[payload.Source] = estimateTextTokens(payload.Content)
		}
		sources := make([]string, 0, len(counts))
		for source := range counts {
			sources = append(sources, source)
		}
		sort.Strings(sources)
		for _, source := range sources {
			if counts[source] <= accumulationCap(source) {
				continue
			}
			waste := int64(counts[source]-1) * tokens[source]
			t.Errorf("scenario %s: nguồn %s persist %d lần qua %d turn (trần %d), rác %d token ở turn cuối. counts=%v",
				sc.name, source, counts[source], sc.turns, accumulationCap(source), waste, counts)
		}
		// Mọi mode phải neo được ít nhất một block policy, nếu không thì gate đang chặn luôn cả
		// lần phát đầu tiên và model mất sạch chỉ dẫn.
		if len(counts) == 0 {
			t.Fatalf("scenario %s: không nguồn prompt_context nào được persist", sc.name)
		}
	}
}

// TestSupersededModeContractIsReEmittedOnModeChange bảo vệ tính đúng của gate: chặn bản lặp
// nhưng KHÔNG được chặn lần đổi mode, vì bản cũ vẫn nằm lại trong history.
func TestSupersededModeContractIsReEmittedOnModeChange(t *testing.T) {
	injector := NewReminderInjector()
	compiler := NewPromptCompiler(NewHistoryProjector(), NewToolCatalog(), injector, nil)
	conversation := &ConversationFile{ConversationID: "conv-mode-contract-switch", NextTurnSeq: 2}

	agentDerived, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "lam viec A")
	if err != nil {
		t.Fatal(err)
	}
	first, ok := promptContextBySource(agentDerived, promptContextSourceActiveModeContract)
	if !ok {
		t.Fatal("expected first active_mode_contract")
	}
	persistPromptContextEntry(conversation, first)
	conversation.NextTurnSeq++

	// Cùng mode -> bản thứ hai phải bị chặn.
	if _, ok := promptContextBySource(mustDerive(t, compiler, conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "lam viec B"), promptContextSourceActiveModeContract); ok {
		t.Fatal("unchanged mode must not re-emit active_mode_contract")
	}
	conversation.NextTurnSeq++

	// Đổi mode -> nội dung đổi -> phải phát lại, kèm note để bản sau thắng bản trước.
	planDerived := mustDerive(t, compiler, conversation, agentv1.AgentMode_AGENT_MODE_PLAN, "lap ke hoach")
	second, ok := promptContextBySource(planDerived, promptContextSourceActiveModeContract)
	if !ok {
		t.Fatalf("mode switch must re-emit active_mode_contract, sources=%v", derivedSourceNames(planDerived))
	}
	if second.ContentHash == first.ContentHash {
		t.Fatal("plan-mode contract must differ from agent-mode contract")
	}
	if !strings.Contains(second.Message.Content, promptContextSupersedesNote) {
		t.Fatalf("re-emitted contract must declare it wins over the earlier copy:\n%s", second.Message.Content)
	}
	for _, stale := range []string{"For the turn that contains this reminder", "The turn that contains this reminder"} {
		if strings.Contains(second.Message.Content, stale) {
			t.Fatalf("wording %q is wrong once the block lives in history permanently", stale)
		}
	}
}

func mustDerive(t *testing.T, compiler *DefaultPromptCompiler, conversation *ConversationFile, mode agentv1.AgentMode, userText string) []PromptContextMessage {
	t.Helper()
	derived, err := compiler.DerivePromptContexts(conversation, mode, userText)
	if err != nil {
		t.Fatal(err)
	}
	for _, context := range derived {
		persistPromptContextEntry(conversation, context)
	}
	return derived
}

func derivedSourceNames(contexts []PromptContextMessage) []string {
	names := make([]string, 0, len(contexts))
	for _, context := range contexts {
		names = append(names, context.Source)
	}
	return names
}

// cursorCommandsFixture dựng UserMessage mang một slash command với thân dài như thực tế.
// Block <cursor_commands> đo trong history thật (~12 KB) chính là nguyên văn file lệnh.
func cursorCommandsFixture(name, body string) *agentv1.UserMessage {
	return &agentv1.UserMessage{
		Text: "chạy lệnh " + name,
		SelectedContext: &agentv1.SelectedContext{
			CursorCommands: []*agentv1.SelectedCursorCommand{{Name: name, Content: body}},
		},
	}
}

func cursorCommandsBlocks(entries []HistoryEntry) []string {
	blocks := make([]string, 0, len(entries))
	for _, entry := range entries {
		if strings.TrimSpace(entry.Kind) != "prompt_context" {
			continue
		}
		var payload promptContextEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.Source) != promptContextSourceSelectedCursorCommands {
			continue
		}
		blocks = append(blocks, payload.Content)
	}
	return blocks
}

// TestCursorCommandsEntryPersistsOncePerContentChange chặn đúng class lỗi mà gate ở reminders.go
// đã phủ nhưng producer này đi đường vòng: Cursor gửi lại lệnh đã chọn ở mọi turn của run, nên
// buildRunEntries ghi vô điều kiện thì session d521db7b mang 12 block giống hệt nhau (~36.000 token).
func TestCursorCommandsEntryPersistsOncePerContentChange(t *testing.T) {
	body := strings.Repeat("## Buoc — kiem tra tung ham va giu nguyen hanh vi. ", 180)
	message := cursorCommandsFixture("debug", body)

	var history []HistoryEntry
	for turn := int64(1); turn <= 12; turn++ {
		pending := []HistoryEntry{{
			TurnSeq: turn,
			Role:    "user",
			Kind:    "user_message",
			Payload: []byte(`{"text":"chạy lệnh debug"}`),
		}}
		pending = appendCursorCommandsEntry(history, pending, message, turn, "req")
		history = append(history, pending...)
	}

	blocks := cursorCommandsBlocks(history)
	if len(blocks) != 1 {
		t.Fatalf("12 turn cùng một lệnh phải cho đúng 1 block, nhận %d", len(blocks))
	}
	// Nội dung không được rút gọn: BuildUserMessageReplayMessage cố ý không render cursor_commands,
	// nên block persist này là bản duy nhất model nhìn thấy.
	// So ban da trim vi buildSelectedCursorCommandsPromptSection Goi TrimSpace tren than lenh.
	if !strings.Contains(blocks[0], strings.TrimSpace(body)) {
		t.Fatal("block bị mất thân lệnh — model sẽ không còn thấy chỉ dẫn của command")
	}
	if !strings.Contains(blocks[0], `<cursor_command name="debug">`) {
		t.Fatalf("block thiếu tên lệnh: %.120s", blocks[0])
	}
}

// TestCursorCommandsEntryReEmitsWhenBodyChanges chứng minh gate khoá theo hash nội dung, không
// phải theo tên lệnh: cùng tên mà thân khác (người dùng sửa file lệnh giữa chừng) phải lên model.
func TestCursorCommandsEntryReEmitsWhenBodyChanges(t *testing.T) {
	var history []HistoryEntry
	turns := []struct {
		turn int64
		body string
	}{
		{1, "than cu: bi step one"},
		{2, "than cu: bi step one"},
		{3, "than moi: them buoc kiem tra regression"},
		{4, "than moi: them buoc kiem tra regression"},
	}
	for _, item := range turns {
		pending := []HistoryEntry{{TurnSeq: item.turn, Role: "user", Kind: "user_message", Payload: []byte(`{}`)}}
		pending = appendCursorCommandsEntry(history, pending, cursorCommandsFixture("refactor", item.body), item.turn, "req")
		history = append(history, pending...)
	}
	if blocks := cursorCommandsBlocks(history); len(blocks) != 2 {
		t.Fatalf("2 nội dung khác nhau phải cho 2 block, nhận %d", len(blocks))
	}
}

// TestCursorCommandsEntryReEmitsAfterCompaction gate đọc từ tập replay-được, nên khi compaction
// náu block cũ, lệnh phải được phát lại — nếu không, hội thoại dài mất chỉ dẫn vĩnh viễn.
func TestCursorCommandsEntryReEmitsAfterCompaction(t *testing.T) {
	message := cursorCommandsFixture("debug", "than lenh khong doi")
	var history []HistoryEntry
	for turn := int64(1); turn <= 2; turn++ {
		pending := []HistoryEntry{{TurnSeq: turn, Role: "user", Kind: "user_message", Payload: []byte(`{}`)}}
		pending = appendCursorCommandsEntry(history, pending, message, turn, "req")
		history = append(history, pending...)
	}
	if blocks := cursorCommandsBlocks(history); len(blocks) != 1 {
		t.Fatalf("truoc compaction phai co 1 block, nhận %d", len(blocks))
	}

	history = append(history, HistoryEntry{
		TurnSeq: 3,
		Role:    "system",
		Kind:    "compaction_summary",
		Payload: []byte(`{}`),
	})
	pending := []HistoryEntry{{TurnSeq: 4, Role: "user", Kind: "user_message", Payload: []byte(`{}`)}}
	pending = appendCursorCommandsEntry(history, pending, message, 4, "req")
	history = append(history, pending...)

	if blocks := cursorCommandsBlocks(history); len(blocks) != 2 {
		t.Fatalf("sau compaction block cu khong con replay-được, phải phát lại (tổng 2), nhận %d", len(blocks))
	}
}

func TestCursorCommandsEntryIgnoredWithoutCommands(t *testing.T) {
	pending := []HistoryEntry{{TurnSeq: 1, Role: "user", Kind: "user_message", Payload: []byte(`{}`)}}
	got := appendCursorCommandsEntry(nil, pending, &agentv1.UserMessage{Text: "khong co lenh"}, 1, "req")
	if len(got) != 1 {
		t.Fatalf("khong có cursor command thì không được thêm block, nhận %d entry", len(got))
	}
	if got := appendCursorCommandsEntry(nil, pending, nil, 1, "req"); len(got) != 1 {
		t.Fatalf("userMessage nil không được thêm block, nhận %d entry", len(got))
	}
}
