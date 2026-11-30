// reminders_context_test.go khoá các đường dẫn reminder mới nối vào request: policy mode
// (từng là code chết), execution contract theo turn, ngôn ngữ trả lời, trạng thái shell và
// việc không gửi trùng user request.
package forwarder

import (
	"encoding/json"
	"strings"
	"testing"

	"cursor/gen/agentv1"
	promptassets "cursor/prompt"
)

func promptContextBySource(contexts []PromptContextMessage, source string) (PromptContextMessage, bool) {
	for _, context := range contexts {
		if strings.TrimSpace(context.Source) == source {
			return context, true
		}
	}
	return PromptContextMessage{}, false
}

func persistPromptContextEntry(conversation *ConversationFile, context PromptContextMessage) {
	payload, _ := json.Marshal(promptContextEntryPayload{
		Source:      context.Source,
		Role:        context.Message.Role,
		Content:     context.Message.Content,
		ContentHash: context.ContentHash,
	})
	conversation.Entries = append(conversation.Entries, HistoryEntry{
		TurnSeq: conversation.NextTurnSeq - 1,
		Kind:    "prompt_context",
		Role:    "system",
		Payload: payload,
	})
}

func TestInjectRoutesModePolicyIntoPromptContexts(t *testing.T) {
	injector := NewReminderInjector()
	conversation := &ConversationFile{ConversationID: "conv-policy-1", NextTurnSeq: 2}
	reminders := injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil, "fix the bug", []string{"Read", "Task", "Shell"})

	// Đây chính là regression test cho bug "SystemParts không có reader": text policy phải
	// xuất hiện ở kênh PromptContexts để compiler.DerivePromptContexts tiêu thụ.
	context, ok := promptContextBySource(reminders.PromptContexts, promptContextSourceModePolicy)
	if !ok {
		t.Fatalf("mode_policy context missing; sources=%v", sourceNames(reminders.PromptContexts))
	}
	for _, required := range []string{
		"Handle work directly by default",
		"lead with the result",
		"<mode_policy>",
	} {
		if !strings.Contains(context.Message.Content, required) {
			t.Fatalf("mode_policy missing %q:\n%s", required, context.Message.Content)
		}
	}
	if !strings.HasPrefix(context.Message.Content, "<system_reminder>") {
		t.Fatalf("mode_policy must stay wrapped as a system reminder:\n%s", context.Message.Content)
	}

	// Khoá mức độ tích hợp thật: channel compiler dùng để persist phải thấy mode_policy.
	compiler := NewPromptCompiler(NewHistoryProjector(), NewToolCatalog(), NewReminderInjector(), nil)
	derived, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "fix the bug")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := promptContextBySource(derived, promptContextSourceModePolicy); !ok {
		t.Fatalf("compiler must surface mode_policy, got sources=%v", sourceNames(derived))
	}
}

func TestModePolicyEmittedOnceUntilItChanges(t *testing.T) {
	injector := NewReminderInjector()
	conversation := &ConversationFile{ConversationID: "conv-policy-2", NextTurnSeq: 2}
	first, ok := promptContextBySource(injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil, "a", nil).PromptContexts, promptContextSourceModePolicy)
	if !ok {
		t.Fatal("expected first mode_policy emit")
	}
	persistPromptContextEntry(conversation, first)

	// Cùng mode, cùng nội dung -> không lặp lại block ~1.5KB mỗi turn.
	if _, ok := promptContextBySource(injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil, "b", nil).PromptContexts, promptContextSourceModePolicy); ok {
		t.Fatal("unchanged mode_policy must not re-emit")
	}

	// Đổi mode -> nội dung đổi -> append bản mới, bản cũ vẫn nguyên trong history.
	afterModeSwitch := injector.Inject(agentv1.AgentMode_AGENT_MODE_ASK, conversation, nil, "c", nil).PromptContexts
	second, ok := promptContextBySource(afterModeSwitch, promptContextSourceModePolicy)
	if !ok {
		t.Fatal("mode change must emit a new mode_policy")
	}
	if second.ContentHash == first.ContentHash {
		t.Fatal("ask-mode policy must differ from agent-mode policy")
	}
}

