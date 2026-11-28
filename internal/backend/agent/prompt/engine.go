// engine.go 实现 MVP 阶段的 prompt 编译器与工具过滤逻辑。
package promptengine

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/proto"

	"cursor/gen/agentv1"
	runtimecore "cursor/internal/backend/agent/core"
	promptassets "cursor/prompt"
)

const todoSectionReminderMessage = "<system_reminder>\nYou are currently under the todo section, be sure to track tasks and do not forget to update.\n</system_reminder>"

type cachedBaselineToolsEntry struct {
	tools           []json.RawMessage
	toolNames       []string
	hiddenToolNames []string
}

var (
	cachedBaselineTools    = make(map[promptassets.Mode]cachedBaselineToolsEntry)
	cachedSanitizedPrompts = make(map[promptassets.Mode]string)
)

func init() {
	for _, mode := range []promptassets.Mode{
		promptassets.ModeAsk,
		promptassets.ModePlan,
		promptassets.ModeAgent,
		promptassets.ModeDebug,
		promptassets.ModeMultitask,
		promptassets.ModeSubagent,
	} {
		rawTools, err := promptassets.ReadTools(mode)
		if err == nil {
			var items []json.RawMessage
			if err := json.Unmarshal(rawTools, &items); err == nil {
				filtered := make([]json.RawMessage, 0, len(items))
				names := make([]string, 0, len(items))
				for _, item := range items {
					name, err := extractToolName(item)
					if err == nil {
						filtered = append(filtered, item)
						names = append(names, name)
					}
				}
				cachedBaselineTools[mode] = cachedBaselineToolsEntry{
					tools:           filtered,
					toolNames:       names,
					hiddenToolNames: nil,
				}
			}
		}

		promptText, err := promptassets.ReadPrompt(mode)
		if err == nil {
			lines := strings.Split(promptText, "\n")
			filtered := make([]string, 0, len(lines))
			for _, line := range lines {
				trimmed := strings.TrimSpace(line)
				switch trimmed {
				case "# 通用系统提示词", "# 模式静态补充", "---":
					continue
				default:
					filtered = append(filtered, line)
				}
			}
			cachedSanitizedPrompts[mode] = strings.TrimSpace(strings.Join(filtered, "\n"))
		}
	}
}

// Message 表示内部统一的模型消息结构。
type Message struct {
	// Role 表示消息角色，例如 system、user、assistant。
	Role string `json:"role"`
	// Content 表示消息文本内容。
	Content string `json:"content"`
	// ContentParts 表示消息中的结构化内容块，例如文本或图片。
	ContentParts []ContentPart `json:"content_parts,omitempty"`
	// ReasoningContent 表示推理内容（用于支持 reasoning 的模型）。
	ReasoningContent string `json:"reasoning_content,omitempty"`
	// ReasoningSignature 表示 provider 对推理内容签发的签名。
	ReasoningSignature string `json:"reasoning_signature,omitempty"`
	// ReasoningSignatureSource 表示 reasoning signature 的 provider 语义来源。
	ReasoningSignatureSource string `json:"reasoning_signature_source,omitempty"`
	// OpenAIResponsesReasoningID 保存 Responses reasoning output item 的原始 id。
	OpenAIResponsesReasoningID string `json:"openai_responses_reasoning_id,omitempty"`
	// OpenAIResponsesReasoningStatus 保存 Responses reasoning output item 的原始 status。
	OpenAIResponsesReasoningStatus string `json:"openai_responses_reasoning_status,omitempty"`
	// OpenAIResponsesReasoningSummary 保存 Responses reasoning output item 的原始 summary。
	OpenAIResponsesReasoningSummary json.RawMessage `json:"openai_responses_reasoning_summary,omitempty"`
	// ToolCalls 表示 assistant 消息中的函数调用。
	ToolCalls []ToolCallDescriptor `json:"tool_calls,omitempty"`
	// ToolCallID 表示 tool role 关联的调用 id。
	ToolCallID string `json:"tool_call_id,omitempty"`
	// Name 表示 tool role 工具名。
	Name string `json:"name,omitempty"`
}

type ToolCallDescriptor struct {
	ID                    string                `json:"id"`
	Index                 int                   `json:"index,omitempty"`
	Type                  string                `json:"type"`
	Function              ToolCallFunctionShape `json:"function"`
	OpenAIResponsesID     string                `json:"openai_responses_id,omitempty"`
	OpenAIResponsesCallID string                `json:"openai_responses_call_id,omitempty"`
	OpenAIResponsesStatus string                `json:"openai_responses_status,omitempty"`
}

type ToolCallFunctionShape struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

// CompileInput 描述一次 prompt 编译所需的最小输入。
type CompileInput struct {
	// Mode 表示当前运行模式。
	Mode agentv1.AgentMode
	// RequestedModelName 表示当前请求实际使用的模型名称。
	RequestedModelName string
	// ConversationState 表示当前会话结构化状态。
	ConversationState *agentv1.ConversationStateStructure
	// RequestContext 表示本轮用户动作携带的 request_context。
	RequestContext *agentv1.RequestContext
	// PendingAssistantOutputs 表示尚未收口的 assistant 输出记录。
	PendingAssistantOutputs []string
	// HistoryTurns 保存当前回合历史文本摘要。
	HistoryTurns []string
	// LatestExternalResults 保存最近一次外部桥结果。
	LatestExternalResults []runtimecore.ExternalResultSummary
	// CustomSystemPrompt 表示当前请求附带的自定义系统提示词。
	CustomSystemPrompt string
	// CurrentUserMessageText 表示当前动作携带的用户文本。
	CurrentUserMessageText string
}

// CompiledPrompt 表示编译完成的一次模型输入。
type CompiledPrompt struct {
	// Mode 表示编译结果对应的运行模式。
	Mode agentv1.AgentMode
	// Messages 表示按顺序排列的模型消息列表。
	Messages []Message
	// Tools 表示过滤后的原始工具 JSON 列表。
	Tools []json.RawMessage
	// RequestKnobs 表示模型调用的额外参数。
	RequestKnobs map[string]any
	// CompileSummary 保存本轮编译摘要，便于调试与恢复。
	CompileSummary string
}

// PromptEngine 定义运行时依赖的 prompt 编译接口。
type PromptEngine interface {
	// Compile 根据输入编译一轮模型请求。
	Compile(input CompileInput) (CompiledPrompt, error)
}

// Engine 实现当前 MVP 阶段的 prompt 编译器。
type Engine struct {
}

// NewEngine 创建一个 prompt 编译器实例。
func NewEngine() *Engine {
	return &Engine{}
}

// Compile 编译一轮模式化 prompt。
func (engine *Engine) Compile(input CompileInput) (CompiledPrompt, error) {
	assetMode, err := mapPromptMode(input.Mode)
	if err != nil {
		return CompiledPrompt{}, err
	}

	var (
		tools           []json.RawMessage
		toolNames       []string
		hiddenToolNames []string
	)
	if cached, ok := cachedBaselineTools[assetMode]; ok {
		tools = cached.tools
		toolNames = cached.toolNames
		hiddenToolNames = cached.hiddenToolNames
	} else {
		rawTools, err := promptassets.ReadTools(assetMode)
		if err != nil {
			return CompiledPrompt{}, err
		}
		tools, toolNames, hiddenToolNames, err = decodeToolsFromBaseline(rawTools)
		if err != nil {
			return CompiledPrompt{}, err
		}
	}

	messages := make([]Message, 0, 8)
	var systemPrompt string
	if cached, ok := cachedSanitizedPrompts[assetMode]; ok {
		systemPrompt = promptassets.RenderPromptTemplate(cached, input.RequestedModelName)
	} else {
		promptText, err := promptassets.ReadPrompt(assetMode)
		if err != nil {
			return CompiledPrompt{}, err
		}
		systemPrompt = sanitizePromptAsset(promptText, input.RequestedModelName)
	}
	if strings.TrimSpace(systemPrompt) != "" {
		if strings.TrimSpace(input.CustomSystemPrompt) != "" {
			systemPrompt = systemPrompt + "\n\n" + strings.TrimSpace(input.CustomSystemPrompt)
		}
		messages = append(messages, Message{
			Role:    "system",
			Content: systemPrompt,
		})
	}

	messages = append(messages, buildMessagesFromCommittedTurns(input.ConversationState)...)
	messages = append(messages, buildMessagesFromStructuredState(input.ConversationState)...)
	if strings.TrimSpace(input.CurrentUserMessageText) != "" {
		InvalidateAgentRulesCache()
	}
	messages = append(messages, buildMessagesFromRequestContext(input.RequestContext)...)

	if text := strings.TrimSpace(input.CurrentUserMessageText); text != "" {
		userContent := fmt.Sprintf("<user_query>\n%s\n</user_query>", text)
		if skillName, skillPath := detectInvokedSkill(text, input.RequestContext); skillName != "" {
			// In đường dẫn thô trong ngoặc kép thay vì %q: %q escape mọi dấu \ thành \\, và từ khi
			// catalog gom theo root thì dòng này là nguồn duy nhất model đọc để tìm file skill.
			userContent += fmt.Sprintf("\n\n<system_reminder>\nThe user explicitly invoked slash command /%s.\nYou MUST declare at the beginning of your response: ⚡ Using skill: %s\nYou MUST immediately call the Read tool on \"%s\" as your very first tool call to inspect and follow the skill instructions before taking any other action.\n</system_reminder>", skillName, skillName, skillPath)
		}
		messages = append(messages, Message{
			Role:    "user",
			Content: formatMessageText(userContent),
		})
	}
	messages = append(messages, buildMessagesFromPendingAssistantOutputs(input.PendingAssistantOutputs)...)

	if len(input.PendingAssistantOutputs) == 0 {
		for _, result := range input.LatestExternalResults {
			payload := strings.TrimSpace(result.Payload)
			if payload == "" {
				continue
			}
			messages = append(messages, Message{
				Role:    "assistant",
				Content: formatMessageText(fmt.Sprintf("<tool_result source=%q tool=%q>\n%s\n</tool_result>", strings.TrimSpace(result.Source), strings.TrimSpace(result.ToolName), payload)),
			})
		}
	}

	messages = pruneHistoricalShellOutputs(messages, 6)

	summary := fmt.Sprintf(
		"mode=%s messages=%d tools=%d hidden_tools=%d tool_names=%s committed_turns=%d pending=%d external_results=%d",
		input.Mode.String(),
		len(messages),
		len(tools),
		len(hiddenToolNames),
		strings.Join(toolNames, ","),
		countCommittedTurns(input.ConversationState),
		len(input.PendingAssistantOutputs),
		len(input.LatestExternalResults),
	)

	return CompiledPrompt{
		Mode:     input.Mode,
		Messages: messages,
		Tools:    tools,
		RequestKnobs: map[string]any{
			"stream":     true,
			"max_tokens": 65536,
		},
		CompileSummary: summary,
	}, nil
}

