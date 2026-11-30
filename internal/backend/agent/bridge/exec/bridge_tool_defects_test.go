package execbridge

import (
	"strings"
	"testing"

	"cursor/gen/agentv1"
)

// #1: summarizeGrepResult phải mang dữ liệu khớp thật, không trả stub rỗng, để khi
// JSON của kết quả Grep vượt trần replay thì fallback vẫn cho model thấy nội dung.
func TestSummarizeGrepResultCarriesMatchData(t *testing.T) {
	result := &agentv1.GrepResult{
		Result: &agentv1.GrepResult_Success{
			Success: &agentv1.GrepSuccess{
				Pattern:    "hello",
				OutputMode: "content",
				WorkspaceResults: map[string]*agentv1.GrepUnionResult{
					"root": {
						Result: &agentv1.GrepUnionResult_Content{
							Content: &agentv1.GrepContentResult{
								Matches: []*agentv1.GrepFileMatch{
									{
										File: "internal/a.go",
										Matches: []*agentv1.GrepContentMatch{
											{LineNumber: 10, Content: "hello world"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	summary := summarizeGrepResult(result)
	if !strings.Contains(summary, "internal/a.go") || !strings.Contains(summary, "hello world") {
		t.Fatalf("summarizeGrepResult lost match data, got %q", summary)
	}
	if strings.Contains(summary, "grep success pattern=hello mode=content") {
		t.Fatalf("summarizeGrepResult still returns the empty stub: %q", summary)
	}
}

// #3: Read content tới ~40KB (giữa trần cũ 24KB và trần projector 64KB) phải được giữ
// nguyên khi chuyển sang ReadToolResult, không bị cắt xuống 24KB.
func TestConvertReadResultKeepsContentUpToProjectedCap(t *testing.T) {
	content := strings.Repeat("x", 40*1024)
	result := &agentv1.ReadResult{
		Result: &agentv1.ReadResult_Success{
			Success: &agentv1.ReadSuccess{
				Path:       "big_file.go",
				TotalLines: 1000,
				Output:     &agentv1.ReadSuccess_Content{Content: content},
			},
		},
	}

	success := convertReadResultToReadToolResult(result).GetSuccess()
	if got := len(success.GetContent()); got != len(content) {
		t.Fatalf("Read content length = %d, want %d (bridge must not pre-cut below the 64KB projector cap)", got, len(content))
	}
	if success.GetExceededLimit() {
		t.Fatal("ExceededLimit = true for a 40KB read, want false (within the 64KB budget)")
	}
}

// #5: ReadLints chỉ quét paths[0] nhưng phải báo trung thực các path còn lại là
// "chưa được quét", không im lặng báo thành công cho toàn bộ.
func TestReadLintsReportsUncheckedPathsHonestly(t *testing.T) {
	result := &agentv1.DiagnosticsResult{
		Result: &agentv1.DiagnosticsResult_Success{
			Success: &agentv1.DiagnosticsSuccess{
				Path:             "a.go",
				TotalDiagnostics: 0,
			},
		},
	}
	requested := []string{"a.go", "b.go", "c.go"}

	toolResult := convertDiagnosticsResultToReadLintsToolResult(result, requested).GetSuccess()
	if toolResult.GetTotalFiles() != 3 {
		t.Fatalf("TotalFiles = %d, want 3 (one scanned + two honestly marked unchecked)", toolResult.GetTotalFiles())
	}
	if toolResult.GetTotalDiagnostics() != 0 {
		t.Fatalf("TotalDiagnostics = %d, want 0 (informational 'not checked' markers are not real problems)", toolResult.GetTotalDiagnostics())
	}
	byPath := map[string]*agentv1.FileDiagnostics{}
	for _, fd := range toolResult.GetFileDiagnostics() {
		byPath[fd.GetPath()] = fd
	}
	for _, skipped := range []string{"b.go", "c.go"} {
		fd, ok := byPath[skipped]
		if !ok {
			t.Fatalf("skipped path %q missing from FileDiagnostics", skipped)
		}
		joined := ""
		for _, d := range fd.GetDiagnostics() {
			if d.GetSeverity() != agentv1.DiagnosticSeverity_DIAGNOSTIC_SEVERITY_INFORMATION {
				t.Fatalf("skipped path %q uses severity %v, want INFORMATION", skipped, d.GetSeverity())
			}
			joined += d.GetMessage()
		}
		if !strings.Contains(joined, "not checked") {
			t.Fatalf("skipped path %q diagnostic must say 'not checked', got %q", skipped, joined)
		}
	}

	note := readLintsCoverageNote([]byte(`{"paths":["a.go","b.go","c.go"]}`), result)
	if !strings.Contains(note, "b.go") || !strings.Contains(note, "c.go") || !strings.Contains(note, "not checked") {
		t.Fatalf("coverage note missing skipped paths, got %q", note)
	}
}

// #7: chuẩn hoá line ending CRLF không được ghi đè TotalLines (tổng số dòng cả file)
// bằng số dòng của cửa sổ đọc.
func TestNormalizeReadResultPreservesFileTotalLines(t *testing.T) {
	window := "line1\r\nline2\r\nline3\r\n"
	result := &agentv1.ReadResult{
		Result: &agentv1.ReadResult_Success{
			Success: &agentv1.ReadSuccess{
				Path:       "crlf_file.go",
				TotalLines: 1000,
				Output:     &agentv1.ReadSuccess_Content{Content: window},
			},
		},
	}

	normalized := normalizeReadResultForModel(result).GetSuccess()
	if normalized.GetTotalLines() != 1000 {
		t.Fatalf("TotalLines = %d, want 1000 (must stay the file total, not the window's 3 lines)", normalized.GetTotalLines())
	}
	if strings.Contains(normalized.GetContent(), "\r") {
		t.Fatalf("content still contains CR after normalization: %q", normalized.GetContent())
	}
}

// #2: wasted-call cache phải cách ly theo conversation. Cùng path/offset/limit/nội dung
// nhưng khác conversation thì bản đọc thứ hai KHÔNG bị coi là wasted call.
func TestReadWastedCallCacheIsConversationScoped(t *testing.T) {
	bridge := NewBridge()
	content := "package main\n"
	result := &agentv1.ReadResult{
		Result: &agentv1.ReadResult_Success{
			Success: &agentv1.ReadSuccess{Path: "shared/file.go", Output: &agentv1.ReadSuccess_Content{Content: content}},
		},
	}
	argsJSON := []byte(`{"path":"shared/file.go","offset":1,"limit":50}`)

	// Conversation A: lần đầu ghi nhận, lần hai (nội dung y hệt) bị chặn wasted-call.
	if wasted, _ := bridge.checkAndRecordRead("conv-A", argsJSON, result); wasted {
		t.Fatal("first read in conv-A should not be a wasted call")
	}
	if wasted, notice := bridge.checkAndRecordRead("conv-A", argsJSON, result); !wasted {
		t.Fatal("second identical read in conv-A should be a wasted call")
	} else if !strings.Contains(notice, "Wasted call") {
		t.Fatalf("unexpected notice: %q", notice)
	}

	// Conversation B: cùng file nhưng là hội thoại khác -> không được kế thừa cảnh báo của A.
	if wasted, _ := bridge.checkAndRecordRead("conv-B", argsJSON, result); wasted {
		t.Fatal("read in a different conversation must not inherit conv-A's wasted-call cache")
	}
}

// #6: firstGrepFilesResult phải chọn root theo thứ tự key deterministic (không phụ thuộc
// thứ tự duyệt map ngẫu nhiên của Go).
func TestFirstGrepFilesResultIsDeterministic(t *testing.T) {
	success := &agentv1.GrepSuccess{
		WorkspaceResults: map[string]*agentv1.GrepUnionResult{
			"zeta": {Result: &agentv1.GrepUnionResult_Files{Files: &agentv1.GrepFilesResult{Files: []string{"z/z1.go"}, TotalFiles: 1}}},
			"alpha": {Result: &agentv1.GrepUnionResult_Files{Files: &agentv1.GrepFilesResult{Files: []string{"a/a1.go"}, TotalFiles: 1}}},
			"mid":   {Result: &agentv1.GrepUnionResult_Files{Files: &agentv1.GrepFilesResult{Files: []string{"m/m1.go"}, TotalFiles: 1}}},
		},
	}

	// Chạy nhiều lần: nếu duyệt map ngẫu nhiên thì kết quả sẽ đổi; bản fix phải luôn
	// trả về cùng một root (key nhỏ nhất theo thứ tự từ điển = "alpha").
	for i := 0; i < 50; i++ {
		got := firstGrepFilesResult(success)
		if got == nil || len(got.GetFiles()) != 1 || got.GetFiles()[0] != "a/a1.go" {
			t.Fatalf("iteration %d: firstGrepFilesResult = %#v, want deterministic 'alpha' root (a/a1.go)", i, got)
		}
	}
}
