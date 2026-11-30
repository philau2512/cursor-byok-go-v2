//go:build !windows

package autostart

// Tự động khởi động chỉ hỗ trợ Windows ở vòng này. Trên macOS/Linux, Apply là no-op để việc
// lưu config không thất bại; UI nên ẩn toggle trên nền tảng không hỗ trợ.
func platformEnable() error { return nil }

func platformDisable() error { return nil }
