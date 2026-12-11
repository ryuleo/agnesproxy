//go:build agnes

// Package agnes 把 Agnes 转发代理（转发引擎 + 管理面板 + 记账）包成插件。
//
// 拆壳原则：internal/{proxy,keys,pool,classify,
// stats,admin,ui,...} 的功能代码一行不动，本包只是把它们**装配**成 plugin.Plugin——
// 等于把原 cmd/agnesproxy/app.go 的装配段与运行编排搬进插件边界，壳（cmd）
// 只剩托盘/HTTP/收尾。
//
// 依赖纪律：本包只准 import internal/plugin（契约）与「agnes 功能包」，
// 不准 import internal/host 或其他插件（契约测试锁死）。
package agnes

import (
	"fmt"
	"net/http"
	"os"

	"agnesproxy/internal/plugin"
)

func init() { plugin.Register(singleton) }

// Plugin 是 agnes 插件。
type Plugin struct {
	r *runtime
}

// New 构造插件（init 自注册用）。
func New() *Plugin             { return &Plugin{} }
func (p *Plugin) Name() string { return "agnes" }

// Version 插件自己的版本（随宿主发布号注入，不跟插件功能单独演进）。
func (p *Plugin) Version() string { return version }

// Mount 实现契约：建运行时（读配置、建池/统计/handler/admin）、登记路由。
// agnes 不声明 Activator ⇒ 宿主在挂载后立即激活，语义与拆壳前一致：
// 服务启动即转发可用。
//
// 数据目录：agnes 的 config.json/state.json/feedback.json/tasks
// 全部落 <exe目录>/plugins/agnes/（插件私有目录）；
// 日志与锁文件是宿主级，仍在 exe 根（壳职责）。
func (p *Plugin) Mount(h plugin.Host) error {
	dataDir := h.PluginDir("agnes")
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return fmt.Errorf("插件数据目录不可用 %s: %w", dataDir, err)
	}
	r, err := newRuntime(h, dataDir, version)
	if err != nil {
		return err
	}
	p.r = r

	// admin 的全部路由（exact+prefix）登记进宿主分流表。
	// 表由 admin 注册时自动登记（FR-10.6 教训：手抄必漏），这里整体转交。
	for _, path := range r.adm.ExactPaths() {
		if err := h.RegisterRoute(path, r.adm); err != nil {
			return err
		}
	}
	for _, pre := range r.adm.Prefixes() {
		if err := h.RegisterRoute(pre, r.adm); err != nil {
			return err
		}
	}
	// catch-all（转发引擎）：agnes 是唯一实现 CatchAll 能力的插件。
	if ca, ok := h.(catchAllHost); ok {
		if err := ca.SetCatchAll(http.Handler(r.ph)); err != nil {
			return err
		}
	}
	return nil
}

// catchAllHost 是宿主侧 CatchAll 能力的登记口（internal/host 的 *Host 满足它）。
// 不放契约包：这是宿主实现细节，独立小接口避免 plugin 包膨胀。
type catchAllHost interface {
	SetCatchAll(h http.Handler) error
}

// StatusJSON 汇入 /status.plugins[]。免登录纪律（FR-13.13）：只放名称，
// 运维细节在 admin 的 /status 原有字段里。
func (p *Plugin) StatusJSON() any {
	return map[string]any{"name": "agnes"}
}

// Shutdown 落盘最终状态（宿主按 FR-13.5 顺序调用）。
func (p *Plugin) Shutdown() {
	if p.r != nil {
		p.r.saveStateOnShutdown()
	}
}
