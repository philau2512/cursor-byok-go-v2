package promptengine

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"google.golang.org/protobuf/proto"

	"cursor/gen/agentv1"
)

func TestCompileReinjectsUserRulesAlongsideCompactedSummary(t *testing.T) {
	summary, err := proto.Marshal(&agentv1.ConversationSummary{Summary: "compacted handoff"})
	if err != nil {
		t.Fatalf("marshal summary: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		ConversationState: &agentv1.ConversationStateStructure{
			Summary: summary,
		},
		RequestContext: &agentv1.RequestContext{
			Rules: []*agentv1.CursorRule{{Content: "Never modify config.yaml."}},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")
	if !strings.Contains(prompt, "<conversation_summary>") {
		t.Fatal("compiled prompt does not include compacted summary")
	}
	if !strings.Contains(prompt, "<user_rule>Never modify config.yaml.</user_rule>") {
		t.Fatal("compiled prompt does not reinject the current user rule")
	}
}

func TestCompileInjectsMCPMetaToolsSection(t *testing.T) {
	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			McpMetaToolOptions: &agentv1.McpMetaToolOptions{
				Enabled: true,
				McpDescriptors: []*agentv1.McpDescriptor{
					{
						ServerIdentifier: "github-mcp",
						ServerName:       "GitHub",
						Tools: []*agentv1.McpToolDescriptor{
							{
								ToolName:        "create_issue",
								Description:     proto.String("Creates a new GitHub issue"),
								InputSchemaJson: proto.String(`{"type":"object","properties":{"title":{"type":"string"}}}`),
							},
						},
					},
					{
						ServerIdentifier: "user-fast-context",
						ServerName:       "fast-context",
						Tools: []*agentv1.McpToolDescriptor{
							{
								ToolName: "fast_context_search",
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "<mcp_meta_tools>") {
		t.Fatal("compiled prompt does not include <mcp_meta_tools>")
	}
	if !strings.Contains(prompt, `<mcp_meta_tool_server name="GitHub" identifier="github-mcp">`) {
		t.Fatal("compiled prompt missing GitHub mcp server entry")
	}
	if !strings.Contains(prompt, `<mcp_tool name="create_issue">`) {
		t.Fatal("compiled prompt missing create_issue tool")
	}
	if !strings.Contains(prompt, "<description>Creates a new GitHub issue</description>") {
		t.Fatal("compiled prompt missing tool description")
	}
	if !strings.Contains(prompt, "<input_schema>{&quot;type&quot;:&quot;object&quot;,&quot;properties&quot;:{&quot;title&quot;:{&quot;type&quot;:&quot;string&quot;}}}</input_schema>") {
		t.Fatal("compiled prompt missing tool input_schema")
	}
	// Check fallback description for fast_context_search
	if !strings.Contains(prompt, `<mcp_tool name="fast_context_search">`) {
		t.Fatal("compiled prompt missing fast_context_search")
	}
	if !strings.Contains(prompt, "Fast semantic codebase search and context discovery") {
		t.Fatal("compiled prompt missing fallback description for fast_context_search")
	}
}

func TestCompileInjectsCustomSubagentsSection(t *testing.T) {
	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			CustomSubagents: []*agentv1.CustomSubagent{
				{
					Name:        "tester",
					Description: "Automated test generator and runner",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "<subagents>") {
		t.Fatal("compiled prompt does not include <subagents>")
	}
	if !strings.Contains(prompt, `<subagent name="tester">Automated test generator and runner</subagent>`) {
		t.Fatal("compiled prompt missing custom subagent entry")
	}
}

func TestMergeLocalSkillsAndSubagents(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Create a dummy skill
	skillDir := filepath.Join(tempDir, ".cursor", "skills", "ak-test-skill")
	if err := os.MkdirAll(skillDir, 0755); err != nil {
		t.Fatalf("mkdir skill: %v", err)
	}
	skillContent := `---
name: ak-test-skill
description: "Test skill for automated verification"
---
# Test Skill Body
`
	if err := os.WriteFile(filepath.Join(skillDir, "SKILL.md"), []byte(skillContent), 0644); err != nil {
		t.Fatalf("write skill: %v", err)
	}

	// 2. Create a dummy subagent
	agentsDir := filepath.Join(tempDir, ".cursor", "agents")
	if err := os.MkdirAll(agentsDir, 0755); err != nil {
		t.Fatalf("mkdir agents: %v", err)
	}
	agentContent := `---
name: dummy-agent
description: "A dummy agent for testing"
---
You are a dummy agent.
`
	if err := os.WriteFile(filepath.Join(agentsDir, "dummy-agent.md"), []byte(agentContent), 0644); err != nil {
		t.Fatalf("write agent: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempDir},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "<agent_skills>") {
		t.Fatal("compiled prompt missing <agent_skills>")
	}
	if !strings.Contains(prompt, "Test skill for automated verification") {
		t.Fatal("compiled prompt missing ak-test-skill description")
	}
	if !strings.Contains(prompt, "<subagents>") {
		t.Fatal("compiled prompt missing <subagents>")
	}
	if !strings.Contains(prompt, `<subagent name="dummy-agent">A dummy agent for testing</subagent>`) {
		t.Fatal("compiled prompt missing dummy-agent entry")
	}
}

func TestHydrateLocalMCPDescriptorsFullDescription(t *testing.T) {
	tempDir := t.TempDir()
	toolDefPath := filepath.Join(tempDir, "InspectChanges.json")
	toolJSON := `{
		"name": "InspectChanges",
		"description": "Inspects uncommitted Git changes (status and diff) with structured summaries.",
		"arguments": {
			"type": "object",
			"properties": {
				"path": {
					"type": "string",
					"description": "Path to inspect"
				}
			},
			"required": ["path"]
		}
	}`
	if err := os.WriteFile(toolDefPath, []byte(toolJSON), 0644); err != nil {
		t.Fatalf("write tool json: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			McpFileSystemOptions: &agentv1.McpFileSystemOptions{
				Enabled:             true,
				WorkspaceProjectDir: tempDir,
				McpDescriptors: []*agentv1.McpDescriptor{
					{
						ServerIdentifier: "user-code-intel",
						ServerName:       "code-intel",
						FolderPath:       proto.String(tempDir),
						Tools: []*agentv1.McpToolDescriptor{
							{
								ToolName:       "InspectChanges",
								DefinitionPath: proto.String(toolDefPath),
							},
						},
					},
					{
						ServerIdentifier: "user-fast-context",
						ServerName:       "fast-context",
						Tools: []*agentv1.McpToolDescriptor{
							{
								ToolName: "fast_context_search",
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "<mcp_file_system>") {
		t.Fatal("compiled prompt missing <mcp_file_system>")
	}
	if !strings.Contains(prompt, "Proactively check and prefer these MCP tools") {
		t.Fatal("compiled prompt missing proactive MCP discovery rule")
	}
	if !strings.Contains(prompt, `<mcp_tool name="InspectChanges">`) {
		t.Fatal("compiled prompt missing InspectChanges tool")
	}
	if !strings.Contains(prompt, "<definition_path>"+escapePromptXML(toolDefPath)+"</definition_path>") {
		t.Fatal("compiled prompt missing definition_path for InspectChanges")
	}
	if !strings.Contains(prompt, "<description>Inspects uncommitted Git changes (status and diff) with structured summaries.</description>") {
		t.Fatal("compiled prompt missing hydrated summary description for InspectChanges")
	}
	if strings.Contains(prompt, "<input_schema>") {
		t.Fatal("compiled prompt should defer input_schema when readable definition_path exists on disk")
	}
	if !strings.Contains(prompt, `<mcp_tool name="fast_context_search">`) {
		t.Fatal("compiled prompt missing fast_context_search tool")
	}
	if !strings.Contains(prompt, "Fast semantic codebase search and context discovery") {
		t.Fatal("compiled prompt missing fallback description for fast_context_search in mcp_file_system")
	}
}

func TestHydrateLocalMCPDescriptorsDefersSchemaWhenDefinitionFileExists(t *testing.T) {
	tempDir := t.TempDir()
	toolDefPath := filepath.Join(tempDir, "query.json")
	toolJSON := `{
		"name": "query",
		"description": "File description",
		"arguments": {
			"type": "object",
			"properties": {
				"sql": {
					"type": "string"
				}
			}
		}
	}`
	if err := os.WriteFile(toolDefPath, []byte(toolJSON), 0644); err != nil {
		t.Fatalf("write tool json: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			McpMetaToolOptions: &agentv1.McpMetaToolOptions{
				Enabled: true,
				McpDescriptors: []*agentv1.McpDescriptor{
					{
						ServerIdentifier: "user-gridex",
						ServerName:       "gridex",
						Tools: []*agentv1.McpToolDescriptor{
							{
								ToolName:        "query",
								Description:     proto.String("Pre-existing client description.\n\nLong second paragraph that should be deferred."),
								DefinitionPath:  proto.String(toolDefPath),
								InputSchemaJson: proto.String(`{"type":"object","properties":{"sql":{"type":"string"}}}`),
							},
						},
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "<description>Pre-existing client description.</description>") {
		t.Fatal("compiled prompt should keep concise first-paragraph summary description")
	}
	if strings.Contains(prompt, "Long second paragraph") {
		t.Fatal("compiled prompt should defer multi-paragraph description when definition_path exists")
	}
	if strings.Contains(prompt, "<input_schema>") {
		t.Fatal("compiled prompt should defer input_schema when definition_path exists on disk")
	}
	if !strings.Contains(prompt, "<definition_path>"+escapePromptXML(toolDefPath)+"</definition_path>") {
		t.Fatal("compiled prompt missing definition_path for deferred MCP tool")
	}
}

func TestMergeLocalAgentRulesMultiLevel(t *testing.T) {
	tempDir := t.TempDir()

	// 1. Root AGENTS.md
	rootRulePath := filepath.Join(tempDir, "AGENTS.md")
	if err := os.WriteFile(rootRulePath, []byte("Root project instructions: Always follow TDD."), 0644); err != nil {
		t.Fatalf("write root AGENTS.md: %v", err)
	}

	// 2. Nested level 2: packages/auth/AGENTS.md with frontmatter
	authDir := filepath.Join(tempDir, "packages", "auth")
	if err := os.MkdirAll(authDir, 0755); err != nil {
		t.Fatalf("mkdir authDir: %v", err)
	}
	authRulePath := filepath.Join(authDir, "AGENTS.md")
	authContent := "---\ndescription: Auth module rules\n---\nAuth instructions: Use RS256 for JWT tokens."
	if err := os.WriteFile(authRulePath, []byte(authContent), 0644); err != nil {
		t.Fatalf("write auth AGENTS.md: %v", err)
	}

	// 3. Nested level 4: services/core/handler/v1/agent.md (case-insensitive)
	handlerDir := filepath.Join(tempDir, "services", "core", "handler", "v1")
	if err := os.MkdirAll(handlerDir, 0755); err != nil {
		t.Fatalf("mkdir handlerDir: %v", err)
	}
	handlerRulePath := filepath.Join(handlerDir, "agent.md")
	if err := os.WriteFile(handlerRulePath, []byte("Handler instructions: Validate all request inputs."), 0644); err != nil {
		t.Fatalf("write handler agent.md: %v", err)
	}

	// 4. Ignored directories: node_modules and .git
	nodeModulesDir := filepath.Join(tempDir, "node_modules", "somepkg")
	if err := os.MkdirAll(nodeModulesDir, 0755); err != nil {
		t.Fatalf("mkdir nodeModulesDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(nodeModulesDir, "AGENTS.md"), []byte("Should be ignored"), 0644); err != nil {
		t.Fatalf("write node_modules AGENTS.md: %v", err)
	}

	gitDir := filepath.Join(tempDir, ".git", "hooks")
	if err := os.MkdirAll(gitDir, 0755); err != nil {
		t.Fatalf("mkdir gitDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(gitDir, "AGENTS.md"), []byte("Should be ignored"), 0644); err != nil {
		t.Fatalf("write .git AGENTS.md: %v", err)
	}

	// 5. Exceeds max depth (> 5): a/b/c/d/e/f/AGENTS.md
	deepDir := filepath.Join(tempDir, "l1", "l2", "l3", "l4", "l5", "l6")
	if err := os.MkdirAll(deepDir, 0755); err != nil {
		t.Fatalf("mkdir deepDir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(deepDir, "AGENTS.md"), []byte("Should be skipped due to depth"), 0644); err != nil {
		t.Fatalf("write deep AGENTS.md: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempDir},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	// Verify rules section presence
	if !strings.Contains(prompt, "<rules>") || !strings.Contains(prompt, "<user_rules") {
		t.Fatal("compiled prompt missing <rules> or <user_rules>")
	}

	// Verify root AGENTS.md
	if !strings.Contains(prompt, "# Project Rule: AGENTS.md (Root Workspace)") {
		t.Fatal("compiled prompt missing Root Workspace header")
	}
	if !strings.Contains(prompt, "Root project instructions: Always follow TDD.") {
		t.Fatal("compiled prompt missing root rule content")
	}

	// Rule của THƯ MỤC CON không còn inline nguyên văn nữa: nó mang ScopedTo nên bị hạ xuống bản
	// chỉ mục (đường dẫn + scope + tóm tắt) để model tự Read khi làm việc trong phạm vi đó.
	// Intent của test vẫn là "phát hiện đa cấp phải tới được model", nên kiểm mục chỉ mục trỏ
	// đúng file và đúng nhãn scope.
	if countDeferredRules(prompt) < 1 {
		t.Fatal("compiled prompt has no deferred rule entry for scoped rules")
	}
	for _, want := range []struct{ path, summary string }{
		{authRulePath, "Project Rule: packages/auth/AGENTS.md (Scope: packages/auth/)"},
		{handlerRulePath, "Project Rule: services/core/handler/v1/agent.md (Scope: services/core/handler/v1/)"},
	} {
		if !strings.Contains(prompt, want.path) {
			t.Fatalf("mục deferred thiếu đường dẫn %s", want.path)
		}
		if !strings.Contains(prompt, want.summary) {
			t.Fatalf("mục deferred thiếu tóm tắt %q", want.summary)
		}
	}
	if strings.Contains(prompt, "Auth instructions: Use RS256 for JWT tokens.") {
		t.Fatal("rule scoped theo thư mục con không được inline nguyên văn")
	}
	if strings.Contains(prompt, "Handler instructions: Validate all request inputs.") {
		t.Fatal("rule scoped sâu không được inline nguyên văn")
	}
	if strings.Contains(prompt, "description: Auth module rules") {
		t.Fatal("compiled prompt should strip frontmatter yaml block")
	}

	// Verify ignored directories are not loaded
	if strings.Contains(prompt, "Should be ignored") {
		t.Fatal("compiled prompt included ignored directory AGENTS.md")
	}

	// Verify deep directory > 5 is skipped
	if strings.Contains(prompt, "Should be skipped due to depth") {
		t.Fatal("compiled prompt included rule exceeding max scan depth")
	}

	// Verify ordering: root trước, rồi tới rule nông hơn, rồi rule sâu hơn. Rule thư mục con giờ
	// là mục chỉ mục nên dò bằng đường dẫn của nó thay vì header inline.
	rootIdx := strings.Index(prompt, "# Project Rule: AGENTS.md (Root Workspace)")
	authIdx := strings.Index(prompt, authRulePath)
	handlerIdx := strings.Index(prompt, handlerRulePath)

	if rootIdx < 0 || authIdx < 0 || handlerIdx < 0 {
		t.Fatalf("rule marker missing: rootIdx=%d, authIdx=%d, handlerIdx=%d", rootIdx, authIdx, handlerIdx)
	}
	if rootIdx > authIdx || authIdx > handlerIdx {
		t.Fatalf("rules ordering incorrect: rootIdx=%d, authIdx=%d, handlerIdx=%d", rootIdx, authIdx, handlerIdx)
	}
}

func TestMergeLocalAgentRulesIgnoresCursorInternalProjectFolderAndHome(t *testing.T) {
	tempWorkspace := t.TempDir()
	workspaceRulePath := filepath.Join(tempWorkspace, "AGENTS.md")
	if err := os.WriteFile(workspaceRulePath, []byte("Workspace rule: valid"), 0644); err != nil {
		t.Fatalf("write workspace rule: %v", err)
	}

	tempHome := t.TempDir()
	fakeCursorProjectFolder := filepath.Join(tempHome, ".cursor", "projects", "d-Admin-Documents-PROJECTS-test")
	if err := os.MkdirAll(fakeCursorProjectFolder, 0755); err != nil {
		t.Fatalf("mkdir fakeCursorProjectFolder: %v", err)
	}

	// Home should not be scanned
	homeRulePath := filepath.Join(tempHome, "AGENTS.md")
	if err := os.WriteFile(homeRulePath, []byte("Home rule: should be ignored"), 0644); err != nil {
		t.Fatalf("write home rule: %v", err)
	}

	// AppData inside home should definitely not be scanned
	appDataDir := filepath.Join(tempHome, "AppData", "Local", "firefox-manager")
	if err := os.MkdirAll(appDataDir, 0755); err != nil {
		t.Fatalf("mkdir appdata: %v", err)
	}
	if err := os.WriteFile(filepath.Join(appDataDir, "AGENTS.md"), []byte("AppData rule: should be ignored"), 0644); err != nil {
		t.Fatalf("write appdata rule: %v", err)
	}

	compiled, err := NewEngine().Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempWorkspace},
				ProjectFolder:  fakeCursorProjectFolder,
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	joined := make([]string, 0, len(compiled.Messages))
	for _, message := range compiled.Messages {
		joined = append(joined, message.Content)
	}
	prompt := strings.Join(joined, "\n")

	if !strings.Contains(prompt, "Workspace rule: valid") {
		t.Fatal("expected workspace rule to be included")
	}
	if strings.Contains(prompt, "Home rule: should be ignored") {
		t.Fatal("home rule should not be included")
	}
	if strings.Contains(prompt, "AppData rule: should be ignored") {
		t.Fatal("AppData rule should not be included")
	}
}

func TestMergeLocalAgentRulesCacheOnlyOnNewUserMessage(t *testing.T) {
	tempWorkspace := t.TempDir()
	workspaceRulePath := filepath.Join(tempWorkspace, "AGENTS.md")
	if err := os.WriteFile(workspaceRulePath, []byte("Version 1 rule"), 0644); err != nil {
		t.Fatalf("write workspace rule: %v", err)
	}

	engine := NewEngine()

	// 1. First call with new user message: scans disk and caches Version 1
	compiled1, err := engine.Compile(CompileInput{
		Mode:                   agentv1.AgentMode_AGENT_MODE_AGENT,
		CurrentUserMessageText: "Hello agent",
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempWorkspace},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile 1: %v", err)
	}
	if !strings.Contains(compiled1.Messages[len(compiled1.Messages)-2].Content, "Version 1 rule") {
		t.Fatal("expected Version 1 rule in compile 1")
	}

	// 2. Modify rule on disk mid-turn (simulating changes while tool calls are running)
	if err := os.WriteFile(workspaceRulePath, []byte("Version 2 rule"), 0644); err != nil {
		t.Fatalf("update workspace rule: %v", err)
	}

	// 3. Second call during tool call (CurrentUserMessageText is empty): should use cache, NOT re-scan
	compiled2, err := engine.Compile(CompileInput{
		Mode: agentv1.AgentMode_AGENT_MODE_AGENT,
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempWorkspace},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile 2: %v", err)
	}
	var c2Text string
	for _, m := range compiled2.Messages {
		c2Text += m.Content + "\n"
	}
	if strings.Contains(c2Text, "Version 2 rule") {
		t.Fatal("tool call step should have used cached rules and not re-scanned disk")
	}
	if !strings.Contains(c2Text, "Version 1 rule") {
		t.Fatal("tool call step should still contain cached Version 1 rule")
	}

	// 4. Third call when user sends a new message: cache is invalidated, picks up Version 2
	compiled3, err := engine.Compile(CompileInput{
		Mode:                   agentv1.AgentMode_AGENT_MODE_AGENT,
		CurrentUserMessageText: "Next user turn",
		RequestContext: &agentv1.RequestContext{
			Env: &agentv1.RequestContextEnv{
				WorkspacePaths: []string{tempWorkspace},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile 3: %v", err)
	}
	var c3Text string
	for _, m := range compiled3.Messages {
		c3Text += m.Content + "\n"
	}
	if !strings.Contains(c3Text, "Version 2 rule") {
		t.Fatal("new user message should invalidate cache and pick up Version 2 rule")
	}
}

func TestSlashCommandAutoInjectsSkillReminder(t *testing.T) {
	tempDir := t.TempDir()
	skillPath := filepath.Join(tempDir, "skills", "brainstorm", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(skillPath, []byte("Brainstorm instructions"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	engine := NewEngine()
	compiled, err := engine.Compile(CompileInput{
		Mode:                   agentv1.AgentMode_AGENT_MODE_AGENT,
		CurrentUserMessageText: "/brainstorm how to design the architecture?",
		RequestContext: &agentv1.RequestContext{
			AgentSkills: []*agentv1.AgentSkill{
				{
					FullPath:    skillPath,
					Description: "Brainstorm skill description",
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("Compile: %v", err)
	}

	var promptText string
	for _, m := range compiled.Messages {
		promptText += m.Content + "\n"
	}

	if !strings.Contains(promptText, "<user_query>") {
		t.Fatal("prompt missing user_query")
	}
	if !strings.Contains(promptText, "⚡ Using skill: brainstorm") {
		t.Fatal("prompt missing expected visual notification: ⚡ Using skill: brainstorm")
	}
	if !strings.Contains(promptText, skillPath) {
		t.Fatal("prompt missing full path to skill file in reminder")
	}
}

func TestSlashCommandSimilarNameDoesNotHijackSkill(t *testing.T) {
	tempDir := t.TempDir()
	skillPath := filepath.Join(tempDir, "skills", "ak-plan", "SKILL.md")
	if err := os.MkdirAll(filepath.Dir(skillPath), 0755); err != nil {
		t.Fatalf("mkdir: %v", err)
	}
	if err := os.WriteFile(skillPath, []byte("Plan skill instructions"), 0644); err != nil {
		t.Fatalf("write: %v", err)
	}

	compile := func(userText string) string {
		t.Helper()
		compiled, err := NewEngine().Compile(CompileInput{
			Mode:                   agentv1.AgentMode_AGENT_MODE_AGENT,
			CurrentUserMessageText: userText,
			RequestContext: &agentv1.RequestContext{
				AgentSkills: []*agentv1.AgentSkill{
					{FullPath: skillPath, Description: "Plan skill description"},
				},
			},
		})
		if err != nil {
			t.Fatalf("Compile: %v", err)
		}
		var text string
		for _, m := range compiled.Messages {
			text += m.Content + "\n"
		}
		return text
	}

	// "/plan" là command builtin của Cursor, không được auto-invoke skill "ak-plan".
	if text := compile("/plan refactor the auth module"); strings.Contains(text, "Using skill: ak-plan") {
		t.Fatal("similar-name builtin command must not hijack ak-* skill")
	}

	// Chỉ invocation tường minh với đúng tên skill mới được nạp.
	if text := compile("/ak-plan refactor the auth module"); !strings.Contains(text, "Using skill: ak-plan") {
		t.Fatal("exact skill name invocation should still load the skill")
	}
}

func TestPruneHistoricalShellOutputs(t *testing.T) {
	// Create a sequence of 8 user turns
	var messages []Message
	for i := 1; i <= 8; i++ {
		// User message
		messages = append(messages, Message{
			Role:    "user",
			Content: fmt.Sprintf("User query turn %d", i),
		})
		// Assistant message with a Shell tool call
		callID := fmt.Sprintf("call_shell_%d", i)
		cmd := fmt.Sprintf("git diff origin/dev -- file%d.go", i)
		argsJSON, _ := json.Marshal(map[string]string{"command": cmd})
		messages = append(messages, Message{
			Role: "assistant",
			ToolCalls: []ToolCallDescriptor{
				{
					ID:   callID,
					Type: "function",
					Function: ToolCallFunctionShape{
						Name:      "Shell",
						Arguments: string(argsJSON),
					},
				},
			},
		})
		// Tool response with 5000 chars of output
		longOutput := strings.Repeat(fmt.Sprintf("diff line %d\n", i), 300)
		messages = append(messages, Message{
			Role:       "tool",
			Name:       "Shell",
			ToolCallID: callID,
			Content:    longOutput,
		})
	}

	pruned := pruneHistoricalShellOutputs(messages, 6)

	// In 8 turns, turns 1 and 2 are > 6 turns older than the latest turn 8 (8 - 6 = 2)
	// Turn 1 tool result should be pruned
	foundTurn1Pruned := false
	for _, m := range pruned {
		if m.ToolCallID == "call_shell_1" {
			if strings.Contains(m.Content, `[Previous shell output of "git diff origin/dev -- file1.go" truncated to save context]`) {
				foundTurn1Pruned = true
			}
		}
	}
	if !foundTurn1Pruned {
		t.Fatalf("expected turn 1 shell output to be pruned to context placeholder, got messages: %+v", pruned)
	}

	// Recent turn 8 tool result should NOT be replaced by the historical placeholder, but truncated by lines/chars filter
	for _, m := range pruned {
		if m.ToolCallID == "call_shell_8" {
			if strings.Contains(m.Content, "[Previous shell output") {
				t.Fatalf("turn 8 is recent and should not be replaced by historical placeholder")
			}
			if !strings.Contains(m.Content, "Output truncated: Total 301 lines") {
				t.Fatalf("turn 8 should have line-based truncation, got: %s", m.Content[:200])
			}
		}
	}
}

func TestBuildRequestContextReplayMessagesDeduplicated(t *testing.T) {
	rc1 := &agentv1.RequestContext{
		Env: &agentv1.RequestContextEnv{
			OsVersion: "win32 10.0.22621",
			Shell:     "bash",
		},
		Rules: []*agentv1.CursorRule{
			{FullPath: "rule1.mdc", Content: "Always be concise."},
		},
	}

	var lastEmittedStatic string

	// Turn 1: should emit static rules and user info
	msgs1 := BuildRequestContextReplayMessagesDeduplicated(rc1, &lastEmittedStatic)
	if len(msgs1) != 1 {
		t.Fatalf("expected 1 message in turn 1, got %d", len(msgs1))
	}
	if !strings.Contains(msgs1[0].Content, "Always be concise.") {
		t.Fatalf("turn 1 missing rule content: %s", msgs1[0].Content)
	}
	if !strings.Contains(msgs1[0].Content, "win32 10.0.22621") {
		t.Fatalf("turn 1 missing os version: %s", msgs1[0].Content)
	}

	// Turn 2 with same rules: should be deduplicated (no duplicate static rules message)
	rc2 := &agentv1.RequestContext{
		Env: &agentv1.RequestContextEnv{
			OsVersion: "win32 10.0.22621",
			Shell:     "bash",
		},
		Rules: []*agentv1.CursorRule{
			{FullPath: "rule1.mdc", Content: "Always be concise."},
		},
	}
	msgs2 := BuildRequestContextReplayMessagesDeduplicated(rc2, &lastEmittedStatic)
	if len(msgs2) != 0 {
		t.Fatalf("expected 0 messages in turn 2 due to deduplication, got %d: %s", len(msgs2), msgs2[0].Content)
	}

	// Turn 3 with modified rule: should emit updated static content
	rc3 := &agentv1.RequestContext{
		Env: &agentv1.RequestContextEnv{
			OsVersion: "win32 10.0.22621",
			Shell:     "bash",
		},
		Rules: []*agentv1.CursorRule{
			{FullPath: "rule1.mdc", Content: "Always be concise and accurate."},
		},
	}
	msgs3 := BuildRequestContextReplayMessagesDeduplicated(rc3, &lastEmittedStatic)
	if len(msgs3) != 1 {
		t.Fatalf("expected 1 message in turn 3 after rule update, got %d", len(msgs3))
	}
	if !strings.Contains(msgs3[0].Content, "Always be concise and accurate.") {
		t.Fatalf("turn 3 missing updated rule content: %s", msgs3[0].Content)
	}
}

// TestBuildRequestContextPutsTaskDataBeforeCapabilityCatalog khoá thứ tự block: catalog năng
// lực (skills/subagents/mcp) phải nằm SAU dữ liệu nhiệm vụ của turn, không chặn giữa rules và
// file đang làm việc.
func TestBuildRequestContextPutsTaskDataBeforeCapabilityCatalog(t *testing.T) {
	requestContext := &agentv1.RequestContext{
		Env: &agentv1.RequestContextEnv{OsVersion: "win32", Shell: "bash", WorkspacePaths: []string{`d:\proj`}},
		Rules: []*agentv1.CursorRule{
			{FullPath: `d:\proj\.cursor\rules\style.mdc`, Content: "Comments in Vietnamese."},
		},
		AgentSkills: []*agentv1.AgentSkill{
			{Description: "Protect prefix cache when editing replay.", FullPath: `d:\proj\.agents\skills\prefix-cache-stability\SKILL.md`},
		},
		FileContents: map[string]string{`d:\proj\src\Row.tsx`: "export const row = 1;\n"},
	}

	messages := BuildRequestContextReplayMessages(requestContext)
	if len(messages) != 1 {
		t.Fatalf("expected 1 request-context message, got %d", len(messages))
	}
	content := messages[0].Content
	for _, required := range []string{"<rules>", "<current_file_contents>", "<agent_skills>"} {
		if !strings.Contains(content, required) {
			t.Fatalf("missing block %s:\n%s", required, content)
		}
	}
	rulesAt := strings.Index(content, "<rules>")
	taskAt := strings.Index(content, "<current_file_contents>")
	catalogAt := strings.Index(content, "<agent_skills>")
	if !(rulesAt < taskAt && taskAt < catalogAt) {
		t.Fatalf("expected rules -> task data -> catalog, got rules=%d task=%d catalog=%d", rulesAt, taskAt, catalogAt)
	}
}

func TestSummarizeMCPToolDescriptionPreservesUTF8(t *testing.T) {
	desc := strings.Repeat("Tiếng Việt có dấu — ", 15)
	got := summarizeMCPToolDescription(desc, 40)
	if !utf8.ValidString(got) {
		t.Fatalf("summarizeMCPToolDescription produced invalid UTF-8: %q", got)
	}
	if !strings.HasSuffix(got, "...") {
		t.Fatalf("expected ellipsis suffix, got %q", got)
	}
}
