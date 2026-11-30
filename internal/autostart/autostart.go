// Package autostart quản lý việc đăng ký khởi động cùng Windows.
//
// Triết lý an toàn với nhiều phiên bản:
//   - Chỉ dùng MỘT giá trị registry có TÊN CỐ ĐỊNH (không theo version/path), nên dù máy
//     có bao nhiêu bản exe, luôn tồn tại đúng một mục tự bật — không bao giờ sinh nhiều entry.
//   - Instance thứ hai đã bị chặn bởi single-instance lock ở tầng Wails; ở đây chỉ lo phần đăng ký.
//   - Đường dẫn trỏ về exe đang chạy (os.Executable); updater Windows ghi đè tại chỗ nên path ổn định.
package autostart

// runValueName là TÊN CỐ ĐỊNH của giá trị registry Run. Mọi phiên bản dùng chung một tên nên
// chỉ có duy nhất một mục tự bật; bật lại từ bản khác ghi đè cùng giá trị đó (last-enabled wins).
// Đặt ở file shared để test ràng buộc này chạy được trên mọi nền tảng.
const runValueName = "CursorBYOK"

// buildRunCommand dựng chuỗi giá trị cho khoá Run: đường dẫn exe bọc dấu ngoặc kép (path có
// thể chứa khoảng trắng) nối với cờ --autostart. Cờ này báo cho app biết nó được Windows bật
// lúc đăng nhập để mở ẩn xuống tray thay vì chiếm focus.
func buildRunCommand(exePath string) string {
	return `"` + exePath + `" --autostart`
}

// Apply bật/tắt khởi động cùng Windows theo ý-định. Trên nền tảng không hỗ trợ thì trả về nil
// (coi như không có tác dụng) để việc lưu config không bị thất bại vì tính năng phụ này.
func Apply(enable bool) error {
	if enable {
		return platformEnable()
	}
	return platformDisable()
}
