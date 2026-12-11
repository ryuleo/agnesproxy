//go:build windows

package platform

import (
	"os"
	"sync"
	"syscall"
)

var (
	kernel32         = syscall.NewLazyDLL("kernel32.dll")
	procAttach       = kernel32.NewProc("AttachConsole")
	procAllocConsole = kernel32.NewProc("AllocConsole")
	procConsoleWin   = kernel32.NewProc("GetConsoleWindow")
	procSetConsoleCP = kernel32.NewProc("SetConsoleOutputCP")

	attachOnce sync.Once
	consoleOK  bool
)

const (
	attachParentProcess = ^uintptr(0) // -1
	utf8CP              = 65001
)

// AttachConsole 尝试附到父进程控制台，好让 `--selftest` 的输出能被调用方看到。
//
// 为什么需要：发布版用 `-H windowsgui` 构建，**没有控制台**，
// fmt.Println 会静静地什么都不做（stdout 是无效句柄）。
// 结果就是 CI/脚本里跑 `--selftest` 永远「成功」（退出码 0）却看不到一行字——
// 门禁形同虚设。这里把父控制台借过来；借不到就 AllocConsole 开一个自己的。
//
// 只做一次并记住结果：第二次调用时进程已经有控制台了，AttachConsole 会返回
// 失败（ERROR_ACCESS_DENIED）、AllocConsole 也不给新控制台 ⇒ 会错报「没有控制台」，
// 而调用方（fatal）正是拿这个返回值决定要不要弹模态框的。
func AttachConsole() bool {
	attachOnce.Do(func() { consoleOK = attachConsole() })
	return consoleOK
}

// AttachParentConsole 只把 stdout/stderr 接到**父进程**的控制台，绝不新建窗口。
//
// 给 --notray（常驻前台）用。这里绝不能走 AllocConsole：从资源管理器双击一个
// 带 --notray 的快捷方式、或在「运行」对话框里敲命令行时，父进程是 explorer、
// 没有控制台可附 ⇒ AttachConsole 失败 ⇒ 老实现会 AllocConsole 弹一个黑窗口，
// 而那个窗口一关就把服务带走了，日志又本来就在落文件 —— 开窗只有坏处。
func AttachParentConsole() bool {
	if alreadyAttached() {
		reopenStd()
		return true
	}
	if r, _, _ := procAttach.Call(attachParentProcess); r != 0 {
		reopenStd()
		return true
	}
	return false
}

// alreadyAttached 报「本进程已经有控制台了」。
// AttachParentConsole 成功之后再来调 AttachConsole 会两路都失败
// （AttachConsole 回 ERROR_ACCESS_DENIED、AllocConsole 不给第二个），
// 于是错报「没控制台」，而 fatal 正是拿这个返回值决定要不要弹框。
func alreadyAttached() bool {
	hwnd, _, _ := procConsoleWin.Call()
	return hwnd != 0
}

func attachConsole() bool {
	if alreadyAttached() {
		reopenStd()
		return true
	}
	if r, _, _ := procAttach.Call(attachParentProcess); r != 0 {
		reopenStd()
		return true
	}
	if r, _, _ := procAllocConsole.Call(); r != 0 {
		reopenStd()
		return true
	}
	return false
}

// reopenStd 把 os.Stdout/Stderr 重新指到 CONOUT$。
// AttachConsole 之后进程有控制台了，但 Go 启动时拿到的句柄仍是无效的，
// 必须重新打开，否则输出还是丢。
//
// 输入则是另一回事：只有在**本来就有真控制台**的时候才改 os.Stdin。
// 把 `echo pw | agnesproxy.exe --set-password` 的管子换成 CONIN$，
// 会让管道内容被丢掉、然后永远等一个永远不会来的按键（实测卡死）。
func reopenStd() {
	if f, err := os.OpenFile("CONOUT$", os.O_WRONLY, 0); err == nil {
		os.Stdout = f
		os.Stderr = f
	}
	if !stdinRedirected() {
		if f, err := os.OpenFile("CONIN$", os.O_RDONLY, 0); err == nil {
			os.Stdin = f
		}
	}
	procSetConsoleCP.Call(utf8CP)
}

// stdinRedirected 报「stdin 是管道/文件重定向」而不是真人敲的终端。
func stdinRedirected() bool {
	st, err := os.Stdin.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice == 0
}

// StdRedirected 报「输出被重定向到管道/文件」。
// 给 fatal 用：脚本/CI/构建门禁里把输出重定向很常见，这时候弹模态框只会把
// 整个构建卡住等人点 OK（本机就实测卡死过一次），而写进管道里一定看得见。
func StdRedirected() bool {
	st, err := os.Stdout.Stat()
	if err != nil {
		return false
	}
	return st.Mode()&os.ModeCharDevice == 0
}