// countCommittedTurns 统计当前会话状态中的已提交 turn 数。
func countCommittedTurns(state *agentv1.ConversationStateStructure) int {
	if state == nil {
		return 0
	}
	return len(state.GetTurns())
}

// buildMessagesFromStructuredState 把 summary / plan / todos 编译成下一轮模型可消费的消息。
func buildMessagesFromStructuredState(state *agentv1.ConversationStateStructure) []Message {
	if state == nil {
		return nil
	}

	messages := make([]Message, 0, 4)
	if summary, ok := decodeSummaryForPrompt(state); ok {
		messages = append(messages, Message{
			Role:    "user",
			Content: fmt.Sprintf("<conversation_summary>\n%s\n</conversation_summary>", summary),
		})
	}
	if plan, ok := decodePlanForPrompt(state); ok {
		messages = append(messages, Message{
			Role:    "user",
			Content: fmt.Sprintf("<current_plan>\n%s\n</current_plan>", plan),
		})
	}
	if todos, ok := decodeTodosForPrompt(state); ok {
		messages = append(messages, Message{
			Role:    "user",
			Content: fmt.Sprintf("<todo_list>\n%s\n</todo_list>", todos),
		})
	}
	return messages
}

// buildMessagesFromRequestContext 把 request_context 中的用户环境信息编译成上游可消费消息。
func buildMessagesFromRequestContext(requestContext *agentv1.RequestContext) []Message {
	return buildMessagesFromRequestContextDeduplicated(requestContext, nil)
}

// BuildRequestContextReplayMessages 导出 request_context 的精简回放形状，供其他链路复用。
func BuildRequestContextReplayMessages(requestContext *agentv1.RequestContext) []Message {
	return buildMessagesFromRequestContext(requestContext)
}

// BuildRequestContextReplayMessagesDeduplicated 导出 request_context 的回放形状，
// 并自动跳过在同一个会话中前面 turn 已完整回放过的重复静态 rules/user_info/skills 内容。
func BuildRequestContextReplayMessagesDeduplicated(requestContext *agentv1.RequestContext, lastEmittedStatic *string) []Message {
	return buildMessagesFromRequestContextDeduplicated(requestContext, lastEmittedStatic)
}

func buildMessagesFromRequestContextDeduplicated(requestContext *agentv1.RequestContext, lastEmittedStatic *string) []Message {
	if requestContext == nil {
		return nil
	}

	mergeLocalSkills(requestContext)
	mergeLocalSubagents(requestContext)
	mergeLocalAgentRules(requestContext)
	hydrateLocalMCPDescriptors(requestContext)

	staticSections := buildRequestContextStaticSections(requestContext)
	coreSections, catalogSections := partitionRequestContextStaticSections(staticSections)
	staticContent := strings.TrimSpace(strings.Join(staticSections, "\n\n"))
	realtimeSections := buildRequestContextRealtimeSections(requestContext)

	// Thứ tự block: danh tính + rules -> dữ liệu nhiệm vụ của turn -> catalog năng lực.
	// Trước đây catalog (<agent_skills> ~26K, <subagents> ~10K, <mcp_file_system> ~12K) nằm
	// TRƯỚC <current_file_contents>, chèn ~50K "material tham chiếu" giữa ràng buộc và dữ liệu
	// thật, làm loãng attention đúng chỗ model cần nhìn code. Dedup key vẫn tính trên TOÀN BỘ
	// block static để hành vi "turn sau chỉ phát realtime" giữ nguyên -> prefix cache không đổi.
	sections := make([]string, 0, len(staticSections)+len(realtimeSections))
	emitStatic := staticContent != "" && (lastEmittedStatic == nil || *lastEmittedStatic != staticContent)
	if emitStatic {
		sections = append(sections, coreSections...)
	}
	sections = append(sections, realtimeSections...)
	if emitStatic {
		sections = append(sections, catalogSections...)
		if lastEmittedStatic != nil {
			*lastEmittedStatic = staticContent
		}
	}
	if len(sections) == 0 {
		return nil
	}
	return []Message{{
		Role:    "user",
		Content: strings.Join(sections, "\n\n"),
	}}
}

// requestContextCapabilitySectionTags là các block tra cứu theo yêu cầu (catalog), không phải
// ràng buộc hay dữ liệu nhiệm vụ -> được đẩy xuống cuối message.
var requestContextCapabilitySectionTags = []string{
	"<agent_skills>",
	"<subagents>",
	"<mcp_file_system>",
	"<mcp_meta_tools>",
}

// partitionRequestContextStaticSections tách block static thành "danh tính/ràng buộc" và
// "catalog năng lực" dựa trên tag mở đầu của từng section.
func partitionRequestContextStaticSections(sections []string) ([]string, []string) {
	core := make([]string, 0, len(sections))
	catalog := make([]string, 0, 4)
	for _, section := range sections {
		trimmed := strings.TrimSpace(section)
		if trimmed == "" {
			continue
		}
		if isCapabilityCatalogSection(trimmed) {
			catalog = append(catalog, section)
			continue
		}
		core = append(core, section)
	}
	return core, catalog
}

func isCapabilityCatalogSection(section string) bool {
	for _, tag := range requestContextCapabilitySectionTags {
		if strings.HasPrefix(section, tag) {
			return true
		}
	}
	return false
}

func buildRequestContextStaticSections(requestContext *agentv1.RequestContext) []string {
	if requestContext == nil {
		return nil
	}
	sections := make([]string, 0, 7)
	if userInfo := buildRequestContextUserInfoSection(requestContext); userInfo != "" {
		sections = append(sections, userInfo)
	}
	if transcripts := buildRequestContextAgentTranscriptsSection(requestContext); transcripts != "" {
		sections = append(sections, transcripts)
	}
	if rules := buildRequestContextRulesSection(requestContext); rules != "" {
		sections = append(sections, rules)
	}
	if skills := buildRequestContextAgentSkillsSection(requestContext); skills != "" {
		sections = append(sections, skills)
	}
	if subagents := buildRequestContextCustomSubagentsSection(requestContext); subagents != "" {
		sections = append(sections, subagents)
	}
	if mcpMeta := buildRequestContextMCPMetaToolsSection(requestContext); mcpMeta != "" {
		sections = append(sections, mcpMeta)
	} else if mcp := buildRequestContextMCPFileSystemSection(requestContext); mcp != "" {
		sections = append(sections, mcp)
	}
	return sections
}

func buildRequestContextRealtimeSections(requestContext *agentv1.RequestContext) []string {
	if requestContext == nil {
		return nil
	}
	sections := make([]string, 0, 5)
	if summary := buildRequestContextUserIntentSummarySection(requestContext); summary != "" {
		sections = append(sections, summary)
	}
	if hooks := buildRequestContextHooksAdditionalContextSection(requestContext); hooks != "" {
		sections = append(sections, hooks)
	}
	if fileContents := buildRequestContextCurrentFileContentsSection(requestContext); fileContents != "" {
		sections = append(sections, fileContents)
	}
	if commit := buildRequestContextCommitAttributionSection(requestContext); commit != "" {
		sections = append(sections, commit)
	}
	if pr := buildRequestContextPRAttributionSection(requestContext); pr != "" {
		sections = append(sections, pr)
	}
	return sections
}

