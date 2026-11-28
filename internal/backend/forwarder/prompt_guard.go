package forwarder

import (
	"fmt"
	"sort"
	"strings"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"cursor/gen/agentv1"
)

const (
	promptGuardUserTextChars         = 32000
	promptGuardUserRichTextChars     = 32000
	promptGuardSubagentReminderChars = 12000
	// Ngân sách cho DỮ LIỆU NHIỆM VỤ (file user attach, cursor command được invoke) phải lớn
	// hơn nhiều so với catalog: trần cũ 16000/12000 cắt đúng file đang refactor
	// (39.759 -> 16.000 ký tự) và cắt spec lệnh /refactor giữa câu, nên model chỉ còn nước
	// lập kế hoạch thay vì sửa code. traeIDE không cắt gì (0 marker truncation).
	promptGuardSelectedFileChars        = 48000
	promptGuardSelectedFilesTotalChars  = 120000
	promptGuardSelectedFilesMaxCount    = 12
	promptGuardCursorCommandNameChars   = 256
	promptGuardCursorCommandChars       = 32000
	promptGuardCursorCommandsTotalChars = 64000
	promptGuardCursorCommandsMaxCount   = 8
	promptGuardRequestFileChars         = 48000
	promptGuardRequestFilesTotalChars   = 120000
	promptGuardRequestFilesMaxCount     = 12
	promptGuardRuleChars                = 6000
	promptGuardRulesTotalChars          = 24000
	promptGuardRulesMaxCount            = 40
	promptGuardSkillDescriptionChars    = 800
	promptGuardSkillDescriptionsTotal   = 16000
	promptGuardSkillDescriptorsMaxCount = 32
	promptGuardAgentSkillContentChars   = 6000
	promptGuardAgentSkillsMaxCount      = 16
	promptGuardRealtimeTextChars        = 12000
	promptGuardCompiledMessageChars     = 160000
	// promptGuardCompiledMessageFloorChars là sàn của trần per-message khi quy đổi từ context
	// window nhỏ. Dưới sàn thì một message không còn chứa nổi một file nhiệm vụ cộng lời nhắc,
	// tức quay lại đúng lỗi "model mù code" mà bản vá này sinh ra để sửa.
	promptGuardCompiledMessageFloorChars = 32000
)

func normalizeUserMessageForStorage(userMessage *agentv1.UserMessage) *agentv1.UserMessage {
	if userMessage == nil {
		return nil
	}
	cloned, ok := proto.Clone(userMessage).(*agentv1.UserMessage)
	if !ok || cloned == nil {
		return userMessage
	}
	cloned.Text = truncatePromptGuardText("user_message.text", cloned.GetText(), promptGuardUserTextChars)
	if richText := strings.TrimSpace(cloned.GetRichText()); richText != "" {
		cloned.RichText = stringPtr(truncatePromptGuardText("user_message.rich_text", richText, promptGuardUserRichTextChars))
	}
	if reminder := strings.TrimSpace(cloned.GetSubagentSystemReminder()); reminder != "" {
		cloned.SubagentSystemReminder = stringPtr(truncatePromptGuardText("user_message.subagent_system_reminder", reminder, promptGuardSubagentReminderChars))
	}
	cloned.SelectedContext = guardSelectedContext(cloned.GetSelectedContext())
	return cloned
}

