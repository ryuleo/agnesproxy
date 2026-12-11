//go:build windows

package tray

// sessionUsable 在 Windows 上恒为 true：托盘走 Win32 消息循环，
// 不需要「桌面会话是否可用」的前置判断（失败由 ReadyTimeout 兜住）。
func sessionUsable() bool { return true }