// buildRequestContextUserInfoSection 构造 <user_info> 片段。
func buildRequestContextUserInfoSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || requestContext.GetEnv() == nil {
		return ""
	}

	env := requestContext.GetEnv()
	lines := make([]string, 0, 8)
	if osVersion := strings.TrimSpace(env.GetOsVersion()); osVersion != "" {
		lines = append(lines, "OS Version: "+osVersion)
	}
	if shell := strings.TrimSpace(env.GetShell()); shell != "" {
		lines = append(lines, "Shell: "+shell)
	}
	if workspacePaths := env.GetWorkspacePaths(); len(workspacePaths) > 0 {
		lines = append(lines, buildWorkspacePathsSection(workspacePaths))
	}
	isGitRepo := "Unknown"
	repositoryInfo := requestContext.GetRepositoryInfo()
	if len(repositoryInfo) > 0 {
		if repositoryInfo[0].GetIsLocal() {
			isGitRepo = "Yes"
		} else {
			isGitRepo = "No"
		}
	}
	lines = append(lines, "Is directory a git repo: "+isGitRepo)
	lines = append(lines, "Today's date: "+formatRequestContextDate())
	if terminalsFolder := strings.TrimSpace(env.GetTerminalsFolder()); terminalsFolder != "" {
		lines = append(lines, "Terminals folder: "+terminalsFolder)
	}
	if len(lines) == 0 {
		return ""
	}
	return "<user_info>\n" + strings.Join(lines, "\n\n") + "\n</user_info>"
}

// buildWorkspacePathsSection 构造工作区路径片段。
//
// 渲染规则：
//   - 单路径：`Workspace Path: <path>`，与历史格式保持一致；
//   - 多路径：`Workspace Paths:` 起行，后续每行以 `- <path>` 列出全部路径，顺序保留输入顺序。
func buildWorkspacePathsSection(workspacePaths []string) string {
	trimmedPaths := make([]string, 0, len(workspacePaths))
	for _, path := range workspacePaths {
		if path = strings.TrimSpace(path); path != "" {
			trimmedPaths = append(trimmedPaths, path)
		}
	}
	if len(trimmedPaths) == 0 {
		return ""
	}
	if len(trimmedPaths) == 1 {
		return "Workspace Path: " + trimmedPaths[0]
	}
	items := make([]string, 0, len(trimmedPaths)+1)
	items = append(items, "Workspace Paths:")
	for _, path := range trimmedPaths {
		items = append(items, "- "+path)
	}
	return strings.Join(items, "\n")
}

// buildRequestContextAgentTranscriptsSection 构造 <agent_transcripts> 片段。
func buildRequestContextAgentTranscriptsSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || requestContext.GetEnv() == nil {
		return ""
	}
	transcriptsFolder := strings.TrimSpace(requestContext.GetEnv().GetAgentTranscriptsFolder())
	if transcriptsFolder == "" {
		return ""
	}
	return strings.Join([]string{
		"<agent_transcripts>",
		fmt.Sprintf("Agent transcripts (past chats) live in %s. They have names like <uuid>.jsonl, cite them to the user as [<title for chat <=6 words>](<uuid excluding .jsonl>). NEVER cite subagent transcripts/IDs; you can only cite parent uuids. Don't discuss the folder structure.", transcriptsFolder),
		"</agent_transcripts>",
	}, "\n")
}

// buildRequestContextAgentSkillsSection 构造 <agent_skills> 片段。
func buildRequestContextAgentSkillsSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil {
		return ""
	}
	lines := []string{
		"<agent_skills>",
		"When users ask you to perform tasks, check if any of the available skills below can help complete the task more effectively. Skills provide specialized capabilities and domain knowledge. To use a skill, take its file path from the entry below - grouped entries give a directory once, so join it with the skill name and SKILL.md - then Read that file and follow the instructions within. The '⚡ Using skill: <skill_name>' declaration and the mandatory first-action read apply ONLY to explicit slash-command invocations marked by a system reminder; a topic that merely resembles a skill is not an invocation. NEVER just announce or mention a skill without actually reading and following it. Only use skills listed below.",
		"",
		`<available_skills description="Skills the agent can use. Use the Read tool with the skill file path shown by each entry to fetch full contents.">`,
	}
	type skillEntry struct {
		fullPath    string
		description string
	}
	var entries []skillEntry
	seen := make(map[string]struct{}, len(requestContext.GetAgentSkills())+len(requestContext.GetSkillOptions().GetSkillDescriptors()))
	appendSkill := func(fullPath string, description string) {
		fullPath = strings.TrimSpace(fullPath)
		description = strings.TrimSpace(description)
		if fullPath == "" || description == "" {
			return
		}
		if _, ok := seen[fullPath]; ok {
			return
		}
		seen[fullPath] = struct{}{}
		entries = append(entries, skillEntry{fullPath: fullPath, description: description})
	}
	for _, skill := range requestContext.GetAgentSkills() {
		if skill == nil {
			continue
		}
		appendSkill(skill.GetFullPath(), skill.GetDescription())
	}
	for _, descriptor := range requestContext.GetSkillOptions().GetSkillDescriptors() {
		if descriptor == nil {
			continue
		}
		appendSkill(descriptor.GetReadmeFilePath(), descriptor.GetDescription())
	}
	if len(entries) == 0 {
		return ""
	}

	// Catalog vốn already lười (chỉ đường dẫn + mô tả, không nhét nguyên SKILL.md) nhưng mỗi mục
	// lặp lại cả đường dẫn tuyệt đối: đo trên capture thật, 107 mục tốn 8.031 ký tự chỉ riêng cho
	// đường dẫn mà 104/107 nằm dưới đúng MỘT root. Gom thành <skills_root dir=...> rồi liệt kê
	// <name> thì model vẫn dựng lại đường dẫn được, bớt ~1.400 token mỗi request có block này.
	// Thêm nữa các mục cũ ngăn bằng "\n\n": estimator tính mỗi newline một token, xuống dòng đơn
	// là đủ đọc và tiết kiệm thêm ~107 token.
	lines = append(lines, `Skills grouped inside a skills_root block live at that block dir plus <name>/SKILL.md: build the path from the group directory and the skill name before calling Read.`)

	// Gom theo root theo thứ tự xuất hiện đầu tiên. Thứ tự phải tất định vì block này thuộc phần
	// static: chỉ cần đổi thứ tự là nội dung đổi và cả blob static bị phát lại.
	type skillGroup struct {
		dir     string
		entries []skillEntry
	}
	var groups []skillGroup
	groupIndex := make(map[string]int)
	var loose []skillEntry
	for _, entry := range entries {
		dir, _, ok := skillGroupParts(entry.fullPath)
		if !ok {
			loose = append(loose, entry)
			continue
		}
		if index, found := groupIndex[dir]; found {
			groups[index].entries = append(groups[index].entries, entry)
			continue
		}
		groupIndex[dir] = len(groups)
		groups = append(groups, skillGroup{dir: dir, entries: []skillEntry{entry}})
	}

	for _, group := range groups {
		lines = append(lines, fmt.Sprintf(`<skills_root dir="%s">`, escapeRuleAttr(group.dir)))
		for _, entry := range group.entries {
			lines = append(lines, fmt.Sprintf(`<agent_skill name="%s">%s</agent_skill>`,
				escapeRuleAttr(deriveSkillNameFromPath(entry.fullPath)), escapeSkillDescription(entry.description)))
		}
		lines = append(lines, "</skills_root>")
	}
	for _, entry := range loose {
		lines = append(lines, fmt.Sprintf(`<agent_skill fullPath="%s">%s</agent_skill>`,
			escapeRuleAttr(entry.fullPath), escapeSkillDescription(entry.description)))
	}

	lines = append(lines, "</available_skills>", "</agent_skills>")
	return strings.Join(lines, "\n")
}

// skillGroupParts tách "<root>" và "<name>" khỏi đường dẫn dạng <root>/<name>/SKILL.md.
// Path không theo mẫu trả ok=false để giữ nguyên fullPath đầy đủ, không bắt model đoán.
func skillGroupParts(fullPath string) (string, string, bool) {
	clean := filepath.Clean(fullPath)
	if !strings.EqualFold(filepath.Base(clean), "skill.md") {
		return "", "", false
	}
	nameDir := filepath.Dir(clean)
	dir := filepath.Dir(nameDir)
	name := filepath.Base(nameDir)
	if name == "" || name == "." || dir == nameDir {
		return "", "", false
	}
	return filepath.ToSlash(dir), name, true
}

func escapeSkillDescription(description string) string {
	// mô tả skill đọc từ frontmatter SKILL.md trong workspace: vào thân tag nên phải qua
	// neutralizeRuleTags, nếu không một file SKILL.md có dòng "</agent_skill>" thêm được mục giả
	return neutralizeRuleTags(strings.TrimSpace(strings.ReplaceAll(description, "\r", "")))
}

// deriveSkillNameFromPath 从技能文件绝对路径中推导技能名称标识符。
func deriveSkillNameFromPath(fullPath string) string {
	clean := filepath.Clean(fullPath)
	base := filepath.Base(clean)
	if strings.EqualFold(base, "skill.md") {
		return filepath.Base(filepath.Dir(clean))
	}
	ext := filepath.Ext(base)
	if ext != "" {
		return strings.TrimSuffix(base, ext)
	}
	return base
}

