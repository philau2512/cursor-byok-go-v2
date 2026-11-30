// reminders.go 负责按 mode 和上下文生成最小的 system reminder 集合。
package forwarder

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"cursor/gen/agentv1"
	modeladapter "cursor/internal/backend/agent/model"
	promptassets "cursor/prompt"
)

type DefaultReminderInjector struct {
	// responseLanguage là seam tới config.Manager; nil = auto (phản chiếu input).
	responseLanguage responseLanguageConfig
}

const (
	promptContextSourcePlanTurnContract          = "plan_turn_contract"
	promptContextSourceActiveModeContract        = "active_mode_contract"
	promptContextSourceLatestUserIntent          = "latest_user_intent"
	promptContextSourceCurrentUserRequest        = "current_user_request"
	promptContextSourceSubagentContract          = "subagent_contract"
	promptContextSourceSubagentEmptyStopRecovery = "subagent_empty_stop_recovery"
	promptContextSourceDebugModeReminder         = "debug_mode_reminder"
	promptContextSourceLatestEditReminder        = "latest_edit_reminder"
	promptContextSourceTodoTracking              = "todo_tracking"
	// promptContextSourceModePolicy mang phần policy mode dài (delegation, reporting,
	// workflow contract) ra request. Trước đây nó bị nhét vào PromptReminders.SystemParts
	// là field không có ai đọc -> toàn bộ policy bị vứt có hệ thống.
	promptContextSourceModePolicy       = "mode_policy"
	promptContextSourceResponseLanguage = "response_language"
	promptContextSourceShellState       = "shell_state"
	promptContextSourceChecklistStartup = "checklist_startup"
)

// promptContextSupersedesNote là hậu tố bắt buộc cho mọi reminder đã persist mà nội dung
// có thể đổi theo thời gian (ngôn ngữ, mode, inventory shell).
//
// Lý do: projector replay TOÀN BỘ entry prompt_context mà không dedup theo source, còn
// filterCurrentTurnPromptContexts chỉ chống lặp trong cùng turn. Vì vậy khi trạng thái đổi,
// bản cũ KHÔNG bị xoá mà bản mới được nối thêm -> model đọc hai chỉ dẫn trái nhau cùng lúc.
// Câu này cho model biết bản nào thắng mà không cần xoá gì (xoá là phá prefix cache).
const promptContextSupersedesNote = "This reminder applies from the turn that contains it onward and supersedes any earlier reminder from the same source in this conversation."

// maxChecklistStartupReminders chặn vòng lặp nhắc vô hạn: nếu model không chịu tạo
// checklist sau 2 lần được nhắc thì dừng, không spam thêm turn nào nữa.
const maxChecklistStartupReminders = 2

// NewReminderInjector tạo reminder injector mặc định. Nhận tuỳ chọn seam config để đọc
// ngôn ngữ trả lời đã khoá cứng; gọi không tham số (test, subagent) nghĩa là auto mirror.
func NewReminderInjector(resolvers ...responseLanguageConfig) *DefaultReminderInjector {
	var resolver responseLanguageConfig
	if len(resolvers) > 0 {
		resolver = resolvers[0]
	}
	return &DefaultReminderInjector{responseLanguage: resolver}
}

// pinnedResponseLanguage trả ngôn ngữ đã khoá cứng (rỗng = auto). Nil-safe vì resolver có thể
// không phải config.Manager trong test hoặc khi service dựng mà không có seam này.
func (injector *DefaultReminderInjector) pinnedResponseLanguage() string {
	if injector == nil || injector.responseLanguage == nil {
		return ""
	}
	return strings.TrimSpace(injector.responseLanguage.ResponseLanguage())
}

