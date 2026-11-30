package forwarder

import (
	"strings"
	"testing"
)

// #1: một kết quả Grep có JSON đã serialize cỡ 40KB (nằm giữa trần cũ 32KB và trần
// mới 48KB) phải được replay NGUYÊN VẸN, không bị đẩy về fallback. Đây chính là mâu
// thuẫn "bridge ngân sách raw bytes vs projector cap JSON bytes" đã được hoá giải.
func TestGrepReplayKeepsResultWithinRaisedCap(t *testing.T) {
	content := strings.Repeat("m", 40*1024) // 40KB serialized grep result JSON
	fallback := "grep success pattern=needle mode=content"

	got := limitProjectedToolResultReplayWithOptions("Grep", content, fallback, true, false, false)
	if got != strings.TrimSpace(content) {
		t.Fatalf("40KB grep result was erased to fallback; want it kept intact under the raised 48KB cap. got len=%d", len(got))
	}
}

// Trần mới vẫn cắt những kết quả thực sự quá khổ (60KB > 48KB) và khi đó dùng fallback
// mang dữ liệu, chứ không âm thầm bỏ trắng.
func TestGrepReplayStillCapsOversizedResult(t *testing.T) {
	content := strings.Repeat("m", 60*1024) // > 48KB cap
	fallback := "internal/a.go:10: hello world"

	got := limitProjectedToolResultReplayWithOptions("Grep", content, fallback, true, false, false)
	if !strings.HasPrefix(got, fallback) {
		t.Fatalf("oversized grep replay should fall back to the data-carrying summary, got %q", firstN(got, 80))
	}
	if len(got) > 48*1024 {
		t.Fatalf("oversized grep replay exceeded the 48KB cap: len=%d", len(got))
	}
}

func firstN(s string, n int) string {
	if len(s) <= n {
		return s
	}
	return s[:n]
}
