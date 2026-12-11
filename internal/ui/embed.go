// Package ui 内嵌面板静态资源与托盘图标。
//
// 为什么用 embed 而不是 exe 旁边的文件：交付形态是单 exe（FR-11.2），
// 面板要能在没有网络的机器上打开（FR-9.1），所以 HTML/CSS/JS 必须编进二进制。
package ui

import (
	"embed"
	"io/fs"
	"sync"
)

//go:embed static
var staticFS embed.FS

// 托盘图标由 cmd/genicon 从设计稿（或内置像素画兜底）生成后提交进仓库。
// 运行时绝不手拼 ICO：M0 实测过一次字段宽度写错 ⇒ LoadImage 返回 NULL，
// 图标区那一格在视觉上就是空白，而 SetIcon 的错误码还会误报成功。
//
//go:embed tray.ico
var trayICO []byte

//go:embed tray_warn.ico
var trayWarnICO []byte

const staticRoot = "static"

var (
	indexOnce sync.Once
	indexHTML []byte
)

// Files 返回内嵌的静态资源集合，供静态检查（FR-9.11）与自检使用。
func Files() fs.FS { return staticFS }

// Index 返回面板首页。读不到时返回一段最小可用 HTML，保证 / 永远能打开。
func Index() []byte {
	indexOnce.Do(func() {
		if b, err := fs.ReadFile(staticFS, staticRoot+"/index.html"); err == nil {
			indexHTML = b
			return
		}
		indexHTML = []byte("<!DOCTYPE html><html lang=\"zh-CN\"><meta charset=\"utf-8\"><title>Agnes 代理</title><body>面板资源缺失，请重新构建。</body></html>")
	})
	return indexHTML
}

// Static 按名字（不含 /static/ 前缀）返回静态资源，名字里带 / 或 .. 一律拒绝。
func Static(name string) ([]byte, bool) {
	if name == "" || len(name) > 128 || !validName(name) {
		return nil, false
	}
	b, err := fs.ReadFile(staticFS, staticRoot+"/"+name)
	if err != nil {
		return nil, false
	}
	return b, true
}

func validName(name string) bool {
	for i := 0; i < len(name); i++ {
		c := name[i]
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9':
		case c == '.', c == '-', c == '_':
		default:
			return false
		}
	}
	return name != "." && name != ".."
}

// Icon 返回托盘常态图标（ICO 字节）。
func Icon() []byte { return trayICO }

// WarnIcon 返回托盘警示图标（全部 key 不可用时使用）。
func WarnIcon() []byte { return trayWarnICO }
