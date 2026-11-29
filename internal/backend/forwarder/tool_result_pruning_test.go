package forwarder

import (
	"encoding/json"
	"strings"
	"testing"

	"google.golang.org/protobuf/encoding/protojson"

	"cursor/gen/agentv1"
	modeladapter "cursor/internal/backend/agent/model"
)

func TestPruneToolResultToolCallJSONStripsFullFileContents(t *testing.T) {
	rawInput := []byte(`{
		"editToolCall": {
			"args": {"path": "main.go"},
			"result": {
				"success": {
					"path": "main.go",
					"linesAdded": 2,
					"linesRemoved": 1,
					"diffString": "@@ -1,3 +1,4 @@\n-old\n+new1\n+new2\n",
					"beforeFullFileContent": "package main\n\nfunc main() {\n\told()\n}\n",
					"afterFullFileContent": "package main\n\nfunc main() {\n\tnew1()\n\tnew2()\n}\n",
					"message": "File edited successfully"
				}
			}
		}
	}`)

	pruned := pruneToolResultToolCallJSON("PatchEdit", rawInput)
	prunedStr := string(pruned)

	if strings.Contains(prunedStr, "beforeFullFileContent") {
		t.Fatalf("pruned payload still contains beforeFullFileContent: %s", prunedStr)
	}
	if strings.Contains(prunedStr, "afterFullFileContent") {
		t.Fatalf("pruned payload still contains afterFullFileContent: %s", prunedStr)
	}
	if !strings.Contains(prunedStr, "diffString") {
		t.Fatalf("pruned payload lost diffString: %s", prunedStr)
	}
	if !strings.Contains(prunedStr, "File edited successfully") {
		t.Fatalf("pruned payload lost message: %s", prunedStr)
	}

	var parsed map[string]any
	if err := json.Unmarshal(pruned, &parsed); err != nil {
		t.Fatalf("failed to parse pruned json: %v", err)
	}
	editCall, _ := parsed["editToolCall"].(map[string]any)
	result, _ := editCall["result"].(map[string]any)
	success, _ := result["success"].(map[string]any)

	if _, exists := success["beforeFullFileContent"]; exists {
		t.Errorf("success object should not have beforeFullFileContent")
	}
	if _, exists := success["afterFullFileContent"]; exists {
		t.Errorf("success object should not have afterFullFileContent")
	}
	if diff, ok := success["diffString"].(string); !ok || !strings.Contains(diff, "@@") {
		t.Errorf("diffString was not preserved properly: %v", success["diffString"])
	}
}

func TestPruneToolResultToolCallJSONComputesDiffIfMissing(t *testing.T) {
	rawInput := []byte(`{
		"editToolCall": {
			"result": {
				"success": {
					"path": "test.txt",
					"beforeFullFileContent": "line 1\nline 2\n",
					"afterFullFileContent": "line 1\nline 2 modified\n"
				}
			}
		}
	}`)

	pruned := pruneToolResultToolCallJSON("Edit", rawInput)
	prunedStr := string(pruned)

	if strings.Contains(prunedStr, "beforeFullFileContent") || strings.Contains(prunedStr, "afterFullFileContent") {
		t.Fatalf("full file content fields not stripped: %s", prunedStr)
	}
	if !strings.Contains(prunedStr, "diffString") {
		t.Fatalf("diffString was not computed when missing: %s", prunedStr)
	}
}

func TestPruneToolResultToolCallJSONLeavesNonEditToolsUntouched(t *testing.T) {
	rawInput := []byte(`{"readResult": {"content": "some content"}}`)
	pruned := pruneToolResultToolCallJSON("Read", rawInput)
	if string(pruned) != string(rawInput) {
		t.Fatalf("non-edit tool payload unexpectedly modified: %s", string(pruned))
	}
}

func TestPruneToolResultToolCallJSONTruncatesLargeShellOutput(t *testing.T) {
	hugeStdout := strings.Repeat("a", 50*1024)
	rawInput, _ := json.Marshal(map[string]any{
		"shellToolCall": map[string]any{
			"result": map[string]any{
				"stdout": hugeStdout,
			},
		},
	})
	pruned := pruneToolResultToolCallJSON("Shell", rawInput)
	if len(pruned) >= len(rawInput) {
		t.Fatalf("expected shell output to be truncated: before=%d, after=%d", len(rawInput), len(pruned))
	}
	var parsed map[string]any
	if err := json.Unmarshal(pruned, &parsed); err != nil {
		t.Fatalf("unmarshal error: %v", err)
	}
	shellCall, _ := parsed["shellToolCall"].(map[string]any)
	result, _ := shellCall["result"].(map[string]any)
	stdout, _ := result["stdout"].(string)
	if !strings.Contains(stdout, "omitted") {
		t.Fatalf("expected middle truncation notice in stdout, got: %s", stdout[:100])
	}
}

