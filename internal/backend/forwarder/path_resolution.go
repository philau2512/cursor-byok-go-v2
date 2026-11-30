package forwarder

import (
	"path/filepath"
	"strings"
	"time"

	"cursor/gen/agentv1"
)

// updateStreamRequestContextData cập nhật đường dẫn workspace và thư mục terminal từ
// request context của client. TerminalsFolder không được wipe bằng giá trị rỗng (nhiều
// request metadata không kèm env gửi nó trống), nếu ghi đè sẽ tắt âm thầm đường đọc file
// fallback của AwaitShell và khiến nó chờ mãi dù lệnh đã xong.
func updateStreamRequestContextData(stream *ActiveStream, requestContext *agentv1.RequestContext) {
	if stream == nil {
		return
	}

	var workspacePaths []string
	var terminalsFolder string
	if requestContext != nil {
		env := requestContext.GetEnv()
		workspacePaths = compactWorkspacePaths(env.GetWorkspacePaths(), env.GetProjectFolder())
		terminalsFolder = strings.TrimSpace(env.GetTerminalsFolder())
	}

	stream.mu.Lock()
	stream.WorkspacePaths = workspacePaths
	if terminalsFolder != "" {
		stream.TerminalsFolder = terminalsFolder
	}
	stream.UpdatedAt = time.Now().UTC()
	stream.mu.Unlock()
}

func compactWorkspacePaths(workspacePaths []string, projectFolder string) []string {
	items := append([]string(nil), workspacePaths...)
	if trimmedProjectFolder := strings.TrimSpace(projectFolder); trimmedProjectFolder != "" {
		items = append(items, trimmedProjectFolder)
	}
	seen := make(map[string]struct{}, len(items))
	result := make([]string, 0, len(items))
	for _, item := range items {
		trimmed := strings.TrimSpace(item)
		if trimmed == "" {
			continue
		}
		cleaned := filepath.Clean(trimmed)
		if _, ok := seen[cleaned]; ok {
			continue
		}
		seen[cleaned] = struct{}{}
		result = append(result, cleaned)
	}
	return result
}

func cloneStringMap(input map[string]string) map[string]string {
	if len(input) == 0 {
		return nil
	}
	cloned := make(map[string]string, len(input))
	for key, value := range input {
		trimmedKey := strings.TrimSpace(key)
		if trimmedKey == "" {
			continue
		}
		cloned[trimmedKey] = value
	}
	if len(cloned) == 0 {
		return nil
	}
	return cloned
}

func isAbsoluteToolPath(path string) bool {
	trimmed := strings.TrimSpace(path)
	if trimmed == "" {
		return false
	}
	if strings.HasPrefix(trimmed, "/") {
		return true
	}
	if strings.HasPrefix(trimmed, `\\`) {
		return true
	}
	return len(trimmed) >= 3 && isASCIIAlpha(trimmed[0]) && trimmed[1] == ':' && isPathSeparator(trimmed[2])
}

func isASCIIAlpha(value byte) bool {
	return (value >= 'A' && value <= 'Z') || (value >= 'a' && value <= 'z')
}

func isPathSeparator(value byte) bool {
	return value == '\\' || value == '/'
}