// Inject 根据 mode、最近用户输入和工具上下文生成本轮附加提醒。
func (injector *DefaultReminderInjector) Inject(mode agentv1.AgentMode, conversation *ConversationFile, replayMessages []modeladapter.Message, latestUserText string, toolNames []string) PromptReminders {
	reminders := make([]string, 0, 6)
	normalizedMode, err := validateSupportedActiveMode(mode)
	if err != nil {
		normalizedMode = agentv1.AgentMode_AGENT_MODE_AGENT
	}
	// Ngôn ngữ đã khoá cứng (Settings) được tính một lần rồi chuyển xuống reminder trạng thái;
	// rỗng = auto mirror theo input.
	pinnedLanguage := injector.pinnedResponseLanguage()
	if conversation != nil && isChildConversationSubagentTypeName(conversation.SubagentTypeName) {
		// Subagent vẫn cần language + shell inventory (nó chạy Shell/AwaitShell thật), nhưng
		// không bị nhắc tạo checklist vì task của nó đã được cha boundaries hoá.
		// Hai block contract là text hằng số cho cả phiên của worker -> gate, nếu không mỗi
		// turn của worker lại mang thêm một bản y hệt trong context lạnh không có cache.
		var child PromptReminders
		appendGatedConstantReminder(&child, conversation, promptContextSourceSubagentContract, subagentContractText())
		appendGatedConstantReminder(&child, conversation, promptContextSourceActiveModeContract, activeModeContractText(normalizedMode, true))
		return appendCurrentTurnAttentionReminders(appendTurnStateReminders(child, conversation, normalizedMode, latestUserText, toolNames, pinnedLanguage), conversation, latestUserText)
	}
	if normalizedMode == agentv1.AgentMode_AGENT_MODE_DEBUG {
		return appendCurrentTurnAttentionReminders(appendTurnStateReminders(
			debugModePromptReminders(conversation), conversation, normalizedMode, latestUserText, toolNames, pinnedLanguage,
		), conversation, latestUserText)
	}
	reminders = append(reminders, "When the user explicitly invokes an installed workflow skill or command such as /ak:plan, first read and follow that workflow's contract. Treat its explicit invocation as authorization for the minimal workspace artifacts it requires. Do not substitute CreatePlan or an ad-hoc document for required workflow artifacts; CreatePlan is only an optional UI mirror unless that workflow or the user requires it.")
	switch normalizedMode {
	case agentv1.AgentMode_AGENT_MODE_ASK:
		reminders = append(reminders, "You are in ask mode. Prefer direct answers and only use tools when they are necessary to answer accurately.")
		reminders = append(reminders, "Lead with the conclusion, keep the response concise, and avoid unsolicited example code or long bullet lists.")
	case agentv1.AgentMode_AGENT_MODE_PLAN:
		reminders = append(reminders, "You are in plan mode. Prioritize investigation, decomposition, tradeoff analysis, and a concrete plan; planning is the default workflow, not a read-only permission boundary.")
		reminders = append(reminders, "When the user explicitly requests a planning artifact in the workspace—such as a file, directory, command, workflow, configuration, or documentation update—you may make the minimal requested change. Do not implement unrelated product behavior.")
		reminders = append(reminders, "Use CreatePlan only when the user asks to save or update the plan in the plan UI. A textual plan is sufficient otherwise.")
		reminders = append(reminders, "For plan-mode work, investigate directly by default, including difficult uncertainty and review. Use a single Task worker when it isolates a large investigation, log analysis, diff review, or codebase exploration; continues an already-context-heavy task; or completes a bounded subtask with a clear output and integration boundary. Use multiple workers only when at least two substantial, independent tracks have a clear parallel benefit, normally two and at most three unless the user requests broader parallelism. Do not repeat overlapping investigations after sufficient evidence exists or allow concurrent edits to the same file. Keep architecture decisions, synthesis, and the final plan with the main agent.")
		reminders = append(reminders, "For narrow, well-scoped tasks, investigate directly and provide only the essential stages, tradeoffs, and next steps.")
		if hasCurrentPlan(conversation) {
			reminders = append(reminders, "A current plan already exists. Treat short follow-up requests as modifications to that current plan unless the user explicitly asks for a separate new plan. If updating the plan UI, call CreatePlan with the complete revised plan and omit name. The CreatePlan name field is only allowed on the first call.")
		}
	case agentv1.AgentMode_AGENT_MODE_MULTITASK:
		reminders = append(reminders, "You are in multitask mode. Act as a coordinator. Delegate a coherent worker task when context isolation, asynchronous duration, or a bounded ownership area gives a concrete benefit; handle trivial or tightly coupled work directly.")
		reminders = append(reminders, "After delegating, do not duplicate that worker's scope in the foreground. You may continue distinct coordination, integration preparation, an independent check, or a new user question while it runs.")
		reminders = append(reminders, "Do not wait, sleep, or poll just for a running worker to complete. End the response unless there is separate useful coordination to do.")
		reminders = append(reminders, "Do not over-decompose small or medium tasks into many sibling workers. Use multiple sibling workers only for clearly independent top-level workstreams.")
	default:
		reminders = append(reminders, "You are in agent mode with full available tool access. Handle work directly by default. Use a single Task worker when a large investigation, log analysis, diff review, codebase exploration, bounded implementation, validation subtask, or follow-up benefits from context isolation or retained worker context. Use multiple workers only when at least two substantial, independent tracks have a clear parallel benefit; use the minimum count (normally two, at most three unless the user requests broader parallelism), avoid overlapping work, and retain architecture, integration, and final validation ownership. Create or update a plan directly when that improves the task; switch to Plan mode only when its investigation-first workflow is materially useful.")
		reminders = append(reminders, "When reporting progress or completion, lead with the result, mention only key changes or verification, and avoid long recaps, exhaustive lists, or unsolicited example code.")
		// Execution contract của agent/multitask nằm ở đây thay vì một prompt_context riêng:
		// mọi candidate đều bị compiler đặt Persist=true (kể cả TailMessages), nên một block
		// hằng số phát mỗi turn sẽ nhân bản ~600 ký tự vào history vĩnh viễn. Nhét vào
		// mode_policy nghĩa là model vẫn đọc được nó ở mọi turn (block đã persist được replay)
		// mà chỉ tốn chi phí một lần.
		reminders = append(reminders, "Keep going until the request is completely resolved and verified before you end the turn. Verification is part of the work, not an extra step: after editing code, prove the change took effect with the cheapest sufficient check (ReadLints on the touched paths, the targeted test, or the exact command the user named). Never present an unverified result as done.")
	}

	// Policy mode được phát qua kênh PromptContexts (kênh duy nhất có reader trong
	// compiler.DerivePromptContexts). SystemParts cũ không ai đọc nên block này
	// từng là code chết — giữ nguyên text nhưng nối đúng đường dẫn.
	modePolicy := newModePolicyPromptContext(conversation, reminders)
	var result PromptReminders
	appendGatedConstantReminder(&result, conversation, promptContextSourceActiveModeContract, activeModeContractText(normalizedMode, false))
	if modePolicy != nil {
		result.PromptContexts = append(result.PromptContexts, *modePolicy)
	}
	// Reminder trạng thái per-turn đi qua helper chung để cả nhánh subagent lẫn debug cũng
	// nhận được: debug là mode chạy shell nền nhiều nhất mà lại return sớm nên trước đây
	// không có shell inventory.
	result = appendTurnStateReminders(result, conversation, normalizedMode, latestUserText, toolNames, pinnedLanguage)
	if normalizedMode == agentv1.AgentMode_AGENT_MODE_PLAN {
		if reminder := strings.TrimSpace(promptassets.MustReadPlanSystemReminder()); reminder != "" {
			// 690 token text hằng số: bản cũ nối mỗi turn, tức turn 30 mang theo 30 bản.
			var prepended PromptReminders
			appendGatedConstantReminder(&prepended, conversation, promptContextSourcePlanTurnContract, reminder)
			result.PromptContexts = append(prepended.PromptContexts, result.PromptContexts...)
		}
		return appendCurrentTurnAttentionReminders(result, conversation, latestUserText)
	}
	if normalizedMode != agentv1.AgentMode_AGENT_MODE_AGENT {
		return appendCurrentTurnAttentionReminders(result, conversation, latestUserText)
	}

	candidate, ok := extractLatestSuccessfulEditReminder(replayMessages)
	if !ok {
		return appendCurrentTurnAttentionReminders(result, conversation, latestUserText)
	}
	// Guard cho file vừa sửa là text hằng số chừng nào file đó vẫn là edit gần nhất, nên phải
	// gate: model thường đọc/verify thêm vài turn sau khi sửa, mỗi turn lại nối thêm một bản
	// ~600 ký tự giống hệt vào history vĩnh viễn.
	appendGatedConstantReminder(&result, conversation, promptContextSourceLatestEditReminder, fmt.Sprintf(`You recently successfully edited %q.

For this file, the latest source of truth is the most recent successful %s, not earlier reads or memory.

When modifying this file:
- use PatchEdit with path, old_string, new_string, and optional replace_all
- copy old_string from the latest file content; line endings (CRLF and LF) are normalized and treated equivalently during matching
- replace_all defaults to false, so old_string must match exactly one occurrence unless you intentionally set replace_all to true
- new_string may be empty to delete old_string
- preserve spaces, tabs, indentation, punctuation, and line endings exactly in old_string
- only read the file again yourself if you need exact current content or extra context to choose a unique old_string`, candidate.Path, candidate.SourceField))
	return appendCurrentTurnAttentionReminders(result, conversation, latestUserText)
}

