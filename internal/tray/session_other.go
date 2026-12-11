//go:build !windows

package tray

import "os"

// sessionUsable 判断当前环境有没有可用的桌面会话。
//
// 非 Windows 上 systray 走 DBus 的 StatusNotifier：库里的 nativeStart 是
//
//	conn, _ := dbus.ConnectSessionBus()          // 没有会话总线时 conn = nil，错误被丢弃
//	notifier.ExportStatusNotifierItem(conn, ...) // nil 解引用 → panic → 整个进程退出
//
// 所以无桌面会话（服务器、systemd 服务、纯 SSH）时必须先拒绝启动托盘，
// 让主程序走 FR-13.8 的「降级为无托盘继续服务」，而不是让一个装饰性组件
// 把正在跑视频轮询的代理带走。
func sessionUsable() bool {
	return os.Getenv("DISPLAY") != "" || os.Getenv("WAYLAND_DISPLAY") != ""
}