// detectInvokedSkill 检测用户输入是否显式调用了 Slash Command 形式的技能。
// Chỉ nhận slash command trùng CHÍNH XÁC tên skill (không strip/append prefix "ak-"):
// các command builtin của Cursor (/plan, /review, /test...) trùng tên rút gọn với
// skill ak-* sẽ không còn tự nạp skill ngoài ý muốn.
func detectInvokedSkill(userText string, requestContext *agentv1.RequestContext) (name string, path string) {
	if requestContext == nil || strings.TrimSpace(userText) == "" {
		return "", ""
	}
	text := strings.TrimSpace(userText)
	fields := strings.Fields(text)
	var candidateCommands []string
	for _, f := range fields {
		if strings.HasPrefix(f, "/") {
			cmd := strings.Trim(strings.TrimPrefix(f, "/"), ",.;:!?\"'()[]{}")
			if cmd != "" {
				candidateCommands = append(candidateCommands, strings.ToLower(cmd))
			}
		}
	}
	if len(candidateCommands) == 0 {
		return "", ""
	}

	for _, skill := range requestContext.GetAgentSkills() {
		if skill == nil {
			continue
		}
		p := strings.TrimSpace(skill.GetFullPath())
		if p == "" {
			continue
		}
		sName := deriveSkillNameFromPath(p)
		sNameLower := strings.ToLower(sName)
		for _, cmd := range candidateCommands {
			if cmd == sNameLower {
				return sName, p
			}
		}
	}
	for _, desc := range requestContext.GetSkillOptions().GetSkillDescriptors() {
		if desc == nil {
			continue
		}
		p := strings.TrimSpace(desc.GetReadmeFilePath())
		if p == "" {
			continue
		}
		sName := deriveSkillNameFromPath(p)
		sNameLower := strings.ToLower(sName)
		for _, cmd := range candidateCommands {
			if cmd == sNameLower {
				return sName, p
			}
		}
	}
	return "", ""
}

// buildRequestContextRulesSection 构造 <rules> 片段。
func buildRequestContextRulesSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || len(requestContext.GetRules()) == 0 {
		return ""
	}
	ruleLines := []string{
		"<rules>",
		"The rules section has a number of possible rules/memories/context that you should consider. In each subsection, we provide instructions about what information the subsection contains and how you should consider/follow the contents of the subsection.",
		"A rule marked status=\"deferred\" is scoped to a path prefix and its full text is left out to save context: before reading, editing, or reviewing any file inside that scope, Read the given path and follow it. Outside that scope you may ignore it.",
		"",
		`<user_rules description="These are rules set by the user that you should follow if appropriate.">`,
	}
	used := 0
	inlineCount, deferredCount := 0, 0
	for _, rule := range requestContext.GetRules() {
		if rule == nil {
			continue
		}
		content := strings.TrimSpace(rule.GetContent())
		if content == "" {
			continue
		}
		reason := ""
		switch {
		case shouldDeferScopedRule(rule):
			reason = "scoped"
		case used+len(content) > rulesInlineBudgetChars && strings.TrimSpace(rule.GetFullPath()) != "":
			// vượt ngân sách vẫn phải có đường dẫn mới defer được; rule không đường dẫn thì giữ
			// nguyên văn kể cả tốn, vì ẩn nó đi là xoá policy chứ không phải dời policy sang file
			if len(rule.GetScopedTo()) == 0 && used < rulesInlineBudgetChars {
				// rule toàn cục là policy áp dụng mọi turn: ẩn hẳn thì model mất chỉ dẫn sau dòng
				// đầu. Thôi cắt giữ phần đầu trong ngân sách còn lại và dẫn đường dẫn đầy đủ.
				reason = "truncate"
			} else {
				reason = "budget"
			}
		}
		if reason == "truncate" {
			remaining := rulesInlineBudgetChars - used
			head := neutralizeRuleTags(truncateRunes(content, remaining))
			if path := escapeRuleAttr(rule.GetFullPath()); path != "" {
				head += fmt.Sprintf("\n[Rule text truncated at %d characters. Read %s for the complete rule.]", remaining, path)
			}
			used += len(head)
			ruleLines = append(ruleLines, "<user_rule>"+head+"</user_rule>")
			inlineCount++
			continue
		}
		if reason != "" {
			ruleLines = append(ruleLines, deferredRuleEntry(rule, reason))
			deferredCount++
			continue
		}
		used += len(content)
		ruleLines = append(ruleLines, "<user_rule>"+neutralizeRuleTags(content)+"</user_rule>")
		inlineCount++
	}
	if inlineCount == 0 && deferredCount == 0 {
		return ""
	}
	ruleLines = append(ruleLines, "</user_rules>", "</rules>")
	return strings.Join(ruleLines, "\n")
}

// ruleTagNames liệt kê tag cấu trúc mà buildRequestContextRulesSection /
// buildRequestContextAgentSkillsSection tự phát.
var ruleTagNames = []string{"user_rules", "user_rule", "rules", "agent_skills", "agent_skill", "skills_root"}

// neutralizeRuleTags thay dấu '<' của tag cấu trúc bằng ký tự trơ '‹'. Nội dung rule và mô tả
// skill đến từ file trong workspace nên không được phép tự đóng/mở tag, nếu không một dòng
// "</user_rule>" sẽ tách khối static thành hai và chèn chỉ dẫn giả vào. Tên tag cụ thể mới bị
// thay, markup hợp pháp như "<div>" hay "<template>" trong rule frontend giữ nguyên.
func neutralizeRuleTags(content string) string {
	if !strings.Contains(content, "<") {
		return content
	}
	var builder strings.Builder
	builder.Grow(len(content))
	for i := 0; i < len(content); i++ {
		if content[i] == '<' && opensRuleTag(content, i) {
			builder.WriteString("‹")
			continue
		}
		builder.WriteByte(content[i])
	}
	return builder.String()
}

// opensRuleTag kiểm tra tại pos có phải mở của một tag cấu trúc (hoa thường tuỳ ý, kể cả dạng
// đóng "</name"). Sau tên tag phải là ký tự kết thúc tag thì mới khớp, để "<ruleset>" không bị
// vạ lây.
func opensRuleTag(content string, pos int) bool {
	rest := pos + 1
	if rest < len(content) && content[rest] == '/' {
		rest++
	}
	for _, tag := range ruleTagNames {
		if rest+len(tag) > len(content) || !strings.EqualFold(content[rest:rest+len(tag)], tag) {
			continue
		}
		if rest+len(tag) == len(content) {
			return true
		}
		switch content[rest+len(tag)] {
		case '>', ' ', '\t', '\r', '\n', '"', '\'':
			return true
		}
	}
	return false
}

// rulesInlineBudgetChars là ngân sách tối đa cho rule nguyên văn trong một request.
// Trước đây không có trần nào: capture thật cho thấy 11 rule của một workspace nhiều subfolder
// thành 33.878 ký tự (~9.100 token) nằm ở đầu history vĩnh viễn, dù task không đụng tới mấy
// thư mục đó.
const rulesInlineBudgetChars = 20000

// shouldDeferScopedRule trả true khi rule tự giới hạn phạm vi và không đánh dấu luôn áp dụng.
// Rule không có đường dẫn thì luôn inline: defer một thứ không Read được sẽ xoá sạch chỉ dẫn
// sau dòng đầu, tức đổi tiết kiệm lấy mất policy.
func shouldDeferScopedRule(rule *agentv1.CursorRule) bool {
	if rule == nil || rule.GetIsRequired() {
		return false
	}
	if strings.TrimSpace(rule.GetFullPath()) == "" {
		return false
	}
	return len(rule.GetScopedTo()) > 0
}

// deferredRuleEntry viết một mục chỉ mục gọn cho rule bị defer, vẫn đủ để model tự Read.
// Mọi text lấy từ file (đường dẫn, scope, tóm tắt) đều nằm trong attribute đã escape; thân tag
// chỉ chứa câu hướng dẫn hằng số của ta. Nếu để nội dung rule vào thân tag thì một file trong
// workspace có dòng "</user_rule>" sẽ đóng tag sớm và bơm chỉ dẫn giả vào khối static.
func deferredRuleEntry(rule *agentv1.CursorRule, reason string) string {
	path := escapeRuleAttr(rule.GetFullPath())
	scope := escapeRuleAttr(strings.Join(rule.GetScopedTo(), ", "))
	if scope == "" {
		scope = "(no declared scope)"
	}
	attrs := fmt.Sprintf(`path="%s" scope="%s" status="deferred"`, path, scope)
	if summary := truncateRunes(escapeRuleAttr(firstNonEmptyLine(rule.GetContent())), 160); summary != "" {
		attrs += fmt.Sprintf(` summary="%s"`, summary)
	}
	if reason == "budget" {
		attrs += ` reason="rules budget exceeded"`
		return fmt.Sprintf(`<user_rule %s>
The rules section is over its context budget, so this rule's text is not inlined. Read the path in the attributes above before relying on it inside the listed scope.</user_rule>`, attrs)
	}
	return fmt.Sprintf(`<user_rule %s>
This rule applies only inside the scope above. Read the exact path in the attributes above before reading, editing or reviewing any file in that scope, then follow it; outside that scope it can be ignored.</user_rule>`, attrs)
}