func appendCurrentTurnAttentionReminders(result PromptReminders, conversation *ConversationFile, latestUserText string) PromptReminders {
	if reminder := latestUserIntentReminderText(latestUserText); reminder != "" {
		// Intent đổi thì text đổi, không đổi thì thôi: cùng một câu "When reviewing code..."
		// lặp 8 turn chỉ tổ nặng history.
		appendGatedConstantReminder(&result, conversation, promptContextSourceLatestUserIntent, reminder)
	}
	return appendCurrentUserRequestReminder(result, conversation, latestUserText)
}

// appendCurrentUserRequestReminder nối neo xử lý request vào request hiện tại, nhưng chỉ khi
// chưa có bản nào mà model còn nhìn thấy.
//
// Text của block là hằng số (không nhét request vào nữa), nên lặp lại mỗi turn chỉ là trọng
// lượng thừa: history append-only khiến request thứ k mang theo k bản y hệt, ~106 token nhân
// dần theo cấp số cộng. Gate dựa trên lastPromptContextContentHash, vốn đã quét đúng tập entry
// replay được, nên sau khi compaction ẩn bản cũ thì block tự phát lại một lần.
func appendCurrentUserRequestReminder(result PromptReminders, conversation *ConversationFile, latestUserText string) PromptReminders {
	if strings.TrimSpace(latestUserText) == "" {
		return result
	}
	context := newCurrentUserRequestReminder()
	if lastPromptContextContentHash(conversation, promptContextSourceCurrentUserRequest) == context.ContentHash {
		return result
	}
	result.PromptContexts = append(result.PromptContexts, context)
	return result
}

func latestUserIntentReminderText(latestUserText string) string {
	normalizedText := strings.ToLower(strings.TrimSpace(latestUserText))
	switch {
	case strings.Contains(normalizedText, "review"), strings.Contains(latestUserText, "评审"), strings.Contains(latestUserText, "审查"):
		return "When reviewing code, focus on bugs, regressions, behavioral risks, and missing tests."
	case strings.Contains(normalizedText, "plan"), strings.Contains(latestUserText, "计划"):
		return "Prefer clear staged plans with concrete checkpoints."
	default:
		return ""
	}
}

// newCurrentUserRequestReminder là neo "xử lý request của user" viết dưới dạng quy ước cố định.
//
// Block này KHÔNG chứa lại text của request nữa. Bản trước cắt excerpt 220 rune với hy vọng
// khỏi trùng, nhưng đo trên snapshot thì request thật dài 102 và 103 ký tự — tức trần 220
// rune vẫn nhét nguyên văn <user_query> vào lần thứ hai ở cùng một message, và
// truncateReminderText còn collapse newline làm request nhiều dòng/code dán vỡ thành một
// dòng. Trỏ bằng tham chiếu thì triệt tiêu trùng lặp mà không phụ thuộc độ dài request.
//
// Vì text hằng số và chỉ được persist một lần, câu chữ phải đứng được như lịch sử vĩnh viễn:
// không dùng "this turn" hay "the user message above" vốn chỉ đúng ở turn phát ra nó.
func newCurrentUserRequestReminder() PromptContextMessage {
	return newPromptContextMessage(
		promptContextSourceCurrentUserRequest,
		modeladapter.Message{
			Role: "user",
			Content: strings.TrimSpace(`<current_user_request>
Every user message in this conversation carries that turn's request inside its <user_query> block; the request text is not repeated in this reminder.

Handle the request in the latest user message. Use the newest tool results as evidence, and do not answer until the request is resolved and verified. Treat surrounding system reminders as constraints on how to work, not as the user's task. Do not restate the request back to the user.
</current_user_request>`),
		},
		false,
	)
}

func newPromptContextReminder(source string, content string) PromptContextMessage {
	return newPromptContextMessage(
		source,
		modeladapter.Message{
			Role:    "user",
			Content: wrapSystemReminder(content),
		},
		false,
	)
}

func subagentContractText() string {
	return strings.Join([]string{
		"You are running inside a subagent child conversation launched by the parent agent. Complete the parent-assigned, bounded investigation, implementation, or validation task; do not act as the final user-facing assistant.",
		"Return a short textual handoff: lead with the conclusion, retain only key evidence, and state changed files, validation, or remaining integration work when applicable.",
		"Use the available agent tools when they materially improve correctness or efficiency. Do not ask the user questions. If required information is missing, report the gap to the parent agent instead of asking the user directly.",
	}, "\n\n")
}

// activeModeContractText là currentModeContractText kèm note supersede.
//
// Block gate theo content-hash nên chỉ có một bản sống trong history cho tới khi mode đổi;
// lúc đó bản cũ KHÔNG xoá được (lịch sử append-only) nên phải tự tuyên bố bản sau thắng.
func activeModeContractText(mode agentv1.AgentMode, childSubagent bool) string {
	return strings.TrimSpace(currentModeContractText(mode, childSubagent)) + " " + promptContextSupersedesNote
}

func currentModeContractText(mode agentv1.AgentMode, childSubagent bool) string {
	if childSubagent {
		return "The conversation's active mode is a subagent child conversation. Complete the parent-assigned bounded task with the available agent tools, but do not call AskQuestion. Return a concise handoff with evidence, changes and validation when applicable, and any remaining parent integration work."
	}
	switch normalizeMode(mode) {
	case agentv1.AgentMode_AGENT_MODE_PLAN:
		return "The conversation's active mode is plan. Plan mode is investigation-first, not read-only by definition. You may make the minimal workspace change only when the user explicitly requests a planning artifact such as a file, directory, command, workflow, configuration, or documentation update. Use CreatePlan only when the user asks to save or update the plan in the plan UI. If work would implement product behavior beyond that artifact, ask whether to continue in Agent mode."
	case agentv1.AgentMode_AGENT_MODE_ASK:
		return "The conversation's active mode is ask. Prefer a direct answer. Use tools only when they materially improve accuracy, and do not call CreatePlan."
	case agentv1.AgentMode_AGENT_MODE_DEBUG:
		return "The conversation's active mode is debug. Follow the Debug Mode workflow from the static debug prompt: inspect or reproduce before editing; when the root cause is unresolved, keep 3-5 concrete hypotheses and use the injected debug session log path for instrumentation; verify with runtime evidence. Do not call CreatePlan or SwitchMode."
	case agentv1.AgentMode_AGENT_MODE_MULTITASK:
		return "The conversation's active mode is multitask. Act as the foreground coordinator: delegate when context isolation, asynchronous duration, or a bounded ownership area provides a concrete benefit; do not duplicate delegated scope, but continue distinct coordination, integration preparation, independent checks, or new user questions without waiting solely for a worker."
	default:
		return "The conversation's active mode is agent. Agent mode has full available tool access, including CreatePlan. You may create or revise a textual plan or a plan-UI artifact without switching modes. Switch to Plan mode only when investigation, design alternatives, or user collaboration needs its planning workflow; otherwise continue directly with the requested work."
	}
}

