//go:build !windows

package platform

import (
	"errors"
	"os/exec"
	"syscall"
)

// SpawnDetached 以新会话（setsid）拉起子进程后立刻返回。
//
// 「重启服务」在 Unix 上的做法与 Windows 一致：先拉起新实例（--takeover 等旧进程
// 自己放手），本进程再优雅退出。setsid 让子进程脱离本进程的会话与进程组，
// 父进程退出（或被终端 Ctrl+C 打断）时子进程不会被一起收走。
// 子进程的标准流故意不接：父进程的终端可能马上就关了。
func SpawnDetached(exePath string, args []string) error {
	if exePath == "" {
		return errors.New("spawn: exe 路径为空")
	}
	cmd := exec.Command(exePath, args...)
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	if err := cmd.Start(); err != nil {
		return err
	}
	// 不 Wait：父进程马上就走，子进程由 init 接管（这正是「脱离子进程」的含义）。
	return nil
}
