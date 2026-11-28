// prompt_guard_test.go khoá ngân sách và cách cắt của prompt guard: dữ liệu nhiệm vụ (file
// user attach, cursor command được invoke) phải sống sót nguyên vẹn ở kích thước thực, và khi
// buộc phải cắt thì cắt theo dòng kèm chỉ dẫn hành động.
package forwarder

import (
	"strings"
	"testing"
	"unicode/utf8"

	"cursor/gen/agentv1"
)

func TestGuardRequestContextKeepsRealTaskFileIntact(t *testing.T) {
	// File trong snapshot bị cắt 39.759 -> 16.000 ký tự; đây đúng là case hồi quy.
	body := strings.Repeat("export const someReasonablyLongSourceLine = 1;\n", 900) // ~42K rune
	if utf8.RuneCountInString(body) < 39000 {
		t.Fatalf("fixture too small to reproduce the reported case: %d", utf8.RuneCountInString(body))
	}
	requestContext := &agentv1.RequestContext{
		FileContents: map[string]string{`d:\proj\src\CostItemInputRow.tsx`: body},
	}
	guardRequestContextForStorage(requestContext)

	got := requestContext.GetFileContents()[`d:\proj\src\CostItemInputRow.tsx`]
	// Guard có TrimSpace ở đầu vào, nên so với bản đã trim; điều quan trọng là KHÔNG bị cắt.
	if got != strings.TrimSpace(body) || strings.Contains(got, "truncated:") {
		t.Fatalf("task file must survive the guard intact; got %d runes of %d",
			utf8.RuneCountInString(got), utf8.RuneCountInString(body))
	}
}

func TestGuardRequestContextKeepsInvokedCommandSpecIntact(t *testing.T) {
	// Spec lệnh /refactor dài 19.455 ký tự từng bị cắt giữa câu ở trần 12.000.
	content := strings.Repeat("- Flatten nested ternary expressions and nested callbacks here\n", 300)
	userMessage := &agentv1.UserMessage{
		Text: "refactor this",
		SelectedContext: &agentv1.SelectedContext{
			CursorCommands: []*agentv1.SelectedCursorCommand{{Name: "refactor", Content: content}},
		},
	}
	got := normalizeUserMessageForStorage(userMessage).
		GetSelectedContext().GetCursorCommands()[0].GetContent()
	if got != strings.TrimSpace(content) || strings.Contains(got, "truncated:") {
		t.Fatalf("invoked command spec must stay intact; got %d runes of %d", utf8.RuneCountInString(got), utf8.RuneCountInString(content))
	}
}

func TestTruncatePromptGuardTextSnapsToLineAndAddsHint(t *testing.T) {
	var builder strings.Builder
	for index := 0; index < 500; index++ {
		builder.WriteString("line-")
		builder.WriteString(string(rune('a' + index%26)))
		builder.WriteString(" some padding content for the guard test\n")
	}
	text := builder.String()
	limit := 1200
	got := truncatePromptGuardText("request_context.file_contents", text, limit)

	if utf8.RuneCountInString(got) > limit {
		t.Fatalf("result exceeded limit: %d > %d", utf8.RuneCountInString(got), limit)
	}
	if !strings.Contains(got, "read the full path with the Read tool") {
		t.Fatalf("missing actionable hint:\n%s", got)
	}
	// Không được cắt giữa một dòng: cả phần đầu lẫn phần đuôi phải bám ranh giới dòng.
	head, noticeAndTail, found := strings.Cut(got, "[truncated:")
	if !found {
		t.Fatal("missing truncation notice")
	}
	if head != "" && !strings.HasSuffix(head, "\n") {
		t.Fatalf("head cut mid-line: %q", head[max(0, len(head)-24):])
	}
	// Thông báo có dạng "[truncated: ...]\n<hint>\n\n" -> phần đuôi nằm sau "\n\n" cuối.
	_, tail, split := strings.Cut(noticeAndTail, "\n\n")
	if !split {
		t.Fatal("truncation notice is not terminated")
	}
	if !strings.HasPrefix(tail, "line-") {
		t.Fatalf("tail started mid-line: %q", tail[:min(24, len(tail))])
	}
}

func TestTruncatePromptGuardTextKeepsShortTextUntouched(t *testing.T) {
	text := "package main\n\nfunc main() {}\n"
	if got := truncatePromptGuardText("request_context.file_contents", text, 48000); got != text {
		t.Fatalf("short text must pass through unchanged, got %q", got)
	}
}