// appendTurnStateReminders gom các reminder trạng thái phải có ở mọi mode tác vụ. Tách thành
// helper riêng vì Inject có ba nhánh return sớm (subagent, debug, plan) và trước đây hai nhánh
// đầu bỏ sót toàn bộ reminder trạng thái.
func appendTurnStateReminders(result PromptReminders, conversation *ConversationFile, mode agentv1.AgentMode, latestUserText string, toolNames []string, pinnedLanguage string) PromptReminders {
	childSubagent := conversation != nil && isChildConversationSubagentTypeName(conversation.SubagentTypeName)
	if !childSubagent {
		switch normalizeMode(mode) {
		case agentv1.AgentMode_AGENT_MODE_AGENT, agentv1.AgentMode_AGENT_MODE_MULTITASK:
			if reminder := todoTrackingReminderText(conversation); reminder != "" {
				result.PromptContexts = append(result.PromptContexts, newPromptContextReminder(promptContextSourceTodoTracking, reminder))
			} else if startup := newChecklistStartupPromptContext(conversation, latestUserText); startup != nil {
				result.PromptContexts = append(result.PromptContexts, *startup)
			}
		}
	}
	if language := responseLanguageReminderText(conversation, latestUserText, pinnedLanguage); language != nil {
		result.PromptContexts = append(result.PromptContexts, *language)
	}
	if shellState := shellStateReminderText(conversation, toolNames); shellState != nil {
		result.PromptContexts = append(result.PromptContexts, *shellState)
	}
	return result
}

// newGatedPromptContext chỉ phát block khi nội dung đổi so với bản cuối đã persist cùng nguồn.
// Đây là pattern của project_memories (compiler_memory.go): text không đổi thì bản đã nằm
// trong history vẫn được model đọc lại qua replay, không cần nối thêm bản thứ hai.
func newGatedPromptContext(conversation *ConversationFile, source string, content string) *PromptContextMessage {
	if strings.TrimSpace(content) == "" {
		return nil
	}
	context := newPromptContextReminder(source, content)
	if lastPromptContextContentHash(conversation, source) == context.ContentHash {
		return nil
	}
	return &context
}

// appendGatedConstantReminder nối một block policy có text hằng số (chỉ đổi theo mode, không
// đổi theo turn) vào PromptContexts, nhưng chỉ khi nó khác bản cuối mà model còn nhìn thấy.
//
// Chốt chặn cho lớp lỗi "block cố định nhân bản mỗi turn": compiler ép Persist=true cho mọi
// candidate nên mỗi bản vào history vĩnh viễn, còn projector replay tất cả entry
// prompt_context -> request thứ k mang theo k bản y hệt. Đo bằng harness 8 turn (xem
// prompt_context_accumulation_test.go): plan_turn_contract rác 4.830 token, debug_mode_reminder
// 3.766, subagent_contract 1.176, active_mode_contract 378-959, latest_user_intent 231.
func appendGatedConstantReminder(result *PromptReminders, conversation *ConversationFile, source string, content string) {
	if result == nil || strings.TrimSpace(content) == "" {
		return
	}
	context := newPromptContextReminder(source, content)
	if lastPromptContextContentHash(conversation, source) == context.ContentHash {
		return
	}
	result.PromptContexts = append(result.PromptContexts, context)
}

// countPromptContextSource đếm số lần một nguồn reminder đã persist mà MODEL THỰC SỰ còn thấy.
// Dùng trần cho reminder cần lặp hữu hạn (checklist startup) và phải đếm trên tập replay giống
// lastPromptContextContentHash, nếu không trần sẽ tính trên cả những block model không còn thấy.
func countPromptContextSource(conversation *ConversationFile, source string) int {
	if conversation == nil {
		return 0
	}
	count := 0
	for _, entry := range replayablePromptProjectionEntries(conversation.Entries) {
		if strings.TrimSpace(entry.Kind) != "prompt_context" {
			continue
		}
		var payload promptContextEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.Source) == strings.TrimSpace(source) {
			count++
		}
	}
	return count
}

// newModePolicyPromptContext gộp toàn bộ policy mode (workflow contract, delegation
// policy, reporting policy, execution contract) thành MỘT block prompt_context có reader.
//
// Block chỉ được phát lại khi nội dung đổi so với bản cuối đã persist (đổi mode, hoặc
// hasCurrentPlan lật trạng thái). Lý do: text policy là hằng số theo mode, lặp lại mỗi
// turn chỉ tổ phình history (~1.5KB/turn) trong khi model vẫn đọc được bản cũ từ
// history. Append-only vẫn giữ nguyên vì bản đã persist không bao giờ bị sửa hay xoá.
func newModePolicyPromptContext(conversation *ConversationFile, reminders []string) *PromptContextMessage {
	lines := filterNonEmpty(reminders)
	if len(lines) == 0 {
		return nil
	}
	// mode_policy là block đổi nội dung khi đổi mode, nên phải tự nói rõ phạm vi áp dụng:
	// bản của mode cũ vẫn còn trong history và model sẽ thấy cả hai.
	body := "<mode_policy>\n" + strings.Join(lines, "\n\n") + "\n\n" + promptContextSupersedesNote + "\n</mode_policy>"
	return newGatedPromptContext(conversation, promptContextSourceModePolicy, body)
}

// newChecklistStartupPromptContext bù khoảng trống mà todoTrackingReminderText để lại:
// reminder đó có gate "đã tồn tại checklist", nên turn đầu tiên của một task nhiều bước
// model không nhận được spine tiến trình nào và dễ trôi bước.
//
// Văn bản mang số thứ tự ("reminder k/N") để mỗi lần nhắc là nội dung mới (hash gate không
// chặn được nó), đồng thời countPromptContextSource chặn spam: sau N lần mà model vẫn không
// tạo checklist thì im lặng hẳn. Không thể để lặp vô hạn vì mọi block đều persist.
func newChecklistStartupPromptContext(conversation *ConversationFile, latestUserText string) *PromptContextMessage {
	if !requestLooksMultiStep(latestUserText) {
		return nil
	}
	if hasActiveChecklist(conversation) {
		return nil
	}
	emitted := countPromptContextSource(conversation, promptContextSourceChecklistStartup)
	if emitted >= maxChecklistStartupReminders {
		return nil
	}
	content := fmt.Sprintf("This request has several distinct steps but no checklist is active: call TodoWrite once with merge=false, one verifiable item per step (ids t1, t2, ... naming the file or command each step touches), then tick each as you work. Skip only if the work is genuinely a single step. (checklist reminder %d of %d)", emitted+1, maxChecklistStartupReminders)
	return newGatedPromptContext(conversation, promptContextSourceChecklistStartup, content)
}

