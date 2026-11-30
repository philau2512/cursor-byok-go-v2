package cursor

import (
	"errors"
	"fmt"
	"strings"

	"github.com/denisbrodbeck/machineid"
)

// GetDeviceID 用于处理与 GetDeviceID 相关的逻辑。
func GetDeviceID() (string, error) {
	deviceID, err := machineid.ProtectedID("cursor")
	if err != nil || strings.TrimSpace(deviceID) == "" {
		rawID, rawErr := machineid.ID()
		if rawErr != nil {
			if err != nil {
				return "", fmt.Errorf("获取设备码失败: %w", err)
			}
			return "", fmt.Errorf("获取设备码失败: %w", rawErr)
		}
		deviceID = rawID
	}
	deviceID = strings.TrimSpace(deviceID)
	if deviceID == "" {
		return "", errors.New("获取设备码失败: 设备码为空")
	}
	return deviceID, nil
}