// TestConstantPromptContextsDoNotAccumulate là chốt chặn chung cho lớp lỗi "nhân bản mỗi turn":
// chạy 8 turn liên tiếp qua đúng đường Inject + persist, rồi đòi không nguồn text-hằng-số nào
// xuất hiện quá 2 lần. Bắt được cả lỗi cũ (execution_contract) lẫn lỗi tương lai khi ai đó thêm
// nguồn mới mà quên gate.
func TestConstantPromptContextsDoNotAccumulate(t *testing.T) {
	compiler := NewPromptCompiler(NewHistoryProjector(), NewToolCatalog(), NewReminderInjector(), nil)
	conversation := &ConversationFile{ConversationID: "conv-accumulate", NextTurnSeq: 2}
	for turn := 0; turn < 8; turn++ {
		derived, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "fix the bug please")
		if err != nil {
			t.Fatal(err)
		}
		for _, context := range derived {
			persistPromptContextEntry(conversation, context)
		}
		conversation.NextTurnSeq++
	}
	counts := map[string]int{}
	for _, entry := range conversation.Entries {
		if strings.TrimSpace(entry.Kind) != "prompt_context" {
			continue
		}
		var payload promptContextEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			t.Fatal(err)
		}
		counts[payload.Source]++
	}
	// current_user_request mang text hằng số (trỏ bằng tham chiếu, không chép request) nên nó
	// cũng phải change-gated: một bản duy nhất cho cả phiên. Mọi nguồn policy/trạng thái khác
	// có trần riêng theo số lần nội dung thật sự đổi.
	for source, limit := range map[string]int{
		promptContextSourceModePolicy:         1,
		promptContextSourceResponseLanguage:   1,
		promptContextSourceCurrentUserRequest: 1,
		promptContextSourceActiveModeContract: 1,
	} {
		if got := counts[source]; got > limit {
			t.Fatalf("source %s emitted %d times over 8 turns, want <= %d (counts=%v)", source, got, limit, counts)
		}
	}
}
func TestDetectRequestLanguage(t *testing.T) {
	for _, testCase := range []struct {
		text string
		want string
	}{
		{text: "Refactor cái component này rồi chạy test giúp tôi nhé", want: "Vietnamese"},
		// Các ngôn ngữ Latin có dấu khác KHÔNG được gán nhầm tiếng Việt (bản cũ gán nhầm
		// "Vietnamese" cho câu Tây Ban Nha vì đếm nguyên âm Latin-1 là tín hiệu yếu).
		{text: "No me gusta esta canción, la próxima vez cámbiala", want: ""},
		{text: "Bonjour, veuillez vérifier cette fonction avant de livrer", want: ""},
		{text: "Preciso refactorar essa função e rodar os testes amanhã", want: ""},
		// Tầng 2: không có ký tự strong nào nhưng có từ khóa tiếng Việt + dấu Latin-1.
		{text: "Sao cái kia và cái này khác không vậy hả", want: "Vietnamese"},
		// Không dấu hoàn toàn: mơ hồ với cả người đọc, dán nhãn English theo heuristic chung.
		{text: "Chay test lai cho toi duoc khong", want: "English"},
		{text: "Please refactor this component and run the tests", want: "English"},
		{text: "fix it", want: ""},
		{text: "", want: ""},
		{text: "1234 5678 9012 3456", want: ""},
		{text: "Kannst du das bitte überarbeiten, dafür ist das zuständig", want: ""},
	} {
		if got := detectRequestLanguage(testCase.text); got != testCase.want {
			t.Fatalf("detectRequestLanguage(%q) = %q want %q", testCase.text, got, testCase.want)
		}
	}
}

func TestResponseLanguageReminderSuppressesWhenUnchanged(t *testing.T) {
	conversation := &ConversationFile{NextTurnSeq: 2}
	first := responseLanguageReminderText(conversation, "Vui lòng refactor component này giúp tôi", "")
	if first == nil {
		t.Fatal("expected a language reminder for Vietnamese request")
	}
	persistPromptContextEntry(conversation, *first)
	if again := responseLanguageReminderText(conversation, "Cái khác cũng tiếng Việt và dài đủ tín hiệu", ""); again != nil {
		t.Fatal("same detected language must not re-emit the reminder")
	}
	// Đổi ngôn ngữ -> bản mới được append, không sửa bản cũ.
	switchToEnglish := responseLanguageReminderText(conversation, "Now switch the answer language to English please", "")
	if switchToEnglish == nil {
		t.Fatal("language switch must emit a new reminder")
	}
	if switchToEnglish.ContentHash == first.ContentHash {
		t.Fatal("reminder content must differ after a language switch")
	}
}