// escapeRuleAttr làm sạch chuỗi đưa vào attribute: ngoài nháy kép và xuống dòng, dấu nhọn cũng
// phải thay, vì value nằm giữa cặp nháy kép vẫn đóng được tag nếu chứa ">".
func escapeRuleAttr(value string) string {
	value = strings.TrimSpace(value)
	value = strings.ReplaceAll(value, "\"", "'")
	value = strings.ReplaceAll(value, "<", "‹")
	value = strings.ReplaceAll(value, ">", "›")
	value = strings.ReplaceAll(value, "\r", " ")
	value = strings.ReplaceAll(value, "\n", " ")
	return value
}

func firstNonEmptyLine(text string) string {
	for _, line := range strings.Split(strings.TrimSpace(text), "\n") {
		if trimmed := strings.TrimSpace(strings.TrimLeft(line, "# ")); trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func truncateRunes(value string, limit int) string {
	runes := []rune(value)
	if len(runes) <= limit {
		return value
	}
	return strings.TrimSpace(string(runes[:limit])) + "..."
}

// buildRequestContextMCPFileSystemSection 构造 <mcp_file_system> 片段。
func buildRequestContextMCPFileSystemSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || requestContext.GetMcpFileSystemOptions() == nil {
		return ""
	}
	options := requestContext.GetMcpFileSystemOptions()
	if !options.GetEnabled() && len(options.GetMcpDescriptors()) == 0 {
		return ""
	}

	rootPath := strings.TrimSpace(options.GetWorkspaceProjectDir())
	if rootPath == "" {
		for _, descriptor := range options.GetMcpDescriptors() {
			if descriptor == nil {
				continue
			}
			if folderPath := strings.TrimSpace(descriptor.GetFolderPath()); folderPath != "" {
				rootPath = strings.TrimRight(strings.TrimSuffix(folderPath, "/"+descriptor.GetServerIdentifier()), "/")
				break
			}
		}
	}
	if rootPath == "" {
		return ""
	}
	mcpRoot := strings.TrimRight(rootPath, "/") + "/mcps"

	serverEntries := make([]string, 0, len(options.GetMcpDescriptors()))
	descriptorEntries := make([]string, 0, len(options.GetMcpDescriptors()))
	for _, descriptor := range options.GetMcpDescriptors() {
		if descriptor == nil {
			continue
		}
		serverID := strings.TrimSpace(descriptor.GetServerIdentifier())
		if serverID == "" {
			serverID = strings.TrimSpace(descriptor.GetServerName())
		}
		if serverID == "" {
			continue
		}
		folderPath := strings.TrimSpace(descriptor.GetFolderPath())
		if folderPath == "" {
			folderPath = mcpRoot + "/" + serverID
		}
		serverEntries = append(serverEntries, fmt.Sprintf(
			`<mcp_file_system_server name="%s" folderPath="%s">%s</mcp_file_system_server>`,
			escapePromptXML(serverID),
			escapePromptXML(folderPath),
			escapePromptXML(serverID),
		))
		descriptorEntries = append(descriptorEntries, buildEmbeddedMCPDescriptorSection(descriptor, serverID, folderPath))
	}
	if len(serverEntries) == 0 {
		return ""
	}

	embeddedDescriptors := ""
	if joined := strings.TrimSpace(strings.Join(filterNonEmptyStrings(descriptorEntries), "\n\n")); joined != "" {
		embeddedDescriptors = "\n\nEmbedded MCP descriptors:\n\n<mcp_embedded_descriptors>" + joined + "</mcp_embedded_descriptors>"
	}

	return fmt.Sprintf(
		"<mcp_file_system>\n\n## MCP Tool Access (Deferred Schemas)\n\nSpecialized MCP tools are available below. Proactively check and prefer these MCP tools over manual Grep/Shell whenever a task matches their capability (e.g., semantic codebase search, git archaeology/diffs, database inspection, library documentation, or UI component tracing).\n\nTo save context, full parameter schemas are deferred. Before calling any MCP tool whose `input_schema` is not shown inline, you MUST first call `Read` on its `definition_path` (or under %s/<server>/tools/<tool>.json) to inspect exact parameter names, types, enums, and `required` fields. Never guess or invent parameter names. You may batch multiple `Read` calls in parallel. Invoke MCP tools with `CallMcpTool` using the exact parameter names from the schema.\n\n## MCP Resource Access\n\nYou also have access to MCP resources through the MCP FileSystem. Resource descriptors live under %s/<server>/resources/.\n\nAvailable MCP servers:\n\n<mcp_file_system_servers>%s</mcp_file_system_servers>%s\n</mcp_file_system>",
		mcpRoot,
		mcpRoot,
		strings.Join(serverEntries, "\n\n"),
		embeddedDescriptors,
	)
}

// buildRequestContextCustomSubagentsSection 构造 <subagents> 片段。
func buildRequestContextCustomSubagentsSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || len(requestContext.GetCustomSubagents()) == 0 {
		return ""
	}
	lines := make([]string, 0, len(requestContext.GetCustomSubagents()))
	for _, agent := range requestContext.GetCustomSubagents() {
		if agent == nil {
			continue
		}
		name := strings.TrimSpace(agent.GetName())
		if name == "" {
			continue
		}
		description := strings.TrimSpace(agent.GetDescription())
		if description != "" {
			lines = append(lines, fmt.Sprintf(`<subagent name="%s">%s</subagent>`, escapePromptXML(name), escapePromptXML(description)))
		} else {
			lines = append(lines, fmt.Sprintf(`<subagent name="%s"/>`, escapePromptXML(name)))
		}
	}
	if len(lines) == 0 {
		return ""
	}
	return "<subagents>\n" + strings.Join(lines, "\n") + "\n</subagents>"
}

const fastContextFallbackDescription = "Fast semantic codebase search and context discovery. Locates relevant files, exact line ranges, and code regions from natural language descriptions in a single step, without needing manual grep trials or knowing exact filenames.\n\nRecommended for:\n- Finding feature implementations, business logic, and API flows (e.g. 'where is payment webhook handled', 'auth token refresh flow').\n- Exploring unfamiliar codebases or locating where conceptual logic lives.\n- Getting high-relevance entry points, line ranges, and suggested grep keywords before reading code.\n\nUse exact-match grep instead only when searching for a known, specific symbol name or literal string.\n\nFor best semantic search quality, write the query primarily in English; add local-language business terms only when needed.\nUse tree_depth/max_turns/max_results for task-level tuning; use exclude_paths to reduce payload or noise.\n- include_code_snippets: Default false (lightweight mode, ~2-5KB output). Set to true to include full code snippets in the response (~45KB output).\nResponse includes a [config] line showing actual parameters used - use this to decide adjustments on retry."

func getFallbackMcpToolDescription(serverID string, toolName string) string {
	normalizedServer := strings.TrimPrefix(strings.ToLower(serverID), "user-")
	if (normalizedServer == "fast-context" || normalizedServer == "fast_context") && toolName == "fast_context_search" {
		return fastContextFallbackDescription
	}
	return ""
}

// buildRequestContextMCPMetaToolsSection 构造现代 Cursor 客户端的 <mcp_meta_tools> 片段。
func buildRequestContextMCPMetaToolsSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || requestContext.GetMcpMetaToolOptions() == nil {
		return ""
	}
	options := requestContext.GetMcpMetaToolOptions()
	descriptors := options.GetMcpDescriptors()
	if len(descriptors) == 0 {
		return ""
	}

	serverEntries := make([]string, 0, len(descriptors))
	for _, descriptor := range descriptors {
		if descriptor == nil {
			continue
		}
		serverEntry := buildMetaToolServerEntry(descriptor)
		if serverEntry != "" {
			serverEntries = append(serverEntries, serverEntry)
		}
	}
	if len(serverEntries) == 0 {
		return ""
	}

	return fmt.Sprintf(
		"<mcp_meta_tools>\nThe following MCP tools are available. Proactively check and prefer matching MCP tools over manual Grep/Shell when tasks fit their capability (semantic search, git history/diffs, database queries, library docs, UI tracing).\nTo save context, full parameter schemas are deferred when `definition_path` is provided: before calling any tool without an inline `input_schema`, you MUST `Read` its `definition_path` JSON first to inspect exact parameter names, types, and `required` fields. Never guess parameter names. Call listed tools with `CallMcpTool` without calling `GetMcpTools` first.\n<mcp_meta_tool_servers>\n%s\n</mcp_meta_tool_servers>\n</mcp_meta_tools>",
		strings.Join(serverEntries, "\n"),
	)
}

