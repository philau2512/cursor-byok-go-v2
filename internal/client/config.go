package client

import (
	"context"

	"cursor/internal/appdata"
	"cursor/internal/autostart"
	serverconfig "cursor/internal/backend/server/config"
	"cursor/internal/logger"

	"github.com/wailsapp/wails/v3/pkg/application"
)

// UserConfig 定义了当前模块中的 UserConfig 类型。
type UserConfig = serverconfig.Config

// LoadUserConfig 用于处理与 LoadUserConfig 相关的逻辑。
func (s *ProxyService) LoadUserConfig() (UserConfig, error) {
	if s == nil {
		return serverconfig.DefaultConfig(), nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.loadUserConfig()
}

func (s *ProxyService) loadUserConfig() (UserConfig, error) {
	app := application.Get()
	ctx := context.Background()
	if app != nil {
		ctx = app.Context()
	}
	if s.backendHost != nil {
		return s.backendHost.LoadConfig(ctx)
	}
	if s.store == nil {
		return serverconfig.DefaultConfig(), nil
	}
	return s.store.Load(ctx)
}

// SaveUserConfig 用于处理与 SaveUserConfig 相关的逻辑。
func (s *ProxyService) SaveUserConfig(cfg UserConfig) error {
	if s == nil {
		return nil
	}
	s.configMu.Lock()
	defer s.configMu.Unlock()
	return s.saveUserConfig(cfg)
}

func (s *ProxyService) saveUserConfig(cfg UserConfig) error {
	app := application.Get()
	ctx := context.Background()
	if app != nil {
		ctx = app.Context()
	}
	// Đọc ý-định autostart TRƯỚC khi ghi để chỉ chạm registry khi người dùng thật sự lật toggle,
	// tránh việc một lần lưu không liên quan (vd đổi model) âm thầm đổi hướng mục tự bật.
	previous, _ := s.loadUserConfig()
	var (
		normalized UserConfig
		err        error
	)
	if s.backendHost != nil {
		normalized, err = s.backendHost.SaveConfig(ctx, cfg)
	} else if s.store != nil {
		normalized, err = s.store.Save(ctx, cfg)
	} else {
		return nil
	}
	if err != nil {
		return err
	}
	if previous.AutoStart != normalized.AutoStart {
		// Hiệu ứng phụ: lỗi registry không làm thất bại việc lưu config (config là chính).
		if err := autostart.Apply(normalized.AutoStart); err != nil {
			logger.Errorf("applied autostart failed enable=%t err=%v", normalized.AutoStart, err)
		}
	}
	s.emitUserConfigChanged(normalized)
	return nil
}

func (s *ProxyService) emitUserConfigChanged(cfg UserConfig) {
	app := application.Get()
	if app == nil {
		return
	}
	app.Event.Emit("user-config:changed", cfg)
}

// resolveUserConfigPath 用于处理与 resolveUserConfigPath 相关的逻辑。
func resolveUserConfigPath() string {
	return appdata.ConfigFilePath()
}

// resolveLogsRootPath 用于处理与 resolveLogsRootPath 相关的逻辑。
func resolveLogsRootPath() string {
	return appdata.LogsRootPath()
}

// ResolveLogsRootPath 用于处理与 ResolveLogsRootPath 相关的逻辑。
func ResolveLogsRootPath() string {
	return resolveLogsRootPath()
}

// ResolveSettingsRootPath 用于处理与 ResolveSettingsRootPath 相关的逻辑。
func ResolveSettingsRootPath() string {
	return appdata.RootDir()
}
