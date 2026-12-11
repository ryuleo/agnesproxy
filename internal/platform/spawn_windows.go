//go:build windows

package platform

import (
	"fmt"
	"os/exec"
	"syscall"
)

// Windows 进程创建标志（Go 的 syscall 包没导出 DETACHED_PROCESS，值取自
// Win32 头文件：DETACHED_PROCESS=0x00000008、CREATE_NEW_PROCESS_GROUP=0x00000200）。
const (
	detachedProcess    = 0x00000008
	createNewProcGroup = 0x00000200
)

// SpawnDetached 启动一个**脱离本进程生命周期**的子进程后立刻返回。
//
// 「重启服务」是唯一调用方：旧进程要先退出，新进程才能接管端口与单实例锁，
// 所以新进程绝不能是旧进程的子进程树里被连带杀掉的成员——DETACHED_PROCESS
// 让它脱离父控制台与作业对象，CREATE_NEW_PROCESS_GROUP 断掉 Ctrl+C 的组播。
//
// HideWindow 必须带：目标 exe 是 -H windowsgui 本来就没有窗口，但万一将来
// 用 console 版调试，也不该凭空闪一个黑框。
func SpawnDetached(exePath string, args []string) error {
	if exePath == "" {
		return fmt.Errorf("spawn: exe 路径为空")
	}
	cmd := exec.Command(exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{
		CreationFlags: detachedProcess | createNewProcGroup,
		HideWindow:    true,
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("spawn %s: %w", exePath, err)
	}
	// 故意不 Wait：就是要把子进程留给系统。回收交给子进程自己退出。
	go func() { _ = cmd.Wait() }()
	return nil
}
