//go:build !windows

package platform

import (
	"os/exec"
	"runtime"
)

// OpenURL 用系统默认浏览器/文件管理器打开链接或目录。
// Linux 走 xdg-open，macOS 走 open；命令不存在时返回错误，由调用方记日志
// （不静默吞掉：否则用户只会看到「双击没反应」，没法排查）。
func OpenURL(url string) error {
	if url == "" {
		return nil
	}
	name := "xdg-open"
	if runtime.GOOS == "darwin" {
		name = "open"
	}
	return exec.Command(name, url).Start()
}

// Info 非 Windows 平台不弹框（无桌面会话时弹框只会卡住进程）。
func Info(string, string) {}

// ErrorBox 非 Windows 平台不弹框（错误已由调用方写进 stderr/日志）。
func ErrorBox(string, string) {}

// Confirm 非 Windows 平台直接返回 true：没有交互界面时，调用方的动作
// （如「退出」）应当照做，而不是卡在一个永远等不到回答的确认框上。
func Confirm(string, string) bool { return true }
