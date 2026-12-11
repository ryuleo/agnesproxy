//go:build windows

package platform

import (
	"strings"
	"testing"
)

// 自启命令行是 Windows 注册表专属形态（AutostartCommand 只在 *_windows.go 里），
// 单独放一个 windows-only 测试文件，Linux 交叉编译时才有得测可跑。
func TestAutostartCommandShape(t *testing.T) {
	// 刻意带空格：注册表里的命令行必须带引号，否则 `C:\Program Files\...`
	// 会被 Windows 拆成两个参数，自启静默失败（最典型的一类自启 bug）。
	cmd := AutostartCommand(`C:\Program Files\agnes-proxy\agnes-proxy.exe`)
	if !strings.HasPrefix(cmd, `"C:\Program Files\agnes-proxy\agnes-proxy.exe" `) {
		t.Fatalf("exe 路径必须被引号包住: %q", cmd)
	}
	if !strings.Contains(cmd, "--autostart") {
		t.Fatalf("自启命令行必须带 --autostart（用于抑制启动通知）: %q", cmd)
	}
}