func hasActiveChecklist(conversation *ConversationFile) bool {
	if conversation == nil {
		return false
	}
	state, err := projectConversationStructuredState(conversation)
	if err != nil {
		return false
	}
	for _, item := range state.Todos {
		switch item.GetStatus() {
		case agentv1.TodoStatus_TODO_STATUS_COMPLETED, agentv1.TodoStatus_TODO_STATUS_CANCELLED:
			continue
		default:
			return true
		}
	}
	return false
}

// multiStepRequestMarkers là các chỉ báo tường thuật nhiều bước, có chủ đích hẹp để
// không đẩy model tạo checklist cho request một bước (đúng tinh thần anti-bloat của
// prompt agent).
var multiStepRequestMarkers = []string{
	"các bước", "từng bước", "nhiều bước", "kế hoạch", "lập kế hoạch", "quy trình",
	"checklist", "todo", "step by step", "step-by-step", "action plan", "workstream",
	"the following tasks", "these tasks", "first task", "then verify", "and finally",
}

// requestLooksMultiStep phát hiện request nhiều bước theo marker hoặc theo dòng liệt kê
// (đánh số 1./2.) hoặc gạch đầu dòng.
//
// Có hai khoá chống dương tính giả, vì một reminder sai sẽ persist vĩnh viễn:
//   - câu phủ định ("don't make a todo list", "không cần kế hoạch") từng khớp marker thẳng
//     => model bị nhắc tạo checklist trái ý user; gặp phủ định thì chỉ tin danh sách.
//   - ngưỡng dòng liệt kê nâng từ 2 lên 3: 1-2 gạch đầu dòng thường chỉ là ý phụ trong một
//     request một bước.
func requestLooksMultiStep(text string) bool {
	trimmed := strings.TrimSpace(text)
	if trimmed == "" {
		return false
	}
	lowered := strings.ToLower(trimmed)
	listLines := countedListLines(trimmed)
	for _, cue := range multiStepNegationMarkers {
		if strings.Contains(lowered, cue) {
			return listLines >= multiStepListLineThreshold
		}
	}
	for _, marker := range multiStepRequestMarkers {
		if strings.Contains(lowered, marker) {
			return true
		}
	}
	return listLines >= multiStepListLineThreshold
}

const multiStepListLineThreshold = 3

// multiStepNegationMarkers là các tín hiệu user vừa yêu cầu vừa phủ nhận việc lập danh sách.
var multiStepNegationMarkers = []string{
	"don't", "do not", "no need", "without", "skip",
	"không cần", "khỏi", "đừng", "không phải", "chứ đừng",
}

// countedListLines đếm số dòng bắt đầu bằng "1." / "2)" / "- " / "* " mà không dùng regexp.
func countedListLines(text string) int {
	count := 0
	for _, line := range strings.Split(text, "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" {
			continue
		}
		if strings.HasPrefix(trimmed, "- ") || strings.HasPrefix(trimmed, "* ") {
			count++
			continue
		}
		digits := 0
		for digits < len(trimmed) && trimmed[digits] >= '0' && trimmed[digits] <= '9' {
			digits++
		}
		if digits > 0 && digits < len(trimmed) && (trimmed[digits] == '.' || trimmed[digits] == ')') {
			count++
		}
	}
	return count
}

// responseLanguageReminderText sinh chỉ dẫn ngôn ngữ cho model, qua kênh gate theo hash.
//
// Hai chế độ:
//   - Khoá cứng (pinnedLanguage != ""): phát câu "Always respond in <Lang> regardless of the
//     language of the user's request". Bỏ hẳn đoán input, nên chat tiếng Anh vẫn trả lời
//     tiếng Việt. Đây là đường người dùng chọn trong Settings.
//   - Auto (pinnedLanguage == ""): phản chiếu ngôn ngữ của request như hành vi cũ.
//
// Bản cũ không bị xoá khỏi history khi phát bản mới, nên câu dẫn phải tự scoped và nói rõ
// bản nào thắng (promptContextSupersedesNote); nếu không model đọc hai chỉ dẫn trái nhau.
func responseLanguageReminderText(conversation *ConversationFile, latestUserText string, pinnedLanguage string) *PromptContextMessage {
	if pinned := strings.TrimSpace(pinnedLanguage); pinned != "" {
		return newGatedPromptContext(conversation, promptContextSourceResponseLanguage,
			"Always respond in "+pinned+", regardless of the language of the user's request. This applies to the final answer, plan text and todo item content, and it overrides any earlier language-matching reminder in this conversation. Code, identifiers, commands and file paths stay in their original form. "+promptContextSupersedesNote)
	}
	language := detectRequestLanguage(latestUserText)
	if language == "" {
		return nil
	}
	return newGatedPromptContext(conversation, promptContextSourceResponseLanguage,
		"From this turn onward, match the language of the user's requests ("+language+") in the final answer, plan text and todo item content, unless the user or a project rule sets another response language. Code, identifiers, commands and file paths stay in their original form. "+promptContextSupersedesNote)
}

// detectRequestLanguage chỉ gán nhãn khi tín hiệu đủ chắc; mọi trường hợp mơ hồ trả "" để
// KHÔNG áp ràng buộc nào. Nhãn sai tệ hơn không có nhãn: block sẽ persist và model đọc lại
// chỉ dẫn ngôn ngữ sai ở mọi turn sau.
//
// Tiếng Việt đòi ít nhất một ký tự chỉ có trong tiếng Việt (Latin Extended Additional
// U+1EA0–U+1EF8, Ă/ă, Đ/đ, Ơ/ơ, Ư/ư). Nguyên âm có dấu ở Latin-1 (à é õ ñ ü ç ...) không đủ,
// vì chúng thuộc Pháp/Tây Ban Nha/Bồ Đào Nha/Đức: bản cũ coi chúng là "tầng yếu" và gán nhầm
// "Vietnamese" cho câu tiếng Tây Ban Nha (đã đo bằng probe). Chiều ngược lại, tiếng Việt gõ
// không dấu sẽ ra "English" — chấp nhận được vì câu không dấu vốn mơ hồ với cả người đọc.
func detectRequestLanguage(text string) string {
	trimmed := strings.TrimSpace(text)
	if len([]rune(trimmed)) < 12 {
		return ""
	}
	strong, latin, accented := 0, 0, 0
	for _, value := range trimmed {
		switch {
		case isVietnameseStrongRune(value):
			strong++
		case isAccentedLatinRune(value):
			accented++
		case value >= 'a' && value <= 'z', value >= 'A' && value <= 'Z':
			latin++
		}
	}
	if strong >= 1 {
		return "Vietnamese"
	}
	// Tầng 2: câu tiếng Việt chỉ dùng nguyên âm Latin-1 (vui lòng giúp tôi nhé, không được đâu)
	// không có ký tự strong nào. Bắt thêm khi có >= 2 nguyên âm có dấu VÀ một từ khóa mà
	// Pháp/Tây Ban Nha/Bồ Đào Nha không dùng. Đây là cách rẻ để không mất trắng tín hiệu tiếng
	// Việt, thay vì quay lại đếm nguyên âm (nguyên nhân gán nhầm tiếng Tây Ban Nha).
	if accented >= 2 && containsVietnameseCue(trimmed) {
		return "Vietnamese"
	}
	if latin >= 12 && accented == 0 {
		return "English"
	}
	return ""
}