func guardRequestContextForStorage(requestContext *agentv1.RequestContext) {
	if requestContext == nil {
		return
	}
	requestContext.Rules = guardCursorRules(requestContext.GetRules())
	requestContext.FileContents = guardStringMap(
		requestContext.GetFileContents(),
		"request_context.file_contents",
		promptGuardRequestFileChars,
		promptGuardRequestFilesTotalChars,
		promptGuardRequestFilesMaxCount,
	)
	if summary := strings.TrimSpace(requestContext.GetUserIntentSummary()); summary != "" {
		requestContext.UserIntentSummary = stringPtr(truncatePromptGuardText("request_context.user_intent_summary", summary, promptGuardRealtimeTextChars))
	}
	if hooks := strings.TrimSpace(requestContext.GetHooksAdditionalContext()); hooks != "" {
		requestContext.HooksAdditionalContext = stringPtr(truncatePromptGuardText("request_context.hooks_additional_context", hooks, promptGuardRealtimeTextChars))
	}
	if commit := strings.TrimSpace(requestContext.GetCommitAttributionMessage()); commit != "" {
		requestContext.CommitAttributionMessage = stringPtr(truncatePromptGuardText("request_context.commit_attribution_message", commit, promptGuardRealtimeTextChars))
	}
	if pr := strings.TrimSpace(requestContext.GetPrAttributionMessage()); pr != "" {
		requestContext.PrAttributionMessage = stringPtr(truncatePromptGuardText("request_context.pr_attribution_message", pr, promptGuardRealtimeTextChars))
	}
}

// guardCompiledConversationForProvider chặn kích thước từng message trước khi gửi provider.
//
// Chỉ áp trần THEO TỪNG message, không cắt theo ngân sách tổng của cả request: budget tổng buộc
// phải sửa lại message CŨ mỗi khi message mới được nối vào, tức phá vỡ prefix cache (history là
// append-only). Việc kiểm soát tổng đã có cơ chế khác lo và nó mới là chỗ đúng:
// buildCompactionPlan so estimateCompiledPromptTokens(compiled) với context window của bank và
// chạy right sau hàm này trong cùng request path.
//
// contextWindowTokens (0 = chưa biết) hạ trần per-message xuống vừa túi tiền bank: model cửa sổ
// 32K không nên nhận một message 160K ký tự chỉ vì trần chung cho phép.
func guardCompiledConversationForProvider(compiled CompiledConversation, contextWindowTokens uint32) CompiledConversation {
	limit := compiledMessageCharLimit(contextWindowTokens)
	for index := range compiled.Messages {
		message := &compiled.Messages[index]
		if strings.TrimSpace(message.Role) == "system" {
			continue
		}
		if strings.TrimSpace(message.Content) != "" {
			message.Content = truncatePromptGuardText("compiled."+firstNonEmpty(strings.TrimSpace(message.Role), "message"), message.Content, limit)
		}
		for partIndex := range message.ContentParts {
			if strings.TrimSpace(message.ContentParts[partIndex].Text) == "" {
				continue
			}
			message.ContentParts[partIndex].Text = truncatePromptGuardText("compiled.content_part", message.ContentParts[partIndex].Text, limit)
		}
	}
	return compiled
}

// compiledMessageCharLimit quy đổi cửa sổ ngữ cảnh sang trần ký tự cho MỘT message.
// Ước lượng ~4 ký tự/token cho code và text Latin; dành tối đa 40% cửa sổ cho một message để
// còn chỗ cho system prompt, tool declarations, các message khác và output. Có sàn để không
// tái tạo lỗi cũ (cắt file nhiệm vụ xuống dưới mức dùng được).
func compiledMessageCharLimit(contextWindowTokens uint32) int {
	if contextWindowTokens == 0 {
		return promptGuardCompiledMessageChars
	}
	budget := int(contextWindowTokens) * 4 * 4 / 10
	if budget > promptGuardCompiledMessageChars {
		return promptGuardCompiledMessageChars
	}
	if budget < promptGuardCompiledMessageFloorChars {
		return promptGuardCompiledMessageFloorChars
	}
	return budget
}

