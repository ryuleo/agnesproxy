//go:build !windows

package platform

import "os"

// AttachConsole 在非 Windows 上不需要做什么：进程本来就有 stdout。
func AttachConsole() bool { return true }

// AttachParentConsole 在非 Windows 上等价于 AttachConsole：本来就有 stdout。
func AttachParentConsole() bool { return true }

// StdRedirected 在非 Windows 上直接看 stdout 是不是字符设备。
func StdRedirected() bool {
	st, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice == 0
}