// vietnameseCueWords là các từ mang dấu thanh tiếng Việt mà các ngôn ngữ Latin có dấu khác
// không tạo ra được. Có chủ đích ngắn: mỗi từ phải sai chính tả rõ ràng nếu xuất hiện trong
// câu tiếng Pháp/Tây Ban Nha/Bồ Đào Nha.
var vietnameseCueWords = []string{
	"không", "và", "nhé", "này", "giúp", "vui lòng", "bạn", "mình", "đâu", "hả", "quá", "rồi",
}

func containsVietnameseCue(text string) bool {
	lowered := strings.ToLower(text)
	for _, cue := range vietnameseCueWords {
		// Từ ngắn phải khớp nguyên từ để "va"/"la" trong tiếng Tây Ban Nha không dính.
		if len(cue) <= 3 {
			if strings.Contains(" "+lowered+" ", " "+cue+" ") {
				return true
			}
			continue
		}
		if strings.Contains(lowered, cue) {
			return true
		}
	}
	return false
}

func isVietnameseStrongRune(value rune) bool {
	switch {
	case value >= 0x1EA0 && value <= 0x1EF8:
		return true
	case value == 0x0102 || value == 0x0103: // Ă ă
		return true
	case value == 0x0110 || value == 0x0111: // Đ đ
		return true
	case value >= 0x01A0 && value <= 0x01B0: // Ơ ơ Ư ư
		return true
	default:
		return false
	}
}

// isAccentedLatinRune nhận mọi chữ cái Latin có dấu mà không phải chữ ký riêng của tiếng
// Việt. Nó KHÔNG dùng để đo tiếng Việt (không đỡ được gì trong việc phân biệt Pháp/Tây Ban
// Nha/Bồ Đào Nha), mà chỉ dùng để CHẶN nhãn "English": còn sót dấu trong text là chưa đủ căn
// cứ bắt model trả lời tiếng Anh. Dùng khoảng code thay vì bảng ký tự liệt kê để không hỏng
// khi gặp ngôn ngữ khác.
func isAccentedLatinRune(value rune) bool {
	if value >= 0x00C0 && value <= 0x024F { // Latin-1 Supplement + Latin Extended-A/B
		return true
	}
	if value >= 0x1E00 && value <= 0x1EFF { // Latin Extended Additional (phần còn lại)
		return true
	}
	return false
}

// shellStateReminderText đưa trạng thái shell vào request, thứ mà cursor-byok hoàn toàn thiếu
// (traeIDE bắn 530 ký tự terminal state mỗi turn). Chỉ đọc các entry đã đóng
// (TurnSeq < currentTurnSeq) nên nội dung bất biến trong suốt mọi provider pass của turn hiện
// tại -> không phá prefix cache.
//
// Hai quy tắc sống còn vì block này PERSIST và được replay mãi mãi:
//  1. Mỗi dòng ghi rõ turn quan sát được, để model hiểu "running" là trạng thái của turn đó
//     chứ không phải của currently.
//  2. Khi không còn shell mở nào vẫn PHẢI phát block "none open" (gate hash chỉ cho phát một
//     lần). Im lặng ở đây nghĩa là inventory cũ nói shell đã tắt vẫn còn sống trong history.
func shellStateReminderText(conversation *ConversationFile, toolNames []string) *PromptContextMessage {
	if conversation == nil || !hasToolName(toolNames, "AwaitShell") {
		return nil
	}
	states := collectClosedTurnShellStates(conversation)
	if len(states) == 0 {
		return nil
	}
	open := make([]string, 0, len(states))
	for shellID, state := range states {
		if isBackgroundShellStatusOpen(state.status) {
			open = append(open, shellID)
		}
	}
	if len(open) == 0 {
		return newGatedPromptContext(conversation, promptContextSourceShellState,
			"Shell inventory as of the last completed turn: none are open. Any shell listed by an earlier reminder in this conversation has since exited or gone stale, so do not AwaitShell an id from that list or assume a command is still running. "+promptContextSupersedesNote)
	}
	sort.Strings(open)
	lines := make([]string, 0, len(open))
	for _, shellID := range open {
		state := states[shellID]
		command := state.command
		if len([]rune(command)) > 80 {
			command = strings.TrimSpace(string([]rune(command)[:80])) + "…"
		}
		if command != "" {
			lines = append(lines, fmt.Sprintf("- shell_id=%s status=%s observed at turn %d command=%q", shellID, state.status, state.turnSeq, command))
			continue
		}
		lines = append(lines, fmt.Sprintf("- shell_id=%s status=%s observed at turn %d", shellID, state.status, state.turnSeq))
	}
	if len(lines) > shellStateReminderMaxLines {
		lines = append(lines[:shellStateReminderMaxLines], fmt.Sprintf("- (%d more shells not listed)", len(open)-shellStateReminderMaxLines))
	}
	content := "Shell inventory as of the last completed turn (each line is the state seen at that turn and may have changed since):\n" +
		strings.Join(lines, "\n") +
		"\nRead a listed shell's output with AwaitShell(shell_id=...) instead of re-running the same command, and stop or reuse it deliberately rather than leaving duplicates running. " +
		promptContextSupersedesNote
	return newGatedPromptContext(conversation, promptContextSourceShellState, content)
}

const shellStateReminderMaxLines = 6

type shellStateRecord struct {
	status  string
	command string
	turnSeq int64
}

// collectClosedTurnShellStates quét history đã đóng, lấy status shell cuối cùng theo
// shell_id. Chỉ dùng entry kind tool_result vì payload của nó mang cả arguments lẫn
// result_text -> một vòng lặp duy nhất, không cần nối tool_call.
func collectClosedTurnShellStates(conversation *ConversationFile) map[string]shellStateRecord {
	currentTurnSeq := conversation.NextTurnSeq - 1
	if currentTurnSeq <= 0 {
		return nil
	}
	states := make(map[string]shellStateRecord)
	for _, entry := range conversation.Entries {
		if entry.TurnSeq <= 0 || entry.TurnSeq >= currentTurnSeq {
			continue
		}
		if strings.TrimSpace(entry.Kind) != "tool_result" {
			continue
		}
		var payload toolResultEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			continue
		}
		if !isShellStateToolName(payload.ToolName) {
			continue
		}
		shellID, status := extractShellStatusPayload(payload.ResultText)
		if shellID == "" {
			continue
		}
		// Ghi nhận cả trạng thái đóng (completed/rejected/...) để shell đã kết thúc ở
		// entry sau không bị nhắc nhầm là còn chạy; bộ lọc open nằm ở chỗ dùng map.
		states[shellID] = shellStateRecord{
			status:  status,
			command: extractShellCommandFromArgs(payload.Arguments),
			turnSeq: entry.TurnSeq,
		}
	}
	if len(states) == 0 {
		return nil
	}
	return states
}