func guardSelectedContext(selectedContext *agentv1.SelectedContext) *agentv1.SelectedContext {
	if selectedContext == nil {
		return nil
	}
	cloned, ok := proto.Clone(selectedContext).(*agentv1.SelectedContext)
	if !ok || cloned == nil {
		return selectedContext
	}
	cloned.Files = guardSelectedFiles(cloned.GetFiles())
	cloned.CursorCommands = guardSelectedCursorCommands(cloned.GetCursorCommands())
	cloned.SelectedSkills = guardAgentSkills(cloned.GetSelectedSkills())
	cloned.ExtraContext = guardStringSlice(cloned.GetExtraContext(), "selected_context.extra_context", promptGuardRealtimeTextChars, promptGuardRealtimeTextChars, promptGuardAgentSkillsMaxCount)
	return cloned
}

func guardSelectedCursorCommands(commands []*agentv1.SelectedCursorCommand) []*agentv1.SelectedCursorCommand {
	if len(commands) == 0 {
		return nil
	}
	result := make([]*agentv1.SelectedCursorCommand, 0, minInt(len(commands), promptGuardCursorCommandsMaxCount))
	remaining := promptGuardCursorCommandsTotalChars
	for _, command := range commands {
		if command == nil || len(result) >= promptGuardCursorCommandsMaxCount {
			continue
		}
		content := strings.TrimSpace(command.GetContent())
		if content == "" {
			continue
		}
		limit := minInt(promptGuardCursorCommandChars, remaining)
		if limit <= 0 {
			break
		}
		cloned, ok := proto.Clone(command).(*agentv1.SelectedCursorCommand)
		if !ok || cloned == nil {
			continue
		}
		cloned.Name = truncatePromptGuardText("selected_context.cursor_commands.name", strings.TrimSpace(cloned.GetName()), promptGuardCursorCommandNameChars)
		cloned.Content = truncatePromptGuardText("selected_context.cursor_commands.content", content, limit)
		remaining -= promptGuardRuneCount(cloned.GetContent())
		result = append(result, cloned)
	}
	return result
}

func guardSelectedFiles(files []*agentv1.SelectedFile) []*agentv1.SelectedFile {
	if len(files) == 0 {
		return nil
	}
	result := make([]*agentv1.SelectedFile, 0, minInt(len(files), promptGuardSelectedFilesMaxCount))
	remaining := promptGuardSelectedFilesTotalChars
	for _, file := range files {
		if file == nil || len(result) >= promptGuardSelectedFilesMaxCount {
			continue
		}
		content := strings.TrimSpace(file.GetContent())
		if content == "" {
			continue
		}
		limit := minInt(promptGuardSelectedFileChars, remaining)
		if limit <= 0 {
			break
		}
		cloned, ok := proto.Clone(file).(*agentv1.SelectedFile)
		if !ok || cloned == nil {
			continue
		}
		cloned.Content = truncatePromptGuardText("selected_context.files.content", content, limit)
		remaining -= promptGuardRuneCount(cloned.GetContent())
		result = append(result, cloned)
	}
	return result
}

func guardCursorRules(rules []*agentv1.CursorRule) []*agentv1.CursorRule {
	if len(rules) == 0 {
		return nil
	}
	result := make([]*agentv1.CursorRule, 0, minInt(len(rules), promptGuardRulesMaxCount))
	remaining := promptGuardRulesTotalChars
	for _, rule := range rules {
		if rule == nil || len(result) >= promptGuardRulesMaxCount {
			continue
		}
		content := strings.TrimSpace(rule.GetContent())
		if content == "" {
			continue
		}
		limit := minInt(promptGuardRuleChars, remaining)
		if limit <= 0 {
			break
		}
		cloned, ok := proto.Clone(rule).(*agentv1.CursorRule)
		if !ok || cloned == nil {
			continue
		}
		cloned.Content = truncatePromptGuardText("request_context.rules.content", content, limit)
		remaining -= promptGuardRuneCount(cloned.GetContent())
		result = append(result, cloned)
	}
	return result
}