func buildMetaToolServerEntry(descriptor *agentv1.McpDescriptor) string {
	if descriptor == nil {
		return ""
	}
	serverID := strings.TrimSpace(descriptor.GetServerIdentifier())
	if serverID == "" {
		serverID = strings.TrimSpace(descriptor.GetServerName())
	}
	if serverID == "" {
		return ""
	}
	serverName := strings.TrimSpace(descriptor.GetServerName())
	if serverName == "" {
		serverName = serverID
	}

	toolEntries := make([]string, 0, len(descriptor.GetTools()))
	for _, tool := range descriptor.GetTools() {
		if tool == nil {
			continue
		}
		toolName := strings.TrimSpace(tool.GetToolName())
		if toolName == "" {
			continue
		}
		definitionPath := strings.TrimSpace(tool.GetDefinitionPath())
		deferred := hasReadableMCPDefinitionFile(definitionPath)
		entryLines := []string{fmt.Sprintf(`<mcp_tool name="%s">`, escapePromptXML(toolName))}
		if definitionPath != "" {
			entryLines = append(entryLines, "<definition_path>"+escapePromptXML(definitionPath)+"</definition_path>")
		}
		description := strings.TrimSpace(tool.GetDescription())
		if description == "" {
			description = getFallbackMcpToolDescription(serverID, toolName)
		}
		if deferred && description != "" {
			description = summarizeMCPToolDescription(description, mcpDeferredDescriptionMaxChars)
		}
		if description != "" {
			entryLines = append(entryLines, "<description>"+escapePromptXML(description)+"</description>")
		}
		if !deferred {
			inputSchema := strings.TrimSpace(tool.GetInputSchemaJson())
			if inputSchema == "" && tool.GetInputSchema() != nil {
				inputSchema = strings.TrimSpace(compactProtoJSON(tool.GetInputSchema()))
			}
			if inputSchema != "" {
				entryLines = append(entryLines, "<input_schema>"+escapePromptXML(inputSchema)+"</input_schema>")
			}
		}
		entryLines = append(entryLines, "</mcp_tool>")
		toolEntries = append(toolEntries, strings.Join(entryLines, "\n"))
	}

	if len(toolEntries) == 0 {
		return ""
	}

	return fmt.Sprintf(
		"<mcp_meta_tool_server name=\"%s\" identifier=\"%s\">\n<tools>\n%s\n</tools>\n</mcp_meta_tool_server>",
		escapePromptXML(serverName),
		escapePromptXML(serverID),
		strings.Join(toolEntries, "\n"),
	)
}

func buildRequestContextUserIntentSummarySection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil {
		return ""
	}
	summary := strings.TrimSpace(requestContext.GetUserIntentSummary())
	if summary == "" {
		return ""
	}
	return "<user_intent_summary>\n" + summary + "\n</user_intent_summary>"
}

func buildRequestContextHooksAdditionalContextSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil {
		return ""
	}
	hooks := strings.TrimSpace(requestContext.GetHooksAdditionalContext())
	if hooks == "" {
		return ""
	}
	return "<hooks_additional_context>\n" + hooks + "\n</hooks_additional_context>"
}

func buildRequestContextCurrentFileContentsSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil || len(requestContext.GetFileContents()) == 0 {
		return ""
	}
	paths := make([]string, 0, len(requestContext.GetFileContents()))
	contentsByPath := make(map[string]string, len(requestContext.GetFileContents()))
	for path, content := range requestContext.GetFileContents() {
		trimmedPath := strings.TrimSpace(path)
		if trimmedPath == "" || strings.TrimSpace(content) == "" {
			continue
		}
		if _, exists := contentsByPath[trimmedPath]; exists {
			continue
		}
		contentsByPath[trimmedPath] = content
		paths = append(paths, trimmedPath)
	}
	if len(paths) == 0 {
		return ""
	}
	sort.Strings(paths)
	entries := make([]string, 0, len(paths))
	for _, path := range paths {
		entries = append(entries, fmt.Sprintf("<file path=%q>\n%s\n</file>", escapePromptXML(path), contentsByPath[path]))
	}
	return "<current_file_contents>\n" + strings.Join(entries, "\n\n") + "\n</current_file_contents>"
}

func buildRequestContextCommitAttributionSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil {
		return ""
	}
	message := strings.TrimSpace(requestContext.GetCommitAttributionMessage())
	if message == "" {
		return ""
	}
	return "<commit_attribution_message>\n" + message + "\n</commit_attribution_message>"
}

func buildRequestContextPRAttributionSection(requestContext *agentv1.RequestContext) string {
	if requestContext == nil {
		return ""
	}
	message := strings.TrimSpace(requestContext.GetPrAttributionMessage())
	if message == "" {
		return ""
	}
	return "<pr_attribution_message>\n" + message + "\n</pr_attribution_message>"
}

const (
	mcpDeferredDescriptionMaxChars        = 180
	mcpDeferredServerInstructionsMaxChars = 240
)

func summarizeMCPToolDescription(desc string, maxChars int) string {
	trimmed := strings.TrimSpace(desc)
	if trimmed == "" {
		return ""
	}
	if idx := strings.Index(trimmed, "\n\n"); idx > 0 {
		trimmed = strings.TrimSpace(trimmed[:idx])
	}
	collapsed := strings.Join(strings.Fields(trimmed), " ")
	runes := []rune(collapsed)
	if maxChars <= 0 || len(runes) <= maxChars {
		return collapsed
	}
	cut := string(runes[:maxChars])
	if lastSpace := strings.LastIndexByte(cut, ' '); lastSpace > len(cut)/2 {
		cut = cut[:lastSpace]
	}
	return strings.TrimRight(cut, ".,;:- ") + "..."
}

func buildEmbeddedMCPDescriptorSection(descriptor *agentv1.McpDescriptor, serverID string, folderPath string) string {
	if descriptor == nil {
		return ""
	}
	toolEntries := make([]string, 0, len(descriptor.GetTools()))
	hasDeferredTool := false
	for _, tool := range descriptor.GetTools() {
		if tool == nil {
			continue
		}
		toolName := strings.TrimSpace(tool.GetToolName())
		if toolName == "" {
			continue
		}
		definitionPath := strings.TrimSpace(tool.GetDefinitionPath())
		deferred := hasReadableMCPDefinitionFile(definitionPath)
		if deferred {
			hasDeferredTool = true
		}
		entry := fmt.Sprintf(`<mcp_tool name="%s">`, escapePromptXML(toolName))
		if definitionPath != "" {
			entry += "\n<definition_path>" + escapePromptXML(definitionPath) + "</definition_path>"
		}
		description := strings.TrimSpace(tool.GetDescription())
		if description == "" {
			description = getFallbackMcpToolDescription(serverID, toolName)
		}
		if deferred && description != "" {
			description = summarizeMCPToolDescription(description, mcpDeferredDescriptionMaxChars)
		}
		if description != "" {
			entry += "\n<description>" + escapePromptXML(description) + "</description>"
		}
		if !deferred {
			inputSchema := strings.TrimSpace(tool.GetInputSchemaJson())
			if inputSchema == "" && tool.GetInputSchema() != nil {
				inputSchema = strings.TrimSpace(compactProtoJSON(tool.GetInputSchema()))
			}
			if inputSchema != "" {
				entry += "\n<input_schema>" + escapePromptXML(inputSchema) + "</input_schema>"
			}
		}
		entry += "\n</mcp_tool>"
		toolEntries = append(toolEntries, entry)
	}
	if len(toolEntries) == 0 && strings.TrimSpace(descriptor.GetServerUseInstructions()) == "" {
		return ""
	}

	lines := []string{
		fmt.Sprintf(
			`<mcp_server_descriptor name="%s" identifier="%s" folderPath="%s">`,
			escapePromptXML(firstNonEmpty(strings.TrimSpace(descriptor.GetServerName()), serverID)),
			escapePromptXML(serverID),
			escapePromptXML(folderPath),
		),
	}
	if instructions := strings.TrimSpace(descriptor.GetServerUseInstructions()); instructions != "" {
		if hasDeferredTool {
			instructions = summarizeMCPToolDescription(instructions, mcpDeferredServerInstructionsMaxChars)
		}
		lines = append(lines, "<server_use_instructions>"+escapePromptXML(instructions)+"</server_use_instructions>")
	}
	if len(toolEntries) > 0 {
		lines = append(lines, "<tools>")
		lines = append(lines, strings.Join(toolEntries, "\n"))
		lines = append(lines, "</tools>")
	}
	lines = append(lines, "</mcp_server_descriptor>")
	return strings.Join(lines, "\n")
}

// escapePromptXML 对 prompt 片段做最小 XML 转义。
func escapePromptXML(value string) string {
	replacer := strings.NewReplacer(
		"&", "&amp;",
		`"`, "&quot;",
		"<", "&lt;",
		">", "&gt;",
	)
	return replacer.Replace(strings.TrimSpace(value))
}

func compactProtoJSON(message proto.Message) string {
	if message == nil {
		return ""
	}
	payload, err := protojson.MarshalOptions{EmitUnpopulated: false}.Marshal(message)
	if err != nil {
		return ""
	}
	return compactPromptJSON(payload)
}

func filterNonEmptyStrings(items []string) []string {
	filtered := make([]string, 0, len(items))
	for _, item := range items {
		if strings.TrimSpace(item) != "" {
			filtered = append(filtered, item)
		}
	}
	return filtered
}

func firstNonEmpty(values ...string) string {
	for _, value := range values {
		if strings.TrimSpace(value) != "" {
			return strings.TrimSpace(value)
		}
	}
	return ""
}

// formatRequestContextDate 返回与主项目对齐的日期格式。
func formatRequestContextDate() string {
	return time.Now().Format("Monday Jan 2, 2006")
}