func TestLimitProjectedToolResultReplayTruncatesAndPrunesLsOutput(t *testing.T) {
	hugeTree := strings.Repeat("{\"path\": \"/some/deep/file.go\"},\n", 1000) // ~32KB
	truncated := limitProjectedToolResultReplay("Ls", hugeTree, "", false, false)
	if len(truncated) > projectedLsReplayLimit+500 {
		t.Fatalf("expected Ls output truncated to ~%d bytes, got %d", projectedLsReplayLimit, len(truncated))
	}
	if !strings.Contains(truncated, "omitted") {
		t.Fatalf("expected middle truncation notice in Ls output, got: %s", truncated[:200])
	}

	prunedHistorical := limitProjectedToolResultReplay("Ls", hugeTree, "", false, true)
	expectedPlaceholder := "[Previous directory listing truncated to save context]"
	if prunedHistorical != expectedPlaceholder {
		t.Fatalf("expected historical Ls output pruned to %q, got %q", expectedPlaceholder, prunedHistorical)
	}
}

func TestLimitProjectedToolResultReplayPreservesGrepAtNextTurnAndPrunesAtDistance2(t *testing.T) {
	grepMatches := strings.Repeat("{\"line\": 10, \"match\": \"some code matching pattern here\"},\n", 300) // ~17KB
	// Active turn (historical = false): should preserve full matches up to 32KB so AI never misses code search results
	active := limitProjectedToolResultReplay("Grep", grepMatches, "", false, false)
	if len(active) < 15000 {
		t.Fatalf("expected active Grep to retain full matches, got len=%d", len(active))
	}

	rawToolCall, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-grep-1",
		"tool_name":    "Grep",
		"tool_call": map[string]any{
			"grepToolCall": map[string]any{
				"args": map[string]any{
					"pattern": "test",
				},
			},
		},
	})
	rawToolResult, _ := json.Marshal(map[string]any{
		"tool_name":    "Grep",
		"tool_call_id": "call-grep-1",
		"result_text":  grepMatches,
		"arguments":    `{"pattern":"test"}`,
	})
	entryCall := HistoryEntry{Seq: 1, TurnSeq: 1, Role: "assistant", Kind: "tool_call", Payload: rawToolCall}
	entryResult := HistoryEntry{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", Payload: rawToolResult}

	// Scenario A: Currently at Turn 2 (NextTurnSeq = 3, currentTurnSeq = 2).
	// Turn 1's Grep has distance = 2 - 1 = 1 (< 2). It should be PRESERVED so Turn 2 can use Turn 1's search!
	convTurn2 := &ConversationFile{
		NextTurnSeq: 3,
		Entries: []HistoryEntry{
			entryCall,
			entryResult,
		},
	}
	projector := NewHistoryProjector()
	msgsTurn2, err := projector.ProjectPromptReplay(convTurn2)
	if err != nil {
		t.Fatalf("ProjectPromptReplay failed: %v", err)
	}
	if len(msgsTurn2) < 2 || strings.Contains(msgsTurn2[1].Content, "Previous grep output") {
		t.Fatalf("Turn 1 Grep should be preserved at Turn 2, got: %+v", msgsTurn2)
	}

	// Scenario B: Currently at Turn 3 (NextTurnSeq = 4, currentTurnSeq = 3).
	// Turn 1's Grep has distance = 3 - 1 = 2 (>= 2). It should now be PRUNED to save context!
	convTurn3 := &ConversationFile{
		NextTurnSeq: 4,
		Entries: []HistoryEntry{
			entryCall,
			entryResult,
		},
	}
	msgsTurn3, err := projector.ProjectPromptReplay(convTurn3)
	if err != nil {
		t.Fatalf("ProjectPromptReplay failed: %v", err)
	}
	if len(msgsTurn3) < 2 || !strings.Contains(msgsTurn3[1].Content, "Previous grep output truncated to save context") {
		t.Fatalf("Turn 1 Grep should be pruned at Turn 3, got: %+v", msgsTurn3)
	}
}

