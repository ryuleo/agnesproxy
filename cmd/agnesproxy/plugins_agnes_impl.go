//go:build agnes

// bindAgnesPlugin 的真实现（仅 "agnes" tag 构建存在；见 shellface.go）。
package main

import (
	"sync/atomic"
	"time"

	agnesplugin "agnesproxy/plugins/agnes"
)

func init() {
	bindAgnesPlugin = func(hooks shellHooksAll, version string) agnesFace {
		agnesplugin.SetVersion(version)
		agnesplugin.WireShell(agnesplugin.ShellHooks{
			InternalSecret: hooks.InternalSecret,
			AutostartOn:    hooks.AutostartOn,
			AutostartSet:   hooks.AutostartSet,
			LocalIP:        hooks.LocalIP,
			RequestRestart: hooks.RequestRestart,
			RequestStop:    hooks.RequestStop,
			LogTail:        hooks.LogTail,
			NotifyHealth:   hooks.NotifyHealth,
			Port:           hooks.Port,
			SetPort:        hooks.SetPort,
		})
		return &agnesFaceImpl{agnesplugin.Loaded()}
	}
}

// agnesFaceImpl 把 *agnesplugin.Plugin 适配成壳侧 agnesFace（SelftestFacade
// 的返回类型从插件具体类型收敛到 selftestFace）。
type agnesFaceImpl struct{ p *agnesplugin.Plugin }

func (f *agnesFaceImpl) HealthData() (int, int, int) { return f.p.HealthData() }
func (f *agnesFaceImpl) IssueToken(oneShot bool) (string, time.Duration) {
	return f.p.IssueToken(oneShot)
}
func (f *agnesFaceImpl) RunPersistLoop() { f.p.RunPersistLoop() }
func (f *agnesFaceImpl) Shutdown()       { f.p.Shutdown() }
func (f *agnesFaceImpl) SelftestFacade() selftestFace {
	s := f.p.Selftest()
	if s == nil {
		return nil
	}
	return s
}

// agnesIcons 暴露托盘图标（图标随插件走 ui 包；无插件构建由 shellface 的兜底供）。
func agnesIcons() (icon, warn []byte) {
	return agnesplugin.Icon(), agnesplugin.WarnIcon()
}

// agnesPortRef 是绑定时需要的端口指针别名（壳直接传 *atomic.Int32）。
var _ = atomic.Int32{}
