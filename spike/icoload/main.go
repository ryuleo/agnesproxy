//go:build windows

// icoload —— 判定 LoadImage 失败根因：ICO 格式 or 无扩展名？
// 用法: icoload <path> [<path>...]  （会把每个文件再复制一份 .ico 后缀版各测一次）
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"syscall"
	"unsafe"
)

var (
	user32      = syscall.NewLazyDLL("user32.dll")
	pLoadImage  = user32.NewProc("LoadImageW")
	pDestroyIco = user32.NewProc("DestroyIcon")
)

const (
	imageIcon         = 1
	lrLoadFromFile    = 0x00000010
	lrDefaultSize     = 0x00000040
	lrLoadTransparent = 0x00000002
)

func tryLoad(path string, cx, cy int, flags uintptr) (uintptr, string) {
	p, err := syscall.UTF16PtrFromString(path)
	if err != nil {
		return 0, err.Error()
	}
	h, _, callErr := pLoadImage.Call(0, uintptr(unsafe.Pointer(p)), imageIcon, uintptr(cx), uintptr(cy), flags)
	if h == 0 {
		return 0, fmt.Sprintf("FAIL err=%d (%s)", callErr.(syscall.Errno), callErr.Error())
	}
	defer pDestroyIco.Call(h)
	return h, "OK"
}

func main() {
	for _, src := range os.Args[1:] {
		data, err := os.ReadFile(src)
		if err != nil {
			fmt.Println(src, "read fail:", err)
			continue
		}
		fmt.Printf("--- %s (%d bytes) ---\n", src, len(data))
		// 原名（可能无扩展名）
		_, msg := tryLoad(src, 0, 0, lrLoadFromFile|lrDefaultSize)
		fmt.Printf("  原路径            cx=0,cy=0 LR_LOADFROMFILE|LR_DEFAULTSIZE => %s\n", msg)
		// 加 .ico 后缀再测
		dst := filepath.Join(os.TempDir(), "icoloadtest.ico")
		os.WriteFile(dst, data, 0644)
		_, msg = tryLoad(dst, 0, 0, lrLoadFromFile|lrDefaultSize)
		fmt.Printf("  加 .ico 后缀      cx=0,cy=0 LR_LOADFROMFILE|LR_DEFAULTSIZE => %s\n", msg)
		// 显式 16x16
		_, msg = tryLoad(dst, 16, 16, lrLoadFromFile)
		fmt.Printf("  加 .ico 后缀      cx=16,cy=16 LR_LOADFROMFILE => %s\n", msg)
		// 32x32
		_, msg = tryLoad(dst, 32, 32, lrLoadFromFile)
		fmt.Printf("  加 .ico 后缀      cx=32,cy=32 LR_LOADFROMFILE => %s\n", msg)
	}
}