// Skill contract phải tồn tại đủ lâu để model hoàn thành task cần skill. Trước đây nó bị
// xoá VÔ ĐIỀU KIỆN ngay khi turn đóng (hai chỗ cùng quyết định), khiến hợp đồng skill biến
// mất giữa chừng task. Giờ quyết định prune nằm ở một chỗ duy nhất và có gate khoảng cách.
func TestProjectPromptReplayPrunesSkillReadByDistanceOnly(t *testing.T) {
	skillContent := "---\nname: ak-debug\ndescription: Debug misbehaving code\n---\n" + strings.Repeat("# Step details and rules\n", 200) // ~5KB
	rawCall, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-skill-1",
		"tool_name":    "Read",
		"tool_call": map[string]any{
			"readToolCall": map[string]any{"args": map[string]any{"path": ".agents/skills/ak-debug/SKILL.md"}},
		},
	})
	rawResult, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-skill-1",
		"tool_name":    "Read",
		"arguments":    `{"path":".agents/skills/ak-debug/SKILL.md"}`,
		"result_text":  skillContent,
	})
	entries := []HistoryEntry{
		{Seq: 1, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-skill-1", Payload: rawCall},
		{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-skill-1", Payload: rawResult},
	}
	projector := NewHistoryProjector()

	// Turn 2: turnDistance = 1 (< skillReadPruneTurnDistance) -> hợp đồng skill còn nguyên.
	convAdjacent := &ConversationFile{NextTurnSeq: 3, Entries: append([]HistoryEntry(nil), entries...)}
	adjacent, err := projector.ProjectPromptReplay(convAdjacent)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() error = %v", err)
	}
	if len(adjacent) < 2 || !strings.Contains(adjacent[1].Content, "ak-debug") {
		t.Fatalf("recent skill read must survive the next turn, got: %+v", adjacent)
	}

	// Turn 3: turnDistance = 2 -> mới tới lúc được phép omit.
	convDistant := &ConversationFile{NextTurnSeq: 4, Entries: append([]HistoryEntry(nil), entries...)}
	distant, err := projector.ProjectPromptReplay(convDistant)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() error = %v", err)
	}
	if len(distant) < 2 || distant[1].Content != "[Previous skill instructions omitted to save context]" {
		t.Fatalf("distant skill read should be omitted, got: %+v", distant)
	}
}