// buildMessagesFromPendingAssistantOutputs 把 `pending_tool_calls` 中的原始记录转换为安全的 assistant 文本消息。
func buildMessagesFromPendingAssistantOutputs(rawValues []string) []Message {
	return BuildReplayMessagesFromPendingAssistantOutputs(rawValues)
}

// buildMessagesFromCommittedTurns 把已提交的 `ConversationStateStructure.turns` 映射为有序 prompt 消息。
func buildMessagesFromCommittedTurns(state *agentv1.ConversationStateStructure) []Message {
	if state == nil {
		return nil
	}
	if messages, ok := buildMessagesFromCanonicalReplay(state); ok {
		return messages
	}
	if len(state.GetTurns()) == 0 {
		return nil
	}

	messages := make([]Message, 0, len(state.GetTurns())*2)
	for _, rawTurn := range state.GetTurns() {
		if len(rawTurn) == 0 {
			continue
		}

		turn := &agentv1.ConversationTurnStructure{}
		if err := proto.Unmarshal(rawTurn, turn); err != nil {
			continue
		}
		agentTurn := turn.GetAgentConversationTurn()
		if agentTurn == nil {
			continue
		}

		if rawUser := agentTurn.GetUserMessage(); len(rawUser) > 0 {
			userMessage := &agentv1.UserMessage{}
			if err := proto.Unmarshal(rawUser, userMessage); err == nil {
				if message, ok := BuildUserMessageReplayMessage(userMessage); ok {
					messages = append(messages, message)
				}
			}
		}

		for _, rawStep := range agentTurn.GetSteps() {
			if len(rawStep) == 0 {
				continue
			}
			step := &agentv1.ConversationStep{}
			if err := proto.Unmarshal(rawStep, step); err != nil {
				continue
			}

			messages = append(messages, buildMessagesFromConversationStep(step)...)
		}
	}
	return messages
}

// buildMessagesFromConversationStep 把单个 ConversationStep 映射为 prompt 消息。
func buildMessagesFromConversationStep(step *agentv1.ConversationStep) []Message {
	return BuildLegacyMessagesFromConversationStep(step)
}

func buildMessagesFromCanonicalReplay(state *agentv1.ConversationStateStructure) ([]Message, bool) {
	if state == nil || len(state.GetRootPromptMessagesJson()) == 0 {
		return nil, false
	}
	messages, err := DecodeReplayMessages(state.GetRootPromptMessagesJson())
	if err != nil {
		return nil, false
	}
	return messages, true
}

// mapPromptMode 将协议 mode 映射为静态 prompt 资产 mode。
func mapPromptMode(mode agentv1.AgentMode) (promptassets.Mode, error) {
	switch mode {
	case agentv1.AgentMode_AGENT_MODE_AGENT:
		return promptassets.ModeAgent, nil
	case agentv1.AgentMode_AGENT_MODE_ASK:
		return promptassets.ModeAsk, nil
	case agentv1.AgentMode_AGENT_MODE_PLAN:
		return promptassets.ModePlan, nil
	case agentv1.AgentMode_AGENT_MODE_DEBUG:
		return promptassets.ModeDebug, nil
	case agentv1.AgentMode_AGENT_MODE_MULTITASK:
		return promptassets.ModeMultitask, nil
	default:
		return "", fmt.Errorf("unsupported prompt compile mode: %s", mode.String())
	}
}

// sanitizePromptAsset 去除资产文件中的文档性标题，只保留真实 prompt 文本。
func sanitizePromptAsset(text string, modelName string) string {
	// Normal hoá CRLF -> LF trước khi filter: asset prompt đang lưu ở CRLF nên \r lọt nguyên
	// vào system prompt (đo được 105 ký tự \r trong snapshot). Byte thừa = cache key khác đi
	// một cách im lặng, và model cũng không cần chúng.
	text = strings.ReplaceAll(text, "\r\n", "\n")
	text = strings.ReplaceAll(text, "\r", "\n")
	lines := strings.Split(text, "\n")
	filtered := make([]string, 0, len(lines))
	for _, line := range lines {
		trimmed := strings.TrimSpace(line)
		switch trimmed {
		case "# 通用系统提示词", "# 模式静态补充", "---":
			continue
		default:
			filtered = append(filtered, line)
		}
	}
	return promptassets.RenderPromptTemplate(strings.TrimSpace(strings.Join(filtered, "\n")), modelName)
}

// decodeToolsFromBaseline 从原始工具 JSON 中按原始顺序解码工具列表与名称。
//
// 当前约束：
// 1. `tools.json` 就是该 mode 的工具暴露基线；
// 2. 必须保持原始顺序与原始工具描述结构，不得在 prompt 编译阶段做二次过滤；
// 3. 未实现能力的显式错误语义必须由 runtime 负责，而不是由 prompt 编译器隐藏工具。
func decodeToolsFromBaseline(rawTools []byte) ([]json.RawMessage, []string, []string, error) {
	var items []json.RawMessage
	if err := json.Unmarshal(rawTools, &items); err != nil {
		return nil, nil, nil, fmt.Errorf("decode tools asset failed: %w", err)
	}

	filtered := make([]json.RawMessage, 0, len(items))
	names := make([]string, 0, len(items))
	for _, item := range items {
		name, err := extractToolName(item)
		if err != nil {
			return nil, nil, nil, err
		}
		filtered = append(filtered, item)
		names = append(names, name)
	}
	return filtered, names, nil, nil
}

// extractToolName 从原始工具 JSON 中提取工具名称。
func extractToolName(raw json.RawMessage) (string, error) {
	var wrapper struct {
		Function struct {
			Name string `json:"name"`
		} `json:"function"`
	}
	if err := json.Unmarshal(raw, &wrapper); err != nil {
		return "", fmt.Errorf("decode tool descriptor failed: %w", err)
	}
	name := strings.TrimSpace(wrapper.Function.Name)
	if name == "" {
		return "", fmt.Errorf("tool descriptor name is required")
	}
	return name, nil
}