func guardSkillDescriptors(descriptors []*agentv1.SkillDescriptor) []*agentv1.SkillDescriptor {
	if len(descriptors) == 0 {
		return nil
	}
	result := make([]*agentv1.SkillDescriptor, 0, minInt(len(descriptors), promptGuardSkillDescriptorsMaxCount))
	remaining := promptGuardSkillDescriptionsTotal
	for _, descriptor := range descriptors {
		if descriptor == nil || len(result) >= promptGuardSkillDescriptorsMaxCount {
			continue
		}
		description := strings.TrimSpace(descriptor.GetDescription())
		if description == "" {
			continue
		}
		limit := minInt(promptGuardSkillDescriptionChars, remaining)
		if limit <= 0 {
			break
		}
		cloned, ok := proto.Clone(descriptor).(*agentv1.SkillDescriptor)
		if !ok || cloned == nil {
			continue
		}
		cloned.Description = truncatePromptGuardText("skill.description", description, limit)
		remaining -= promptGuardRuneCount(cloned.GetDescription())
		result = append(result, cloned)
	}
	return result
}

func guardAgentSkills(skills []*agentv1.AgentSkill) []*agentv1.AgentSkill {
	if len(skills) == 0 {
		return nil
	}
	result := make([]*agentv1.AgentSkill, 0, minInt(len(skills), promptGuardAgentSkillsMaxCount))
	for _, skill := range skills {
		if skill == nil || len(result) >= promptGuardAgentSkillsMaxCount {
			continue
		}
		cloned, ok := proto.Clone(skill).(*agentv1.AgentSkill)
		if !ok || cloned == nil {
			continue
		}
		if content := strings.TrimSpace(cloned.GetContent()); content != "" {
			cloned.Content = truncatePromptGuardText("agent_skill.content", content, promptGuardAgentSkillContentChars)
		}
		if description := strings.TrimSpace(cloned.GetDescription()); description != "" {
			cloned.Description = truncatePromptGuardText("agent_skill.description", description, promptGuardSkillDescriptionChars)
		}
		result = append(result, cloned)
	}
	return result
}

func guardStringMap(input map[string]string, label string, itemLimit int, totalLimit int, maxItems int) map[string]string {
	if len(input) == 0 {
		return nil
	}
	keys := make([]string, 0, len(input))
	values := make(map[string]string, len(input))
	for key, value := range input {
		trimmedKey := strings.TrimSpace(key)
		trimmedValue := strings.TrimSpace(value)
		if trimmedKey == "" || trimmedValue == "" {
			continue
		}
		if _, exists := values[trimmedKey]; exists {
			continue
		}
		keys = append(keys, trimmedKey)
		values[trimmedKey] = trimmedValue
	}
	sort.Strings(keys)
	result := make(map[string]string, minInt(len(keys), maxItems))
	remaining := totalLimit
	for _, key := range keys {
		if len(result) >= maxItems {
			break
		}
		content := values[key]
		if content == "" {
			continue
		}
		limit := minInt(itemLimit, remaining)
		if limit <= 0 {
			break
		}
		result[key] = truncatePromptGuardText(label, content, limit)
		remaining -= promptGuardRuneCount(result[key])
	}
	if len(result) == 0 {
		return nil
	}
	return result
}

func guardStringSlice(input []string, label string, itemLimit int, totalLimit int, maxItems int) []string {
	if len(input) == 0 {
		return nil
	}
	result := make([]string, 0, minInt(len(input), maxItems))
	remaining := totalLimit
	for _, item := range input {
		if len(result) >= maxItems {
			break
		}
		content := strings.TrimSpace(item)
		if content == "" {
			continue
		}
		limit := minInt(itemLimit, remaining)
		if limit <= 0 {
			break
		}
		truncated := truncatePromptGuardText(label, content, limit)
		remaining -= promptGuardRuneCount(truncated)
		result = append(result, truncated)
	}
	return result
}

