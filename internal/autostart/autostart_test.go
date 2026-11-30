package autostart

import "testing"

// TestBuildRunCommand chốt định dạng giá trị registry Run: đường dẫn bọc ngoặc kép (path có
// khoảng trắng vẫn chạy đúng) + cờ --autostart để app mở ẩn khi Windows bật lúc đăng nhập.
func TestBuildRunCommand(t *testing.T) {
	cases := []struct {
		exe, want string
	}{
		{`C:\Apps\cursor-byok.exe`, `"C:\Apps\cursor-byok.exe" --autostart`},
		{`C:\Program Files\Cursor BYOK\app.exe`, `"C:\Program Files\Cursor BYOK\app.exe" --autostart`},
		{`relative.exe`, `"relative.exe" --autostart`},
	}
	for _, c := range cases {
		if got := buildRunCommand(c.exe); got != c.want {
			t.Fatalf("buildRunCommand(%q) = %q, want %q", c.exe, got, c.want)
		}
	}
}

// TestRunValueNameIsConstant chặn hồi quy nguy hiểm nhất theo lo ngại của người dùng: tên giá
// trị PHẢI cố định, không được sinh theo version/path, nếu không nhiều bản sẽ tạo nhiều mục
// tự bật cùng lúc.
func TestRunValueNameIsConstant(t *testing.T) {
	if runValueName != "CursorBYOK" {
		t.Fatalf("run value name must stay constant to guarantee a single entry, got %q", runValueName)
	}
}
