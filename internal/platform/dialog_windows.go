//go:build windows

package platform

import (
	"fmt"
	"syscall"
	"unsafe"

	"golang.org/x/sys/windows"
)

var (
	shell32        = windows.NewLazySystemDLL("shell32.dll")
	procShellExec  = shell32.NewProc("ShellExecuteW")
	user32         = windows.NewLazySystemDLL("user32.dll")
	procMessageBox = user32.NewProc("MessageBoxW")
)

const (
	swShownormal   = 1
	mbYesNo        = 0x00000004
	mbIconQuestion = 0x00000020
	mbIconError    = 0x00000010
	mbTopmost      = 0x00040000
	idYes          = 6
)

func utf16Ptr(s string) (*uint16, error) {
	p, err := syscall.UTF16PtrFromString(s)
	if err != nil {
		return nil, err
	}
	return (*uint16)(unsafe.Pointer(p)), nil
}

// OpenURL 用系统默认浏览器打开 URL（FR-13.3）。
//
// 走 ShellExecuteW 而不是 `cmd /c start`：后者会先经过 cmd 的引号/元字符解析，
// 我们的 URL 带 `?t=<64位十六进制令牌>`，一旦被 cmd 改动就可能打开一个空页面，
// 而症状是「登录页停在登录页」，极难联想到引号问题。
func OpenURL(url string) error {
	verb, err := utf16Ptr("open")
	if err != nil {
		return err
	}
	target, err := utf16Ptr(url)
	if err != nil {
		return err
	}
	ret, _, _ := procShellExec.Call(
		0,
		uintptr(unsafe.Pointer(verb)),
		uintptr(unsafe.Pointer(target)),
		0, 0, swShownormal,
	)
	// ShellExecuteW 的返回值 <=32 都是错误码（文档口径），不能用 GetLastError 判。
	if ret <= 32 {
		return fmt.Errorf("ShellExecuteW 打开浏览器失败（code=%d）", ret)
	}
	return nil
}

// Info 弹一个信息框（windowed exe 下唯一的「用户看得见」的通知方式，FR-11.6）。
func Info(title, text string) {
	box(title, text, 0)
}

// ErrorBox 弹错误框（bind 失败等，FR-11.6）。
func ErrorBox(title, text string) {
	box(title, text, mbIconError)
}

func box(title, text string, flags uintptr) {
	t, err1 := utf16Ptr(title)
	c, err2 := utf16Ptr(text)
	if err1 != nil || err2 != nil {
		return
	}
	procMessageBox.Call(0, uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)), flags|mbTopmost)
}

// Confirm 弹二次确认框（托盘菜单「退出」，FR-13.5）。
func Confirm(title, text string) bool {
	t, err1 := utf16Ptr(title)
	c, err2 := utf16Ptr(text)
	if err1 != nil || err2 != nil {
		return false
	}
	ret, _, _ := procMessageBox.Call(0,
		uintptr(unsafe.Pointer(c)), uintptr(unsafe.Pointer(t)),
		mbYesNo|mbIconQuestion|mbTopmost)
	return ret == idYes
}