// fakeResponseLanguageConfig mô phỏng config.Manager trả về ngôn ngữ đã khoá cứng.
type fakeResponseLanguageConfig struct{ language string }

func (f fakeResponseLanguageConfig) ResponseLanguage() string { return f.language }

// TestPinnedResponseLanguageOverridesEnglishInput là hợp đồng cốt lõi của tính năng: khi user
// chọn "Vietnamese" trong Settings, model phải bị ra lệnh trả lời tiếng Việt kể cả khi request
// bằng tiếng Anh — không còn đoán theo input nữa.
func TestPinnedResponseLanguageOverridesEnglishInput(t *testing.T) {
	injector := NewReminderInjector(fakeResponseLanguageConfig{language: "Vietnamese"})
	conversation := &ConversationFile{ConversationID: "conv-lang-pin", NextTurnSeq: 2}
	reminders := injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil,
		"Fix this compilation error and verify the tests pass", []string{"Read", "Shell"})
	context, ok := promptContextBySource(reminders.PromptContexts, promptContextSourceResponseLanguage)
	if !ok {
		t.Fatalf("pinned language must emit a response_language reminder; sources=%v", sourceNames(reminders.PromptContexts))
	}
	content := context.Message.Content
	if !strings.Contains(content, "Always respond in Vietnamese") {
		t.Fatalf("pinned reminder must hard-pin the language:\n%s", content)
	}
	if strings.Contains(content, "match the language of the user's requests (English)") {
		t.Fatalf("pinned mode must NOT fall back to input mirroring:\n%s", content)
	}
}

// TestUnsetResponseLanguageKeepsAutoMirror chứng minh không hồi quy: khi chưa khoá (nil seam),
// request tiếng Anh vẫn đi theo đường mirror cũ.
func TestUnsetResponseLanguageKeepsAutoMirror(t *testing.T) {
	injector := NewReminderInjector()
	conversation := &ConversationFile{ConversationID: "conv-lang-auto", NextTurnSeq: 2}
	reminders := injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil,
		"Fix this compilation error and verify the tests pass", []string{"Read", "Shell"})
	context, ok := promptContextBySource(reminders.PromptContexts, promptContextSourceResponseLanguage)
	if !ok {
		t.Fatalf("auto mode should still emit a mirror reminder for English input; sources=%v", sourceNames(reminders.PromptContexts))
	}
	if !strings.Contains(context.Message.Content, "match the language of the user's requests (English)") {
		t.Fatalf("auto mode must mirror the detected language:\n%s", context.Message.Content)
	}
	if strings.Contains(context.Message.Content, "Always respond in") {
		t.Fatalf("auto mode must not use the pinned wording:\n%s", context.Message.Content)
	}
}

// TestChecklistStartupIsBounded: mọi prompt_context đều persist và được replay mãi, nên nhắc
// tạo checklist phải có TRẦN. Nếu model phøt lờ 2 lần thì im lặng hắn, không spam turn thứ 3.
func TestChecklistStartupIsBounded(t *testing.T) {
	conversation := &ConversationFile{ConversationID: "conv-checklist", NextTurnSeq: 2}
	request := "1. đọc file\n2. tách hook\n3. chạy test"
	emitted := 0
	for turn := 0; turn < 5; turn++ {
		context := newChecklistStartupPromptContext(conversation, request)
		if context == nil {
			continue
		}
		emitted++
		persistPromptContextEntry(conversation, *context)
		conversation.NextTurnSeq++
	}
	if emitted != maxChecklistStartupReminders {
		t.Fatalf("checklist nag emitted %d times, want exactly %d", emitted, maxChecklistStartupReminders)
	}
	last := lastPromptContextContent(conversation, promptContextSourceChecklistStartup)
	if !strings.Contains(last, "reminder 2 of") {
		t.Fatalf("each nag must carry its ordinal so the hash gate cannot swallow it:\n%s", last)
	}
}