// promptGuardTruncationHints biến thông báo cắt từ "mô tả kỹ thuật" thành chỉ dẫn hành vi:
// block dữ liệu nhiệm vụ bị cắt thì model phải đọc lại nguồn gốc, không được suy đoán phần
// thiếu (snapshot cho thấy model đã tự tin lập kế hoạch trên một spec bị cắt giữa câu).
var promptGuardTruncationHints = map[string]string{
	"request_context.file_contents":            "The file body above is partial: read the full path with the Read tool before editing it, and never infer the omitted middle.",
	"selected_context.files.content":           "The attached file body above is partial: read the full path with the Read tool before editing it, and never infer the omitted middle.",
	"selected_context.cursor_commands.content": "The invoked command/workflow body above is partial: re-read the command file for the missing steps instead of inventing them.",
	"agent_skill.content":                      "The skill body above is partial: read the SKILL.md path again for the missing steps instead of inventing them.",
	"request_context.rules.content":            "The rule body above is partial; ask the user or read the rule file if a needed constraint is missing.",
	// Message đã compile là bản tổng hợp cả history lẫn request context của turn. Không có hint
	// thì model nhận một block cụt im lặng và điền chỗ trống bằng suy đoán (đã xảy ra trong
	// snapshot: model tự tin lập kế hoạch trên một spec bị cắt giữa câu).
	"compiled.content_part": "Part of this message was trimmed to fit the context budget, so the middle of the material above is missing. Re-read the relevant file or tool output before relying on it, and never infer the omitted part.",
	"compiled.user":         "Part of this message was trimmed to fit the context budget. If a needed detail is missing, re-read the source (file, tool output, or command) instead of guessing.",
	"compiled.tool":         "This tool result was trimmed to fit the context budget; the omitted middle is not evidence. Re-run the narrowest read that recovers the missing part before acting on it.",
}

// truncatePromptGuardText cắt text xuống <= limit rune, ưu tiên 2/3 đầu + 1/3 cuối và bám
// ranh giới dòng để không cắt nát một statement hay một heading markdown giữa câu.
func truncatePromptGuardText(label string, text string, limit int) string {
	if limit <= 0 {
		return ""
	}
	if promptGuardRuneCount(text) <= limit {
		return text
	}
	runes := []rune(text)
	notice := promptGuardTruncationNotice(strings.TrimSpace(label), limit, len(runes))
	keep := limit - len([]rune(notice))
	if keep <= 0 {
		return string(runes[:limit])
	}
	headBudget := keep * 2 / 3
	tailBudget := keep - headBudget
	if tailBudget <= 0 {
		return snapTruncationHead(string(runes[:headBudget])) + notice
	}
	head := snapTruncationHead(string(runes[:headBudget]))
	tail := snapTruncationTail(string(runes[len(runes)-tailBudget:]))
	return head + notice + tail
}

func promptGuardTruncationNotice(label string, limit int, originalRunes int) string {
	notice := fmt.Sprintf("\n\n[truncated: %s exceeded %d chars; kept head and tail from %d chars]", label, limit, originalRunes)
	if hint := strings.TrimSpace(promptGuardTruncationHints[label]); hint != "" {
		notice += "\n" + hint
	}
	return notice + "\n\n"
}

// snapTruncationHead thu gọn đoạn đầu về cuối dòng nguyên vẹn gần nhất.
func snapTruncationHead(segment string) string {
	if index := strings.LastIndex(segment, "\n"); index > 0 {
		return segment[:index]
	}
	return segment
}

// snapTruncationTail đẩy đoạn cắt xuống đầu dòng nguyên vẹn gần nhất.
func snapTruncationTail(segment string) string {
	if index := strings.Index(segment, "\n"); index >= 0 && index < len(segment)-1 {
		return segment[index+1:]
	}
	return segment
}

func promptGuardRuneCount(text string) int {
	return utf8.RuneCountInString(text)
}

func minInt(a int, b int) int {
	if a < b {
		return a
	}
	return b
}