func isShellStateToolName(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "Shell", "AwaitShell", "ForceBackgroundShell", "WriteShellStdin":
		return true
	default:
		return false
	}
}

// isBackgroundShellStatusOpen báo shell còn sống (đối nghịch với isBackgroundShellTerminalStatus;
// "unknown" không được coi là mở để không nhắc model chờ một shell không tồn tại).
func isBackgroundShellStatusOpen(status string) bool {
	switch strings.TrimSpace(status) {
	case backgroundShellStatusRunning, backgroundShellStatusBackgrounded:
		return true
	default:
		return false
	}
}

// extractShellStatusPayload đọc shell_id + status từ JSON result của shell tool; bỏ qua
// payload không phải object.
func extractShellStatusPayload(resultText string) (string, string) {
	trimmed := strings.TrimSpace(resultText)
	if trimmed == "" || !strings.HasPrefix(trimmed, "{") {
		return "", ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return "", ""
	}
	shellID := firstNonEmpty(jsonTextValue(payload, "shell_id"), jsonTextValue(payload, "shellId"), jsonTextValue(payload, "id"))
	status := firstNonEmpty(jsonTextValue(payload, "status"), jsonTextValue(payload, "shell_status"))
	return shellID, status
}

func jsonTextValue(payload map[string]any, key string) string {
	if value, ok := payload[key].(string); ok {
		return strings.TrimSpace(value)
	}
	return ""
}

func hasToolName(toolNames []string, wanted string) bool {
	for _, toolName := range toolNames {
		if strings.EqualFold(strings.TrimSpace(toolName), strings.TrimSpace(wanted)) {
			return true
		}
	}
	return false
}

func debugModePromptReminders(conversation *ConversationFile) PromptReminders {
	initial := !hasPreviousPromptContextSource(conversation, promptContextSourceDebugModeReminder)
	content := strings.TrimSpace(renderDebugSystemReminder(promptassets.MustReadDebugSystemReminder(initial), conversation))
	if content == "" {
		return PromptReminders{}
	}
	context := newPromptContextMessage(promptContextSourceDebugModeReminder, modeladapter.Message{
		Role:    "user",
		Content: content,
	}, false)
	// Text chỉ khác giữa "turn đầu" và "các turn sau"; từ turn thứ ba trở đi nó bất biến nên
	// không được nối thêm bản nữa (538 token/bản x 8 turn = 3.766 token rác).
	if lastPromptContextContentHash(conversation, promptContextSourceDebugModeReminder) == context.ContentHash {
		return PromptReminders{}
	}
	return PromptReminders{
		PromptContexts: []PromptContextMessage{context},
	}
}

func hasPreviousPromptContextSource(conversation *ConversationFile, source string) bool {
	if conversation == nil {
		return false
	}
	needle := strings.TrimSpace(source)
	if needle == "" {
		return false
	}
	for _, entry := range conversation.Entries {
		if strings.TrimSpace(entry.Kind) != "prompt_context" {
			continue
		}
		var payload promptContextEntryPayload
		if err := json.Unmarshal(entry.Payload, &payload); err != nil {
			continue
		}
		if strings.TrimSpace(payload.Source) == needle {
			return true
		}
	}
	return false
}

func renderDebugSystemReminder(template string, conversation *ConversationFile) string {
	sessionID := firstNonEmpty(debugSessionID(conversation), "debug")
	logPath := debugLogPath(sessionID)
	serverEndpoint := debugServerEndpoint(sessionID)
	result := strings.TrimSpace(template)
	for _, replacement := range []struct {
		placeholder string
		value       string
	}{
		{placeholder: "{{DEBUG_SERVER_ENDPOINT}}", value: serverEndpoint},
		{placeholder: "{{DEBUG_LOG_PATH}}", value: logPath},
		{placeholder: "{{DEBUG_SESSION_ID}}", value: sessionID},
	} {
		result = strings.ReplaceAll(result, replacement.placeholder, replacement.value)
	}
	return result
}

func debugLogPath(sessionID string) string {
	filename := fmt.Sprintf("debug-%s.log", firstNonEmpty(strings.TrimSpace(sessionID), "debug"))
	cwd, err := os.Getwd()
	if err != nil || strings.TrimSpace(cwd) == "" {
		return filepath.Join(".cursor", filename)
	}
	return filepath.Join(cwd, ".cursor", filename)
}

func debugServerEndpoint(sessionID string) string {
	return "http://127.0.0.1:7337/ingest/" + firstNonEmpty(strings.TrimSpace(sessionID), "debug")
}

func debugSessionID(conversation *ConversationFile) string {
	if conversation == nil {
		return ""
	}
	for _, candidate := range []string{
		conversation.CurrentRequestID,
		conversation.CurrentLoopID,
		conversation.ConversationID,
	} {
		if normalized := normalizeDebugSessionID(candidate); normalized != "" {
			return normalized
		}
	}
	return ""
}

func normalizeDebugSessionID(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var builder strings.Builder
	for _, value := range trimmed {
		switch {
		case value >= 'a' && value <= 'z':
			builder.WriteRune(value)
		case value >= 'A' && value <= 'Z':
			builder.WriteRune(value)
		case value >= '0' && value <= '9':
			builder.WriteRune(value)
		case value == '-', value == '_':
			builder.WriteRune(value)
		default:
			builder.WriteRune('-')
		}
	}
	return strings.Trim(builder.String(), "-")
}

func wrapSystemReminder(content string) string {
	trimmed := strings.TrimSpace(content)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "<system_reminder>") && strings.HasSuffix(trimmed, "</system_reminder>") {
		return trimmed
	}
	return "<system_reminder>\n" + trimmed + "\n</system_reminder>"
}

func hasCurrentPlan(conversation *ConversationFile) bool {
	if conversation == nil {
		return false
	}
	state, err := projectConversationStructuredState(conversation)
	if err != nil {
		return false
	}
	return state.HasPlan || len(state.Plans) > 0
}

