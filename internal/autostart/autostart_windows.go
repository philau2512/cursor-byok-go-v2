//go:build windows

package autostart

import (
	"os"

	"golang.org/x/sys/windows/registry"
)

const (
	// runKeyPath là khoá Run của người dùng hiện tại (HKCU, không cần admin).
	runKeyPath = `SOFTWARE\Microsoft\Windows\CurrentVersion\Run`
)

// platformEnable trỏ giá trị Run về exe đang chạy kèm cờ --autostart.
func platformEnable() error {
	exePath, err := os.Executable()
	if err != nil {
		return err
	}
	key, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		key, _, err = registry.CreateKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
		if err != nil {
			return err
		}
	}
	defer key.Close()
	return key.SetStringValue(runValueName, buildRunCommand(exePath))
}

// platformDisable xoá giá trị Run. Không tồn tại cũng tính là thành công (idempotent).
func platformDisable() error {
	key, err := registry.OpenKey(registry.CURRENT_USER, runKeyPath, registry.SET_VALUE)
	if err != nil {
		// Không mở được khoá Run nghĩa là chưa có mục nào -> không cần xoá.
		return nil
	}
	defer key.Close()
	if err := key.DeleteValue(runValueName); err != nil {
		if err == registry.ErrNotExist {
			return nil
		}
		return err
	}
	return nil
}
