//go:build !agnes

// 无 agnes 插件构建的兜底：图标来自 ui 包（ui 无 tag 永远编译），
// bindAgnesPlugin 保持 nil（shellface.go 的默认值），壳据此降级。
package main

import "agnesproxy/internal/ui"

func agnesIcons() (icon, warn []byte) {
	return ui.Icon(), ui.WarnIcon()
}