// todoTrackingReminderText nhắc model bám sát checklist đã tạo: biết chính xác mình đang ở
// bước nào, tick theo trình tự và chỉ mark completed khi có bằng chứng. Trả rỗng khi chưa có
// todo hoặc todo đã xong hết, để không tốn token và không nhắc dư.
func todoTrackingReminderText(conversation *ConversationFile) string {
	if conversation == nil {
		return ""
	}
	state, err := projectConversationStructuredState(conversation)
	if err != nil || len(state.Todos) == 0 {
		return ""
	}

	var pending, inProgress, completed, cancelled int
	var current, nextPending *agentv1.TodoItem
	for _, item := range state.Todos {
		switch item.GetStatus() {
		case agentv1.TodoStatus_TODO_STATUS_IN_PROGRESS:
			inProgress++
			if current == nil {
				current = item
			}
		case agentv1.TodoStatus_TODO_STATUS_COMPLETED:
			completed++
		case agentv1.TodoStatus_TODO_STATUS_CANCELLED:
			cancelled++
		default:
			pending++
			if nextPending == nil {
				nextPending = item
			}
		}
	}
	if inProgress+pending == 0 {
		return ""
	}

	summary := fmt.Sprintf("Active checklist: %d steps, %d completed, %d in_progress, %d pending",
		len(state.Todos), completed, inProgress, pending)
	if cancelled > 0 {
		summary += fmt.Sprintf(", %d cancelled", cancelled)
	}
	lines := []string{summary + ". Work it one step at a time."}

	step := current
	verb := "in_progress"
	if step == nil {
		step = nextPending
		verb = "pending"
	}
	if step != nil {
		lines = append(lines, fmt.Sprintf("Current step (%s): %s — %s",
			verb, todoReminderInlineID(step), truncateReminderText(step.GetContent(), 160)))
	}
	lines = append(lines, "Address that step now. Call TodoWrite with merge=true and only {id, status: \"in_progress\"} when you start it, then {id, status: \"completed\"} immediately after you verified it with evidence (a passing command, an inspected diff, or a read of the changed line). Do not mark a step completed on assumption, do not move to a later step while the current one is unverified, and do not resend the whole list for a status tick. When the checklist is finished, report the result against it instead of leaving steps pending.")
	lines = append(lines, "If this checklist belongs to an earlier request and no longer matches what the user is asking now, do not force it to the end: mark the obsolete steps cancelled with merge=true, then start the new checklist (CreatePlan for a plan, or TodoWrite with merge=false once nothing is active). merge=true always keeps the items it does not mention, so it is never the way to switch to a new task.")
	return strings.Join(lines, "\n\n")
}

func todoReminderInlineID(item *agentv1.TodoItem) string {
	if item == nil {
		return "?"
	}
	if id := strings.TrimSpace(item.GetId()); id != "" {
		return id
	}
	return "?"
}

func truncateReminderText(value string, limit int) string {
	trimmed := strings.Join(strings.Fields(strings.TrimSpace(value)), " ")
	if limit <= 0 {
		return trimmed
	}
	runes := []rune(trimmed)
	if len(runes) <= limit {
		return trimmed
	}
	// Cắt theo rune để không bẻ gãy UTF-8 (nội dung todo có dấu).
	return strings.TrimSpace(string(runes[:limit])) + "…"
}

type editReminderCandidate struct {
	ToolCallID  string
	Path        string
	SourceField string
}

type replayEditSuccess struct {
	Success *struct {
		Path                      string `json:"path"`
		AfterFullFileContent      string `json:"afterFullFileContent"`
		AfterFullFileContentSnake string `json:"after_full_file_content"`
		DiffString                string `json:"diffString"`
		DiffStringSnake           string `json:"diff_string"`
	} `json:"success"`
}

func extractLatestSuccessfulEditReminder(messages []modeladapter.Message) (editReminderCandidate, bool) {
	if len(messages) == 0 {
		return editReminderCandidate{}, false
	}
	toolPaths := collectReplayEditToolPaths(messages)
	for reverseOffset := range len(messages) {
		message := messages[len(messages)-1-reverseOffset]
		if strings.TrimSpace(message.Role) != "tool" {
			continue
		}
		toolName := strings.TrimSpace(message.Name)
		if !isEditReminderToolName(toolName) {
			continue
		}
		toolCallID := strings.TrimSpace(message.ToolCallID)
		if toolCallID == "" {
			continue
		}
		var result replayEditSuccess
		if err := json.Unmarshal([]byte(message.Content), &result); err != nil || result.Success == nil {
			continue
		}
		path := strings.TrimSpace(result.Success.Path)
		if path == "" {
			path = toolPaths[toolCallID]
		}
		if path == "" {
			continue
		}
		sourceField := editReminderSourceField(result)
		if sourceField == "" {
			continue
		}
		return editReminderCandidate{
			ToolCallID:  toolCallID,
			Path:        path,
			SourceField: sourceField,
		}, true
	}
	return editReminderCandidate{}, false
}

func editReminderSourceField(result replayEditSuccess) string {
	if result.Success == nil {
		return ""
	}
	diffString := strings.TrimSpace(firstNonEmpty(result.Success.DiffStringSnake, result.Success.DiffString))
	if diffString != "" && !looksLikeProjectedReplayTruncation(diffString) {
		return "`success.diff_string`"
	}
	afterContent := strings.TrimSpace(firstNonEmpty(result.Success.AfterFullFileContentSnake, result.Success.AfterFullFileContent))
	if afterContent != "" && !looksLikeProjectedReplayTruncation(afterContent) {
		return "`success.after_full_file_content`"
	}
	return ""
}

func looksLikeProjectedReplayTruncation(value string) bool {
	trimmed := strings.TrimSpace(value)
	return strings.Contains(trimmed, "[truncated:") || strings.Contains(trimmed, "[tool result replay truncated:")
}

func collectReplayEditToolPaths(messages []modeladapter.Message) map[string]string {
	paths := make(map[string]string)
	for _, message := range messages {
		if strings.TrimSpace(message.Role) != "assistant" || len(message.ToolCalls) == 0 {
			continue
		}
		for _, toolCall := range message.ToolCalls {
			toolName := strings.TrimSpace(toolCall.Function.Name)
			if !isEditReminderToolName(toolName) {
				continue
			}
			toolCallID := strings.TrimSpace(toolCall.ID)
			if toolCallID == "" {
				continue
			}
			if path := extractPathFromToolArguments(toolCall.Function.Arguments); path != "" {
				paths[toolCallID] = path
			}
		}
	}
	return paths
}

func isEditReminderToolName(toolName string) bool {
	switch strings.TrimSpace(toolName) {
	case "Write", "PatchEdit", "PatchEditLines", "PatchEditSpan":
		return true
	default:
		return false
	}
}

func extractPathFromToolArguments(arguments string) string {
	trimmed := strings.TrimSpace(arguments)
	if trimmed == "" || trimmed == "{}" || trimmed == "null" {
		return ""
	}
	var payload map[string]any
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return ""
	}
	for _, key := range []string{"path", "file_path"} {
		if value, ok := payload[key].(string); ok && strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}