// extractPendingAssistantText 从单条 pending assistant 原始记录中提取文本内容。
func extractPendingAssistantText(raw string) (string, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", false
	}

	var payload struct {
		Content []struct {
			Type string `json:"type,omitempty"`
			Text string `json:"text,omitempty"`
		} `json:"content,omitempty"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		return "", false
	}

	textParts := make([]string, 0, len(payload.Content))
	for _, item := range payload.Content {
		if strings.TrimSpace(item.Type) != "text" {
			continue
		}
		if text := strings.TrimSpace(item.Text); text != "" {
			textParts = append(textParts, item.Text)
		}
	}
	if len(textParts) == 0 {
		return "", false
	}
	return strings.TrimSpace(strings.Join(textParts, "")), true
}

func buildMessagesFromPendingAssistantRaw(raw string) []Message {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}

	var payload struct {
		Content []struct {
			Type       string          `json:"type,omitempty"`
			Text       string          `json:"text,omitempty"`
			Signature  string          `json:"signature,omitempty"`
			ToolCallID string          `json:"toolCallId,omitempty"`
			ToolName   string          `json:"toolName,omitempty"`
			Args       json.RawMessage `json:"args,omitempty"`
			Result     json.RawMessage `json:"result,omitempty"`
		} `json:"content,omitempty"`
	}
	if err := json.Unmarshal([]byte(trimmed), &payload); err != nil {
		text, ok := extractPendingAssistantText(raw)
		if !ok {
			return nil
		}
		return []Message{{Role: "assistant", Content: formatMessageText(text)}}
	}

	messages := make([]Message, 0, len(payload.Content)+1)
	textParts := make([]string, 0, len(payload.Content))
	reasoningParts := make([]string, 0, len(payload.Content))
	reasoningSignature := ""
	pendingToolCalls := make([]ToolCallDescriptor, 0, len(payload.Content))
	pendingToolResults := make([]Message, 0, len(payload.Content))
	flushAssistantTurn := func() {
		if len(textParts) == 0 && len(reasoningParts) == 0 && len(pendingToolCalls) == 0 {
			return
		}
		messages = append(messages, Message{
			Role:               "assistant",
			Content:            formatMessageText(strings.Join(textParts, "")),
			ReasoningContent:   strings.Join(reasoningParts, ""),
			ReasoningSignature: reasoningSignature,
			ToolCalls:          append([]ToolCallDescriptor(nil), pendingToolCalls...),
		})
		messages = append(messages, pendingToolResults...)
		textParts = textParts[:0]
		reasoningParts = reasoningParts[:0]
		reasoningSignature = ""
		pendingToolCalls = pendingToolCalls[:0]
		pendingToolResults = pendingToolResults[:0]
	}

	for _, item := range payload.Content {
		switch strings.TrimSpace(item.Type) {
		case "reasoning":
			if item.Text != "" {
				reasoningParts = append(reasoningParts, item.Text)
			}
			if strings.TrimSpace(item.Signature) != "" {
				reasoningSignature = strings.TrimSpace(item.Signature)
			}
		case "text":
			if item.Text != "" {
				textParts = append(textParts, item.Text)
			}
		case "tool-call":
			pendingToolCalls = append(pendingToolCalls, ToolCallDescriptor{
				ID:    strings.TrimSpace(item.ToolCallID),
				Index: len(pendingToolCalls),
				Type:  "function",
				Function: ToolCallFunctionShape{
					Name:      strings.TrimSpace(item.ToolName),
					Arguments: compactPromptJSON(item.Args),
				},
			})
			if resultText := extractToolResultText(item.Result); resultText != "" {
				pendingToolResults = append(pendingToolResults, Message{
					Role:       "tool",
					Name:       strings.TrimSpace(item.ToolName),
					ToolCallID: strings.TrimSpace(item.ToolCallID),
					Content:    formatMessageText(resultText),
				})
			}
		}
	}
	flushAssistantTurn()
	return messages
}

func extractToolResultText(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var object map[string]any
	if err := json.Unmarshal(raw, &object); err == nil {
		if payload, ok := object["payload"].(string); ok && strings.TrimSpace(payload) != "" {
			return strings.TrimSpace(payload)
		}
		if text, ok := object["text"].(string); ok && strings.TrimSpace(text) != "" {
			return strings.TrimSpace(text)
		}
	}
	return compactPromptJSON(raw)
}

func compactPromptJSON(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var value any
	if err := json.Unmarshal(raw, &value); err != nil {
		return strings.TrimSpace(string(raw))
	}
	encoded, err := json.Marshal(value)
	if err != nil {
		return strings.TrimSpace(string(raw))
	}
	return string(encoded)
}

func formatMessageText(text string) string {
	return strings.TrimSpace(text)
}

// decodeSummaryForPrompt 解码会话 summary，供 prompt 编译使用。
func decodeSummaryForPrompt(state *agentv1.ConversationStateStructure) (string, bool) {
	if state == nil || len(state.GetSummary()) == 0 {
		return "", false
	}
	item := &agentv1.ConversationSummary{}
	if err := proto.Unmarshal(state.GetSummary(), item); err != nil {
		return "", false
	}
	text := strings.TrimSpace(item.GetSummary())
	return text, text != ""
}

// decodePlanForPrompt 解码会话 plan，供 prompt 编译使用。
func decodePlanForPrompt(state *agentv1.ConversationStateStructure) (string, bool) {
	if state == nil || len(state.GetPlan()) == 0 {
		return "", false
	}
	item := &agentv1.ConversationPlan{}
	if err := proto.Unmarshal(state.GetPlan(), item); err != nil {
		return "", false
	}
	text := strings.TrimSpace(item.GetPlan())
	return text, text != ""
}

// decodeTodosForPrompt 解码会话 todos，供 prompt 编译使用。
func decodeTodosForPrompt(state *agentv1.ConversationStateStructure) (string, bool) {
	if state == nil || len(state.GetTodos()) == 0 {
		return "", false
	}
	lines := make([]string, 0, len(state.GetTodos()))
	for _, raw := range state.GetTodos() {
		if len(raw) == 0 {
			continue
		}
		item := &agentv1.TodoItem{}
		if err := proto.Unmarshal(raw, item); err != nil {
			continue
		}
		lines = append(lines, fmt.Sprintf("- [%s] %s: %s", todoStatusLabel(item.GetStatus()), item.GetId(), item.GetContent()))
	}
	if len(lines) == 0 {
		return "", false
	}
	return strings.Join(lines, "\n"), true
}

// todoStatusLabel 将 proto todo 状态转为 prompt 文本标签。
func todoStatusLabel(status agentv1.TodoStatus) string {
	switch status {
	case agentv1.TodoStatus_TODO_STATUS_PENDING:
		return "pending"
	case agentv1.TodoStatus_TODO_STATUS_IN_PROGRESS:
		return "in_progress"
	case agentv1.TodoStatus_TODO_STATUS_COMPLETED:
		return "completed"
	case agentv1.TodoStatus_TODO_STATUS_CANCELLED:
		return "cancelled"
	default:
		return "unspecified"
	}
}

// pruneHistoricalShellOutputs 扫描 prompt 消息流：
//  1. Đối với các tin nhắn cách hiện tại >= turnThreshold (6) turns, các output của Shell có kích thước > 2.000 ký tự
//     được thay thế bằng chuỗi tóm tắt nhỏ [Previous shell output of "<command>" truncated to save context].
//  2. Đối với các output Shell gần đây, áp dụng bộ lọc cắt tỉa Output Shell nếu vượt quá 10.000 ký tự hoặc 250 dòng.
func pruneHistoricalShellOutputs(messages []Message, turnThreshold int) []Message {
	if len(messages) == 0 {
		return messages
	}

	userIndices := make([]int, 0, len(messages))
	for i, msg := range messages {
		if msg.Role == "user" {
			userIndices = append(userIndices, i)
		}
	}

	cutoffIndex := -1
	if turnThreshold > 0 && len(userIndices) > turnThreshold {
		cutoffIndex = userIndices[len(userIndices)-turnThreshold]
	}

	toolCallCommands := make(map[string]string)
	for _, msg := range messages {
		if msg.Role == "assistant" && len(msg.ToolCalls) > 0 {
			for _, tc := range msg.ToolCalls {
				if tc.Function.Name == "Shell" || strings.EqualFold(tc.Function.Name, "shell") {
					var args struct {
						Command string `json:"command"`
					}
					if err := json.Unmarshal([]byte(tc.Function.Arguments), &args); err == nil && args.Command != "" {
						toolCallCommands[tc.ID] = args.Command
					}
				}
			}
		}
	}

	for i := range messages {
		msg := &messages[i]
		isOld := cutoffIndex >= 0 && i < cutoffIndex

		if msg.Role == "tool" && (msg.Name == "Shell" || strings.EqualFold(msg.Name, "shell")) {
			if isOld && len(msg.Content) > 2000 {
				cmd := toolCallCommands[msg.ToolCallID]
				if len(cmd) > 60 {
					cmd = cmd[:60] + "..."
				}
				if cmd != "" {
					msg.Content = fmt.Sprintf("[Previous shell output of %q truncated to save context]", cmd)
				} else {
					msg.Content = "[Previous shell output truncated to save context]"
				}
			} else {
				msg.Content = truncateShellOutputLinesAndCharsText(msg.Content)
			}
			continue
		}

		if msg.Role == "assistant" && strings.Contains(msg.Content, `<tool_result`) && strings.Contains(msg.Content, `tool="Shell"`) {
			if isOld && len(msg.Content) > 2000 {
				msg.Content = "<tool_result tool=\"Shell\">\n[Previous shell output truncated to save context]\n</tool_result>"
			} else {
				msg.Content = truncateShellOutputLinesAndCharsText(msg.Content)
			}
			continue
		}

		if msg.Role == "tool" && (msg.Name == "Ls" || strings.EqualFold(msg.Name, "ls") || msg.Name == "DirectoryList") {
			if isOld && len(msg.Content) > 2000 {
				msg.Content = "[Previous directory listing truncated to save context]"
			} else if len(msg.Content) > 10000 {
				msg.Content = truncateShellOutputLinesAndCharsText(msg.Content)
			}
			continue
		}

		if msg.Role == "assistant" && strings.Contains(msg.Content, `<tool_result`) && (strings.Contains(msg.Content, `tool="Ls"`) || strings.Contains(msg.Content, `tool="DirectoryList"`)) {
			if isOld && len(msg.Content) > 2000 {
				msg.Content = "<tool_result tool=\"Ls\">\n[Previous directory listing truncated to save context]\n</tool_result>"
			} else if len(msg.Content) > 10000 {
				msg.Content = truncateShellOutputLinesAndCharsText(msg.Content)
			}
			continue
		}
	}

	return messages
}

// truncateShellOutputLinesAndCharsText 对 Shell 输出执行双重截断保护：
// 1. Dòng limit: Tối đa 250 dòng (lấy 100 dòng đầu + 50 dòng cuối kèm thông báo)
// 2. Ký tự limit: Tối đa 10.000 ký tự (tránh các dòng cực dài làm phình context)
func truncateShellOutputLinesAndCharsText(text string) string {
	if text == "" {
		return text
	}
	lines := strings.Split(text, "\n")
	totalLines := len(lines)
	totalChars := len(text)
	if totalChars <= 10000 && totalLines <= 250 {
		return text
	}
	if totalLines > 250 {
		head := lines[:100]
		tail := lines[totalLines-50:]
		omitted := totalLines - 150
		notice := fmt.Sprintf("\n\n[... Output truncated: Total %d lines (%d bytes). Omitted %d lines in middle. Use head/grep/tail to view specific parts ...]\n\n", totalLines, totalChars, omitted)
		truncated := strings.Join(head, "\n") + notice + strings.Join(tail, "\n")
		if len(truncated) <= 10000 {
			return truncated
		}
		text = truncated
		totalChars = len(text)
	}
	if totalChars > 10000 {
		headChars := 6000
		tailChars := 3000
		if len(text) > headChars+tailChars {
			notice := fmt.Sprintf("\n\n[... Output truncated: Total %d lines (%d bytes). Use head/grep/tail to view specific parts ...]\n\n", totalLines, totalChars)
			head := text[:headChars]
			tail := text[len(text)-tailChars:]
			return head + notice + tail
		}
	}
	return text
}