// TestShellStateReminderListsOpenShellsOnly khoá cả hai nữa của bất biến "inventory phải được
// đính chính": khi còn shell mở thì liệt kê kèm turn quan sát, khi KHÔNG còn shell mở nào thì
// phải phát block "none are open" một lần. Im lặng ở nhánh sau sẽ để lại inventory cũ nói shell
// vẫn running trong history vĩnh viễn.
func TestShellStateReminderListsOpenShellsOnly(t *testing.T) {
	runningResult := shellResult(t, "call-shell-run", "Shell", `{"command":"npm run dev"}`, `{"shell_id":"7","status":"running"}`)
	doneResult := shellResult(t, "call-shell-done", "AwaitShell", `{"shell_id":"3"}`, `{"shell_id":"3","status":"completed"}`)
	conversation := &ConversationFile{
		NextTurnSeq: 3,
		Entries: []HistoryEntry{
			{Seq: 1, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-shell-run", Payload: runningResult},
			{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-shell-done", Payload: doneResult},
		},
	}
	context := shellStateReminderText(conversation, []string{"Shell", "AwaitShell"})
	if context == nil {
		t.Fatal("expected a shell inventory reminder")
	}
	content := context.Message.Content
	if !strings.Contains(content, "shell_id=7") || !strings.Contains(content, "npm run dev") {
		t.Fatalf("open shell must be listed:\n%s", content)
	}
	if strings.Contains(content, "shell_id=3") {
		t.Fatalf("completed shell must not be listed:\n%s", content)
	}
	if !strings.Contains(content, "observed at turn 1") {
		t.Fatalf("each line must state the turn it was observed at:\n%s", content)
	}
	if !strings.Contains(content, "may have changed since") {
		t.Fatal("shell state must be worded safely for history replay")
	}
	if !strings.Contains(content, "supersedes any earlier reminder") {
		t.Fatal("shell inventory must declare that it supersedes earlier copies")
	}

	// Không có shell tool trong catalog -> không được nhắc dư.
	if got := shellStateReminderText(conversation, []string{"Read"}); got != nil {
		t.Fatal("must not emit shell state without shell tools")
	}
	// Turn hiện tại chưa đóng -> entry của chính nó không được tính.
	currentTurn := &ConversationFile{NextTurnSeq: 2, Entries: conversation.Entries}
	if got := shellStateReminderText(currentTurn, []string{"AwaitShell"}); got != nil {
		t.Fatal("open-turn entries must be excluded so the reminder stays prefix-stable")
	}

	// Shell đóng hết -> vẫn phải có block đính chính, và chỉ một lần.
	exitedResult := shellResult(t, "call-shell-exit", "AwaitShell", `{"shell_id":"7"}`, `{"shell_id":"7","status":"completed"}`)
	closed := &ConversationFile{
		NextTurnSeq: 4,
		// Thứ tự slice là thứ tự append của history: entry shell cuối phải nằm SAU entry chạy
		// lần đầu, vì collectClosedTurnShellStates lấy status cuối theo thứ tự duyệt.
		Entries: append(append([]HistoryEntry{}, conversation.Entries...),
			HistoryEntry{Seq: 3, TurnSeq: 2, Role: "tool", Kind: "tool_result", ToolCallID: "call-shell-exit", Payload: exitedResult}),
	}
	correction := shellStateReminderText(closed, []string{"AwaitShell"})
	if correction == nil {
		t.Fatal("closed shells must produce a correcting inventory, not silence")
	}
	if !strings.Contains(correction.Message.Content, "none are open") {
		t.Fatalf("expected a none-are-open correction:\n%s", correction.Message.Content)
	}
	persistPromptContextEntry(closed, *correction)
	if again := shellStateReminderText(closed, []string{"AwaitShell"}); again != nil {
		t.Fatal("the correction must be emitted once, not every turn")
	}
}

// TestCurrentUserRequestDoesNotRepeatUserText: bản váa giữa trước đó vẫn nhét excerpt 220 rune,
// mà request thật đo trong snapshot chỉ dài 102 và 103 ký tự -> block vẫn trùng 100% với
// <user_query> của cùng message. Block giờ trỏ bằng tham chiếu, nên kể cả request ngắn cũng
// không được xuất hiện lại.
func TestCurrentUserRequestDoesNotRepeatUserText(t *testing.T) {
	short := "Refactor cái component này rồi chạy test giúp tôi nhé, nó đang lỗi ở chỗ render lại"
	content := newCurrentUserRequestReminder().Message.Content
	if strings.Contains(content, short) {
		t.Fatalf("current_user_request still echoes the request:\n%s", content)
	}
	if len([]rune(content)) > 520 {
		t.Fatalf("reminder should be a short pointer, got %d runes", len([]rune(content)))
	}
	if !strings.HasSuffix(content, "</current_user_request>") {
		t.Fatalf("reminder block not closed:\n%s", content)
	}
	if !strings.Contains(content, "<user_query>") {
		t.Fatalf("reminder must anchor back to <user_query>:\n%s", content)
	}
	if !strings.Contains(content, "resolved and verified") {
		t.Fatalf("reminder must carry the verify instruction:\n%s", content)
	}
	// Text phải bất biến giữa các turn thì gate mới triệt tiêu được bản lặp; nếu ai đó nhét
	// lại thông tin theo turn vào đây, current_user_request sẽ quay về mô hình k bản/turn.
	if again := newCurrentUserRequestReminder(); again.Message.Content != content || again.ContentHash == "" {
		t.Fatalf("reminder text must stay constant across turns to be gated:\n%s", again.Message.Content)
	}
	// Block chỉ persist MỘT lần nên câu chữ phải đứng được như lịch sử: bản ở turn 1 model vẫn
	// đọc lại ở turn 50, khi đó "for this turn" / "the user message above" chỉ vào chỗ sai.
	for _, stale := range []string{"for this turn", "user message above", "it is not repeated here"} {
		if strings.Contains(strings.ToLower(content), stale) {
			t.Fatalf("wording %q rots once the block is replayed as history:\n%s", stale, content)
		}
	}
}
func TestAgentPromptAssetRequiresVerification(t *testing.T) {
	asset := readAgentPromptAssetForTest(t)
	normalized := strings.ReplaceAll(asset, "\r\n", "\n")
	if strings.Contains(normalized, "Do NOT run terminal commands") {
		t.Fatal("agent prompt still forbids running tests after edits")
	}
	for _, required := range []string{
		"<validating_work>",
		"Never return an unverified result as done",
		"<tool_calling>",
		"<maximize_parallel_tool_calls>",
		"<delegation>",
		"<good-example>",
		"<bad-example>",
	} {
		if !strings.Contains(normalized, required) {
			t.Fatalf("agent prompt missing %q", required)
		}
	}
	// Identity: model không được tuyên bố là Cursor hay tự xưng sản phẩm/wrapper nào khác;
	// nó là Antigravity Agent (khớp đúng wrapper systemInstruction của nền tảng) trên model
	// được cấu hình.
	if strings.Contains(normalized, "You are Cursor ") || strings.Contains(normalized, "You operate in Cursor") {
		t.Fatal("agent prompt still claims a Cursor identity")
	}
	if !strings.Contains(normalized, "Antigravity Agent") {
		t.Fatal("agent prompt lost the Antigravity Agent identity")
	}
}

// TestAllModePromptAssetsCarryNoProductBranding khoá cùng một bất biến trên cả 6 mode asset:
// không còn dòng "Create by @leookun in .../cursor-byok" mâu thuẫn với persona của nền tảng.
func TestAllModePromptAssetsCarryNoProductBranding(t *testing.T) {
	for _, mode := range []promptassets.Mode{
		promptassets.ModeAgent, promptassets.ModeAsk, promptassets.ModePlan,
		promptassets.ModeDebug, promptassets.ModeMultitask, promptassets.ModeSubagent,
	} {
		raw, err := promptassets.ReadPrompt(mode)
		if err != nil {
			t.Fatalf("read %s prompt: %v", mode, err)
		}
		rendered := sanitizePromptAsset(raw, "test-model")
		for _, forbidden := range []string{"cursor-byok", "leookun", "You are Cursor ", "You operate in Cursor"} {
			if strings.Contains(rendered, forbidden) {
				t.Fatalf("%s prompt still contains %q", mode, forbidden)
			}
		}
		if !strings.Contains(rendered, "Antigravity Agent") {
			t.Fatalf("%s prompt lost the Antigravity Agent identity", mode)
		}
		if strings.Contains(rendered, "{{FAKE_MODEL_NAME}}") {
			t.Fatalf("%s prompt still leaks an unrendered placeholder", mode)
		}
	}
}

func TestSanitizePromptAssetNormalizesLineEndings(t *testing.T) {
	got := sanitizePromptAsset("# General system prompt\r\nline one\r\nline two\r\n", "gemini-test")
	if strings.Contains(got, "\r") {
		t.Fatalf("sanitizePromptAsset must strip CR bytes, got %q", got)
	}
	if !strings.Contains(got, "line one\nline two") {
		t.Fatalf("content lost during normalization: %q", got)
	}
}

// shellResult dựng payload tool_result của shell tool đúng định dạng history lưu (arguments
// là JSON string, result_text là JSON string) để collectClosedTurnShellStates đọc được.
func shellResult(t *testing.T, callID string, tool string, args string, result string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_call_id": callID,
		"tool_name":    tool,
		"arguments":    args,
		"result_text":  result,
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// lastPromptContextContent đọc lại nội dung đã persist của một nguồn, để test đo kết quả thật
// thay vì đo giá trị hàm trả về.
func lastPromptContextContent(conversation *ConversationFile, source string) string {
	for index := len(conversation.Entries) - 1; index >= 0; index-- {
		var payload promptContextEntryPayload
		if err := json.Unmarshal(conversation.Entries[index].Payload, &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.Source) == source {
			return payload.Content
		}
	}
	return ""
}

// TestStateRemindersReachEveryModeReturnPath khoá lỗi W9: Inject có ba nhánh return sớm
// (subagent, debug, plan) và bản vá trước chỉ nối reminder trạng thái ở nhánh cuối, nên debug
// — mode chạy shell nền nhiều nhất — không bao giờ nhận được shell inventory.
func TestStateRemindersReachEveryModeReturnPath(t *testing.T) {
	runningResult := shellResult(t, "call-shell-run", "Shell", `{"command":"npm run dev"}`, `{"shell_id":"7","status":"running"}`)
	newConversation := func(subagent string) *ConversationFile {
		return &ConversationFile{
			ConversationID:   "conv-state-" + subagent,
			NextTurnSeq:      3,
			SubagentTypeName: subagent,
			Entries: []HistoryEntry{
				{Seq: 1, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-shell-run", Payload: runningResult},
			},
		}
	}
	shellTools := []string{"Read", "Shell", "AwaitShell"}
	injector := NewReminderInjector()
	cases := []struct {
		name         string
		mode         agentv1.AgentMode
		conversation *ConversationFile
	}{
		{name: "agent", mode: agentv1.AgentMode_AGENT_MODE_AGENT, conversation: newConversation("")},
		{name: "debug", mode: agentv1.AgentMode_AGENT_MODE_DEBUG, conversation: newConversation("")},
		{name: "plan", mode: agentv1.AgentMode_AGENT_MODE_PLAN, conversation: newConversation("")},
		{name: "subagent", mode: agentv1.AgentMode_AGENT_MODE_AGENT, conversation: newConversation("explore")},
	}
	for _, testCase := range cases {
		reminders := injector.Inject(testCase.mode, testCase.conversation, nil, "Vui lòng refactor cái component này giúp tôi nhé", shellTools)
		if _, ok := promptContextBySource(reminders.PromptContexts, promptContextSourceShellState); !ok {
			t.Fatalf("%s: shell_state reminder missing, sources=%v", testCase.name, sourceNames(reminders.PromptContexts))
		}
		if _, ok := promptContextBySource(reminders.PromptContexts, promptContextSourceResponseLanguage); !ok {
			t.Fatalf("%s: response_language reminder missing, sources=%v", testCase.name, sourceNames(reminders.PromptContexts))
		}
	}
	// Subagent không bị nhắc tạo checklist (task của nó đã được cha giới hạn).
	sub := injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, newConversation("explore"), nil,
		"1. đọc file\n2. tách hook\n3. chạy test", shellTools)
	if _, ok := promptContextBySource(sub.PromptContexts, promptContextSourceChecklistStartup); ok {
		t.Fatal("subagent must not be nudged to create a checklist")
	}
}

// TestPersistedStateRemindersDeclareSupersession: mọi nguồn có nội dung đổi theo thời gian phải
// tự nói rõ bản nào thắng, vì projector replay cả bản cũ lẫn bản mới.
func TestPersistedStateRemindersDeclareSupersession(t *testing.T) {
	runningResult := shellResult(t, "call-shell-run", "Shell", `{"command":"npm run dev"}`, `{"shell_id":"7","status":"running"}`)
	conversation := &ConversationFile{
		NextTurnSeq: 3,
		Entries: []HistoryEntry{
			{Seq: 1, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-shell-run", Payload: runningResult},
		},
	}
	injector := NewReminderInjector()
	reminders := injector.Inject(agentv1.AgentMode_AGENT_MODE_AGENT, conversation, nil, "Vui lòng refactor cái component này nhé", []string{"Read", "Shell", "AwaitShell"})
	for _, source := range []string{promptContextSourceModePolicy, promptContextSourceResponseLanguage, promptContextSourceShellState} {
		context, ok := promptContextBySource(reminders.PromptContexts, source)
		if !ok {
			t.Fatalf("%s missing, sources=%v", source, sourceNames(reminders.PromptContexts))
		}
		if !strings.Contains(context.Message.Content, promptContextSupersedesNote) {
			t.Fatalf("%s must carry the supersession sentence:\n%s", source, context.Message.Content)
		}
	}
}

// TestModePolicyReEmitsAfterCompactionHidesIt bắt lỗi gate nhìn nhầm store thô:
// compactedPromptProjectionEntries bỏ mọi entry prompt_context trước ranh giới compaction
// (shouldPreserveAutoCompactionEntry không có nhánh prompt_context), nên block policy vẫn còn
// trong conversation.Entries nhưng model không còn thấy. Gate nếu đọc store thô sẽ chặn vĩnh
// viễn và toàn bộ policy (kể cả execution contract verify) biến mất sau compaction đầu tiên.
func TestModePolicyReEmitsAfterCompactionHidesIt(t *testing.T) {
	compiler := NewPromptCompiler(NewHistoryProjector(), NewToolCatalog(), NewReminderInjector(), nil)
	conversation := &ConversationFile{ConversationID: "conv-compact-policy", NextTurnSeq: 2}

	derived, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "fix the bug please")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := promptContextBySource(derived, promptContextSourceModePolicy); !ok {
		t.Fatalf("first turn must emit mode_policy, sources=%v", sourceNames(derived))
	}
	for _, context := range derived {
		persistPromptContextEntry(conversation, context)
	}

	// Turn kế tiếp, chưa compaction: gate phải chặn lặp.
	conversation.NextTurnSeq = 3
	second, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "continue please")
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := promptContextBySource(second, promptContextSourceModePolicy); ok {
		t.Fatal("unchanged mode_policy must not re-emit before compaction")
	}

	// Chèn compaction summary SAU các entry đã persist -> projector cắt block policy khỏi replay.
	summary, err := json.Marshal(compactionSummaryEntryPayload{
		Summary:           "earlier turns summarized",
		Trigger:           "auto",
		CurrentTurnSeq:    3,
		MessagesToCompact: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	conversation.Entries = append(conversation.Entries, HistoryEntry{
		Seq:     int64(len(conversation.Entries) + 1),
		TurnSeq: 3,
		Kind:    "compaction_summary",
		Role:    "system",
		Payload: summary,
	})
	replay, err := NewHistoryProjector().ProjectPromptReplay(conversation)
	if err != nil {
		t.Fatal(err)
	}
	for _, message := range replay {
		if strings.Contains(message.Content, "<mode_policy>") {
			t.Fatal("premise broken: compaction must hide the old mode_policy from the model")
		}
	}

	// Hệ quả bắt buộc: gate nhìn tập replay phải phát lại policy cho model.
	conversation.NextTurnSeq = 4
	third, err := compiler.DerivePromptContexts(conversation, agentv1.AgentMode_AGENT_MODE_AGENT, "keep going please")
	if err != nil {
		t.Fatal(err)
	}
	restored, ok := promptContextBySource(third, promptContextSourceModePolicy)
	if !ok {
		t.Fatalf("mode_policy must be re-emitted after compaction hid it, sources=%v", sourceNames(third))
	}
	if !strings.Contains(restored.Message.Content, "Never present an unverified result as done") {
		t.Fatal("re-emitted policy lost the verify contract")
	}
}

func sourceNames(contexts []PromptContextMessage) []string {
	names := make([]string, 0, len(contexts))
	for _, context := range contexts {
		names = append(names, context.Source)
	}
	return names
}

// readAgentPromptAssetForTest đọc asset agent prompt rồi chạy qua đúng sanitizePromptAsset
// mà compiler dùng, để test phản ánh text model thực sự nhận.
func readAgentPromptAssetForTest(t *testing.T) string {
	t.Helper()
	raw, err := promptassets.ReadPrompt(promptassets.ModeAgent)
	if err != nil {
		t.Fatalf("read agent prompt asset: %v", err)
	}
	return sanitizePromptAsset(raw, "test-model")
}