// TestProjectPromptReplayKeepsTaskFileReadWithinWindow: file nằm trong vòng làm việc (được user
// attach hoặc bị edit) dùng ngưỡng prune dài hơn (12 turn / 24 tool result) thay vì 4/8, nên ở
// khoảng cách 5 nó vẫn nguyên vẹn. Đây là fix cho snapshot: model mất tới 4 lần nhìn thấy file
// đang refactor và đành trả về kế hoạch thay vì code.
func TestProjectPromptReplayKeepsTaskFileReadWithinWindow(t *testing.T) {
	fileContent := strings.Repeat("export const row = 1;\n", 300) // ~7.8KB > 2000
	rawCall, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-read-1",
		"tool_name":    "Read",
		"tool_call": map[string]any{
			"readToolCall": map[string]any{"args": map[string]any{"path": "src/Row.tsx"}},
		},
	})
	rawResult, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-read-1",
		"tool_name":    "Read",
		"arguments":    `{"path":"src/Row.tsx"}`,
		"result_text":  fileContent,
	})
	// Cùng turn có một PatchEdit trên chính path đó -> path thuộc vòng tác vụ.
	rawEditResult, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-edit-1",
		"tool_name":    "PatchEdit",
		"arguments":    `{"path":"src/Row.tsx","old_string":"a","new_string":"b"}`,
		"result_text":  `{"success":{"path":"src/Row.tsx","diff_string":"@@ -1 +1 @@"}}`,
	})
	entries := []HistoryEntry{
		{Seq: 1, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-1", Payload: rawCall},
		{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-1", Payload: rawResult},
		{Seq: 3, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-edit-1", Payload: rawEditResult},
	}
	projector := NewHistoryProjector()

	// currentTurnSeq = 6 => turnDistance 5: file nhiệm vụ còn sống, file khám phá thì không.
	turnOneEntries := append([]HistoryEntry(nil), entries...)
	rawOtherCall, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-read-2",
		"tool_name":    "Read",
		"tool_call": map[string]any{
			"readToolCall": map[string]any{"args": map[string]any{"path": "src/Scratch.tsx"}},
		},
	})
	rawOtherResult, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-read-2",
		"tool_name":    "Read",
		"arguments":    `{"path":"src/Scratch.tsx"}`,
		"result_text":  strings.Repeat("scratch line\n", 400),
	})
	turnOneEntries = append(turnOneEntries,
		HistoryEntry{Seq: 4, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-2", Payload: rawOtherCall},
		HistoryEntry{Seq: 5, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-2", Payload: rawOtherResult},
	)
	messages, err := projector.ProjectPromptReplay(&ConversationFile{NextTurnSeq: 6, Entries: turnOneEntries})
	if err != nil {
		t.Fatalf("ProjectPromptReplay() error = %v", err)
	}
	if len(messages) < 4 {
		t.Fatalf("expected 4 replay messages, got %d", len(messages))
	}
	if !strings.Contains(messages[1].Content, "export const row") {
		t.Fatalf("task-file read should stay at distance 5, got: %s", truncateForTest(messages[1].Content))
	}
	if !strings.Contains(messages[3].Content, "Previous Read of") {
		t.Fatalf("exploration read should be pruned at distance, got: %s", truncateForTest(messages[3].Content))
	}
}

// TestProjectPromptReplayPrunesTaskFileBeyondWindow khoá bất biến mà bản miễn-dịch-vĩnh-viễn
// không có: file nhiệm vụ cũng phải phân rã. Nếu không, mỗi file từng chạm tới trong một session
// dài sẽ giữ nguyên nội dung tới hết session (50 file ~ 400KB tool-result đóng băng).
func TestProjectPromptReplayPrunesTaskFileBeyondWindow(t *testing.T) {
	path := "src/Row.tsx"
	readCall, err := json.Marshal(map[string]any{
		"tool_call_id": "call-read-1",
		"tool_name":    "Read",
		"tool_call":    map[string]any{"readToolCall": map[string]any{"args": map[string]any{"path": path}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	// projector bỏ tool_result mồ côi nên fixture phải có tool_call tương ứng.
	entries := []HistoryEntry{
		{Seq: 1, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-1", Payload: readCall},
		{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-1", Payload: mustMarshalReadResult(t, "call-read-1", path, strings.Repeat("export const row = 1;\n", 300))},
		{Seq: 3, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-edit-1", Payload: mustMarshalEditResult(t, path)},
	}
	projector := NewHistoryProjector()

	// Vừa trong cửa sổ: currentTurnSeq = 1 + taskFilePruneTurnDistance -> còn giữ.
	inside, err := projector.ProjectPromptReplay(&ConversationFile{
		NextTurnSeq: taskFilePruneTurnDistance + 1,
		Entries:     append([]HistoryEntry(nil), entries...),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(inside) < 2 || !strings.Contains(inside[1].Content, "export const row") {
		t.Fatalf("task file read must survive inside the window, got: %+v", inside)
	}

	// Quá cửa sổ: phải thành stub.
	beyond, err := projector.ProjectPromptReplay(&ConversationFile{
		NextTurnSeq: taskFilePruneTurnDistance + 2,
		Entries:     append([]HistoryEntry(nil), entries...),
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(beyond) < 2 || !strings.Contains(beyond[1].Content, "Previous Read of") {
		t.Fatalf("task file read must decay past the window, got: %s", truncateForTest(beyond[1].Content))
	}
}

// TestProjectPromptReplayNeverUnPrunesOnLaterTurnEdit là test quyết định cho bất biến monotonic
// (bản trước vacuous: entry thêm vào có TurnSeq == currentTurnSeq nên bị chính hàm dẫn xuất loại
// ở cả hai lượt chiếu). Ở đây edit cùng path nằm ở turn 3, RÕ RÀNG thuộc tập dẫn xuất của lượt
// chiếu sau, và Read của turn 1 đã bị stub từ trước -> projection cũ không được phép thay đổi.
// Đảo dấu quan hệ "candidate.turnSeq <= entryTurnSeq" sẽ làm test này fail.
func TestProjectPromptReplayNeverUnPrunesOnLaterTurnEdit(t *testing.T) {
	path := "src/Scratch.tsx"
	readCall := mustMarshalReadCall(t, "call-read-1", path)
	readEntry := HistoryEntry{Seq: 1, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-1", Payload: readCall}
	readResult := HistoryEntry{Seq: 2, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-1", Payload: mustMarshalReadResult(t, "call-read-1", path, strings.Repeat("scratch line\n", 400))}
	projector := NewHistoryProjector()

	before, err := projector.ProjectPromptReplay(&ConversationFile{
		NextTurnSeq: 6,
		Entries:     []HistoryEntry{readEntry, readResult},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(before) < 2 || !strings.Contains(before[1].Content, "Previous Read of") {
		t.Fatalf("fixture must start as a stub, got: %s", truncateForTest(before[1].Content))
	}

	// Edit ở turn 3 (nhỏ hơn currentTurnSeq = 6 nên chắc chắn thuộc tập dẫn xuất) trên đúng
	// path đã bị stub: không được phép un-prune message của turn 1.
	afterEntries := append([]HistoryEntry{readEntry, readResult},
		HistoryEntry{Seq: 3, TurnSeq: 3, Role: "tool", Kind: "tool_result", ToolCallID: "call-edit-1", Payload: mustMarshalEditResult(t, path)},
	)
	after, err := projector.ProjectPromptReplay(&ConversationFile{NextTurnSeq: 6, Entries: afterEntries})
	if err != nil {
		t.Fatal(err)
	}
	if after[1].Content != before[1].Content {
		t.Fatalf("an edit at turn 3 un-pruned the turn-1 read (prefix cache would break):\nbefore=%s\nafter=%s",
			truncateForTest(before[1].Content), truncateForTest(after[1].Content))
	}
	// Read ở CÙNG turn với edit (turn 3) thì được giữ: quyết định chỉ nhìn dữ liệu <= turn nó.
	sameTurn, err := projector.ProjectPromptReplay(&ConversationFile{
		NextTurnSeq: 6,
		Entries: []HistoryEntry{
			{Seq: 1, TurnSeq: 3, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-9", Payload: mustMarshalReadCall(t, "call-read-9", path)},
			{Seq: 2, TurnSeq: 3, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-9", Payload: mustMarshalReadResult(t, "call-read-9", path, strings.Repeat("scratch line\n", 400))},
			{Seq: 3, TurnSeq: 3, Role: "tool", Kind: "tool_result", ToolCallID: "call-edit-1", Payload: mustMarshalEditResult(t, path)},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(sameTurn) < 2 || !strings.Contains(sameTurn[1].Content, "scratch line") {
		t.Fatalf("read in the same turn as the edit must keep the extended window, got: %+v", sameTurn)
	}
}

// TestTaskFilePathsMatch chặn over-match basename: bảo vệ "Row.tsx" từng vô tình bảo vệ luôn
// src/Row.tsx, frontend/Row.tsx, tests/Row.tsx (index.tsx, types.go, main.go còn tệ hơn).
func TestTaskFilePathsMatch(t *testing.T) {
	for _, testCase := range []struct {
		candidate string
		path      string
		want      bool
	}{
		{candidate: "src/row.tsx", path: "src/row.tsx", want: true},
		{candidate: "src/row.tsx", path: "c:/proj/src/row.tsx", want: true},
		{candidate: "frontend/src/row.tsx", path: "src/row.tsx", want: true},
		// Basname trần không được khớp ngược xuống file có thư mục.
		{candidate: "row.tsx", path: "src/row.tsx", want: false},
		{candidate: "src/row.tsx", path: "row.tsx", want: false},
		// Biên segment: "row.tsx" không được khớp "crow.tsx".
		{candidate: "src/row.tsx", path: "tests/approw.tsx", want: false},
	} {
		if got := taskFilePathsMatch(testCase.candidate, testCase.path); got != testCase.want {
			t.Fatalf("taskFilePathsMatch(%q, %q) = %t want %t", testCase.candidate, testCase.path, got, testCase.want)
		}
	}
}

// TestExtractAttachedFilePaths chứng minh bộ đếm đường dẫn cấu trúc: đọc key thật của
// fileContents (hai kiểu casing history), lấy path trong selected_context.files, và KHÔNG bao giờ
// khớp nhầm vào chữ "fileContents" nằm bên trong thân file.
func TestExtractAttachedFilePaths(t *testing.T) {
	body := "const note = \"fileContents is just text here\";\nexport const row = 1;\n"
	camel, err := protojson.Marshal(&agentv1.RequestContext{FileContents: map[string]string{
		"c:/proj/src/Row.tsx": body,
		"c:/proj/src/Ok.ts":   body,
	}})
	if err != nil {
		t.Fatal(err)
	}
	got := extractAttachedFilePaths(camel)
	if strings.Join(got, "|") != "c:/proj/src/Row.tsx|c:/proj/src/Ok.ts" &&
		strings.Join(got, "|") != "c:/proj/src/Ok.ts|c:/proj/src/Row.tsx" {
		t.Fatalf("unexpected paths from camelCase payload: %v", got)
	}

	snake := []byte(`{"file_contents":{"a.ts":"x","b.ts":"y"},"rules":[{"content":"fileContents"}]}`)
	snakePaths := extractAttachedFilePaths(snake)
	if len(snakePaths) != 2 || snakePaths[0] != "a.ts" || snakePaths[1] != "b.ts" {
		t.Fatalf("snake_case payload wrong: %v", snakePaths)
	}

	relative := []byte(`{"text":"hi","selected_context":{"files":[{"path":"src/A.tsx","content":"_body_"},{"relativePath":"src/B.tsx","extra":{"nested":{"deep":1}}},{"content":"no path here"}],"cursor_commands":[{"name":"ignored"}]}}`)
	relPaths := extractAttachedFilePaths(relative)
	if len(relPaths) != 2 || relPaths[0] != "src/A.tsx" || relPaths[1] != "src/B.tsx" {
		t.Fatalf("selected_context.files paths wrong: %v", relPaths)
	}

	// Payload rác/không phải object phải trả rỗng thay vì panic.
	if len(extractAttachedFilePaths([]byte(`[1,2,3]`))) != 0 || len(extractAttachedFilePaths(nil)) != 0 ||
		len(extractAttachedFilePaths([]byte(`{"fileContents":`))) != 0 {
		t.Fatal("malformed payload must yield no paths, not a panic")
	}
}

// TestProjectPromptReplayDoesNotProtectStaleAttachment khoá taskFileProtectionTurnSpan: một file
// được attach ở turn 1 KHÔNG được coi là "đang làm việc" ở turn 16. Nếu bỏ điều kiện span thì
// entry này được bảo vệ vĩnh viễn và test fail (đã kiểm chứng bằng mutation).
func TestProjectPromptReplayDoesNotProtectStaleAttachment(t *testing.T) {
	body := strings.Repeat("export const stale = 1;\n", 300)
	requestContext, err := protojson.Marshal(&agentv1.RequestContext{FileContents: map[string]string{
		"src/Stale.tsx": body,
	}})
	if err != nil {
		t.Fatal(err)
	}
	entries := []HistoryEntry{
		{Seq: 1, TurnSeq: 1, Kind: "request_context", Role: "user", Payload: requestContext},
		{Seq: 2, TurnSeq: 16, Role: "assistant", Kind: "tool_call", ToolCallID: "call-read-1", Payload: mustMarshalReadCall(t, "call-read-1", "src/Stale.tsx")},
		{Seq: 3, TurnSeq: 16, Role: "tool", Kind: "tool_result", ToolCallID: "call-read-1", Payload: mustMarshalReadResult(t, "call-read-1", "src/Stale.tsx", body)},
	}
	// currentTurnSeq = 21: Read ở turn 16 có turnDistance 5 -> vượt ngưỡng mặc định (4) nhưng
	// vẫn dưới ngưỡng file nhiệm vụ (12). Lần chạm ở turn 1 đã ngoài span 12 -> phải stub.
	messages, err := NewHistoryProjector().ProjectPromptReplay(&ConversationFile{NextTurnSeq: 21, Entries: entries})
	if err != nil {
		t.Fatal(err)
	}
	// msg[0] = blob request_context, msg[1] = tool_call rỗng, msg[2] = result cua Read.
	if len(messages) < 3 {
		t.Fatalf("expected 3 replay messages, got %d", len(messages))
	}
	if !strings.Contains(messages[2].Content, "Previous Read of") {
		t.Fatalf("stale attachment must be stubbed, got: %s", truncateForTest(messages[2].Content))
	}
}

func mustMarshalReadCall(t *testing.T, callID string, path string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_call_id": callID,
		"tool_name":    "Read",
		"tool_call":    map[string]any{"readToolCall": map[string]any{"args": map[string]any{"path": path}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// mustMarshalReadResult dựng payload tool_result của Read đúng định dạng history lưu (callID khớp entry).
func mustMarshalReadResult(t *testing.T, callID string, path string, content string) json.RawMessage {
	t.Helper()
	payload, err := json.Marshal(map[string]any{
		"tool_call_id": callID,
		"tool_name":    "Read",
		"arguments":    `{"path":"` + path + `"}`,
		"result_text":  content,
	})
	if err != nil {
		t.Fatal(err)
	}
	return payload
}

// truncateForTest giữ mẫu nội dung ngắn khi in lỗi để debug test dễ đọc.
func truncateForTest(content string) string {
	if len(content) <= 160 {
		return content
	}
	return content[:160] + "…"
}

// TestProjectPromptReplayKeepsAttachedTaskFileRead đi hết đường thật: entry request_context do
// protojson marshal (đúng như service persist) phải được pre-filter + decode đủ để Read của file
// user attach không bị stub hoá ở khoảng cách lớn.
func TestProjectPromptReplayKeepsAttachedTaskFileRead(t *testing.T) {
	const attachedPath = `C:\proj\src\Attached.tsx`
	rawCall, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-attached",
		"tool_name":    "Read",
		"tool_call": map[string]any{
			"readToolCall": map[string]any{"args": map[string]any{"path": attachedPath}},
		},
	})
	rawResult, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-attached",
		"tool_name":    "Read",
		"arguments":    `{"path":"` + strings.ReplaceAll(attachedPath, `\`, `\\`) + `"}`,
		"result_text":  strings.Repeat("attached line of source\n", 300),
	})
	requestContextPayload, err := protojson.Marshal(&agentv1.RequestContext{
		FileContents: map[string]string{attachedPath: "attached line of source\n"},
	})
	if err != nil {
		t.Fatalf("marshal request context: %v", err)
	}
	conversation := &ConversationFile{
		NextTurnSeq: 8,
		Entries: []HistoryEntry{
			{Seq: 1, TurnSeq: 1, Role: "system", Kind: "request_context", Payload: requestContextPayload},
			{Seq: 2, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: "call-attached", Payload: rawCall},
			{Seq: 3, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: "call-attached", Payload: rawResult},
		},
	}
	messages, err := NewHistoryProjector().ProjectPromptReplay(conversation)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() error = %v", err)
	}
	var seen bool
	for _, message := range messages {
		if strings.TrimSpace(message.Role) == "tool" {
			seen = true
			if !strings.Contains(message.Content, "attached line of source") {
				t.Fatalf("attached task file read was stubbed: %s", truncateForTest(message.Content))
			}
		}
	}
	if !seen {
		t.Fatalf("no tool replay message produced: %+v", messages)
	}
}

func mustMarshalEditResult(t *testing.T, path string) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(map[string]any{
		"tool_call_id": "call-edit-2",
		"tool_name":    "PatchEdit",
		"arguments":    `{"path":"` + path + `"}`,
		"result_text":  `{"success":{"path":"` + path + `","diff_string":"@@ -1 +1 @@"}}`,
	})
	if err != nil {
		t.Fatalf("marshal edit result: %v", err)
	}
	return raw
}

func TestPruneToolResultToolCallJSONCapsOversizedDiffString(t *testing.T) {
	hugeDiff := strings.Repeat("+added line\n", 2000) // ~24KB > 8KB limit
	rawInput, _ := json.Marshal(map[string]any{
		"editToolCall": map[string]any{
			"args": map[string]any{"path": "big.go"},
			"result": map[string]any{
				"success": map[string]any{
					"path":       "big.go",
					"diffString": hugeDiff,
				},
			},
		},
	})
	pruned := pruneToolResultToolCallJSON("PatchEdit", rawInput)
	var parsed map[string]any
	if err := json.Unmarshal(pruned, &parsed); err != nil {
		t.Fatalf("unmarshal pruned json: %v", err)
	}
	editCall, _ := parsed["editToolCall"].(map[string]any)
	result, _ := editCall["result"].(map[string]any)
	success, _ := result["success"].(map[string]any)
	diffStr, _ := success["diffString"].(string)
	if len(diffStr) > projectedPatchEditReplayLimit {
		t.Fatalf("expected oversized diffString capped <= %d bytes, got %d", projectedPatchEditReplayLimit, len(diffStr))
	}
	if !strings.Contains(diffStr, "truncated: Edit result exceeded") {
		t.Fatalf("expected truncation notice in capped diffString, got: %s", diffStr)
	}
}

func TestLimitProjectedToolResultReplayCapsReadAndPatchEditAtSourceLimits(t *testing.T) {
	hugeRead := strings.Repeat("line of source code\n", 3000) // ~60KB
	readReplay := limitProjectedToolResultReplay("Read", hugeRead, "", false, false)
	if len(readReplay) > projectedReadReplayLimit {
		t.Fatalf("Read replay len = %d, want <= %d", len(readReplay), projectedReadReplayLimit)
	}

	hugeDiff := strings.Repeat("+new line\n", 2000) // ~20KB
	editPayload, _ := json.Marshal(map[string]any{
		"success": map[string]any{
			"diff_string": hugeDiff,
		},
	})
	editReplay := limitProjectedToolResultReplay("PatchEdit", string(editPayload), "", false, false)
	if len(editReplay) > projectedPatchEditReplayLimit+256 {
		t.Fatalf("PatchEdit replay len = %d, want <= %d", len(editReplay), projectedPatchEditReplayLimit+256)
	}
}

// TestProjectPromptReplayKeepsPreviousTurnResultsAndDecaysByTurnAge là hợp đồng phân rã mới:
// chỉ TUỔI THEO TURN quyết định stub, không quyết theo số lượng result đã đóng.
//
// Lý do đổi: luật cũ dùng `turnDistance >= N || toolCallDistance >= M`, mà toolCallDistance là
// hạng của entry trong tập result lịch sử, nên một turn dài tự xoá chính mình ngay khi turn kế
// bắt đầu. Đo trên conversation thật 6026ab9f: request đầu turn 2 mất 63.823 token bằng chứng của
// turn 1, cache hit rơi từ 98,2% xuống 29,3%.
func TestProjectPromptReplayKeepsPreviousTurnResultsAndDecaysByTurnAge(t *testing.T) {
	entries := make([]HistoryEntry, 0, 24)
	seq := int64(1)
	for i := 0; i < 10; i++ {
		callID := "call-" + string(rune('a'+i))
		toolName := "Read"
		args := `{"path":"file_` + string(rune('a'+i)) + `.go"}`
		content := strings.Repeat("code line\n", 300) // ~3KB > 2000
		if i == 0 {
			toolName = "Shell"
			args = `{"command":"go test ./..."}`
		}
		rawCall, _ := json.Marshal(map[string]any{
			"tool_call_id": callID,
			"tool_name":    toolName,
			"tool_call": map[string]any{
				"readToolCall": map[string]any{"args": map[string]any{"path": "file.go"}},
			},
		})
		rawResult, _ := json.Marshal(map[string]any{
			"tool_call_id": callID,
			"tool_name":    toolName,
			"arguments":    args,
			"result_text":  content,
		})
		entries = append(entries,
			HistoryEntry{Seq: seq, TurnSeq: 1, Role: "assistant", Kind: "tool_call", ToolCallID: callID, Payload: rawCall},
			HistoryEntry{Seq: seq + 1, TurnSeq: 1, Role: "tool", Kind: "tool_result", ToolCallID: callID, Payload: rawResult},
		)
		seq += 2
	}
	projector := NewHistoryProjector()

	assertAllVerbatim := func(messages []modeladapter.Message, label string) {
		for index, message := range messages {
			if strings.Contains(message.Content, "truncated to save context") ||
				strings.Contains(message.Content, "omitted to save context") {
				t.Fatalf("%s: result đã bị stub tại index %d: %s", label, index, message.Content)
			}
		}
	}

	// Biên turn: turn 2 vừa bắt đầu (NextTurnSeq=3 -> currentTurnSeq=2, turnDistance=1).
	// 10 result của turn 1 phải còn nguyên văn — đây chính là cái bị mất ở production.
	convTurn2 := &ConversationFile{NextTurnSeq: 3, Entries: append([]HistoryEntry(nil), entries...)}
	msgsBefore, err := projector.ProjectPromptReplay(convTurn2)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() error = %v", err)
	}
	assertAllVerbatim(msgsBefore, "turn 2 (turnDistance=1)")

	// Chưa tới ngưỡng 4 turn thì vẫn nguyên văn.
	convTurn4 := &ConversationFile{NextTurnSeq: 5, Entries: append([]HistoryEntry(nil), entries...)}
	msgsTurn4, err := projector.ProjectPromptReplay(convTurn4)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() turn 4 error = %v", err)
	}
	assertAllVerbatim(msgsTurn4, "turn 4 (turnDistance=3)")

	// Đủ 4 turn thì Shell và Read mới phân rã.
	convTurn5 := &ConversationFile{NextTurnSeq: 6, Entries: append([]HistoryEntry(nil), entries...)}
	msgsTurn5, err := projector.ProjectPromptReplay(convTurn5)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() turn 5 error = %v", err)
	}
	if len(msgsTurn5) < 4 {
		t.Fatalf("cần ít nhất 4 message để kiểm stub, nhận %d", len(msgsTurn5))
	}
	if !strings.Contains(msgsTurn5[1].Content, "Previous shell output") {
		t.Fatalf("Shell ở turnDistance=4 phải stub, nhận: %s", msgsTurn5[1].Content)
	}
	if !strings.Contains(msgsTurn5[3].Content, `Previous Read of "file_b.go"`) {
		t.Fatalf("Read ở turnDistance=4 phải stub, nhận: %s", msgsTurn5[3].Content)
	}

	// Adding new tool calls inside Turn 2 must NOT mutate Turn 1's projected prefix (prefix-cache stability).
	rawTurn2Result, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-turn2",
		"tool_name":    "Read",
		"arguments":    `{"path":"turn2.go"}`,
		"result_text":  strings.Repeat("turn2\n", 500),
	})
	rawTurn2Call, _ := json.Marshal(map[string]any{
		"tool_call_id": "call-turn2",
		"tool_name":    "Read",
		"tool_call": map[string]any{
			"readToolCall": map[string]any{"args": map[string]any{"path": "turn2.go"}},
		},
	})
	convTurn2.Entries = append(convTurn2.Entries,
		HistoryEntry{Seq: seq, TurnSeq: 2, Role: "assistant", Kind: "tool_call", ToolCallID: "call-turn2", Payload: rawTurn2Call},
		HistoryEntry{Seq: seq + 1, TurnSeq: 2, Role: "tool", Kind: "tool_result", ToolCallID: "call-turn2", Payload: rawTurn2Result},
	)
	msgsAfter, err := projector.ProjectPromptReplay(convTurn2)
	if err != nil {
		t.Fatalf("ProjectPromptReplay() after Turn 2 tool error = %v", err)
	}
	for i := range msgsBefore {
		if msgsAfter[i].Content != msgsBefore[i].Content {
			t.Fatalf("Turn 1 prefix message %d mutated mid-Turn 2:\nbefore=%s\nafter=%s", i, msgsBefore[i].Content, msgsAfter[i].Content)
		}
	}
}
