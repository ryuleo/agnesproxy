//go:build agnes

// shell.go：壳（cmd/agnesproxy）与 agnes 插件之间的接缝。
//
// 平台能力（锁文件密钥、注册表自启、本地 IP、原地重启、日志尾、托盘健康）是壳
// 职责，插件经 WireShell 注入的函数钩子取用——插件不 import platform/tray，
// 壳不碰池/统计内部（接缝表）。
package agnes

import (
	"sync/atomic"
	"time"

	"agnesproxy/internal/ui"
)

// Runtime 是暴露给壳的运行时句柄（壳只调这里的方法，不摸字段）。
type Runtime = runtime

// ShellHooks 是壳注入的平台能力集。全部可选：nil 钩子在插件侧走安全兜底
// （返回「不可用」或 no-op），selftest/单测可以只装需要的那几根。
type ShellHooks struct {
	InternalSecret func() string        // 锁文件唤醒密钥（FR-13.10 /wake 鉴权）
	AutostartOn    func() (bool, error) // 注册表自启状态（FR-11.12）
	AutostartSet   func(on bool) error
	LocalIP        func() string // 局域网 IP 提示（FR-13.15）
	// RequestRestart 原地重启（壳拉子进程+本进程退场）。无参：重启参数已固定，
	// 端口/监听/密码由子进程读 config.json，不再需要插件把运行时传过去。
	RequestRestart func()
	RequestStop    func()               // 面板「退出服务」→ 壳停机（FR-13.5）
	LogTail        func(n int) []string // 日志文件+内存环（壳持有句柄）
	NotifyHealth   func()               // 托盘 tooltip 刷新（壳持有托盘）
	Port           *atomic.Int32        // 壳 bind 后回填；/status 回显
	// SetPort 落盘监听端口（壳级 config.json）。端口是壳的 bind 职责，
	// 插件只在面板上提供入口；实现方负责可用性校验（试绑）。
	SetPort func(port int) error
}

// WireShell 在插件 Mount 之前调用（壳 newApp 里）。重复调用 = 后者覆盖。
func WireShell(h ShellHooks) {
	internalSecretHook = h.InternalSecret
	autostartEnabledHook = h.AutostartOn
	setAutostartHook = h.AutostartSet
	localIPHook = h.LocalIP
	requestRestartHook = h.RequestRestart
	logTailHook = h.LogTail
	notifyHealthHook = h.NotifyHealth
	portHook = h.Port
	setPortHook = h.SetPort
	if h.RequestStop != nil {
		requestStopHook = h.RequestStop
	}
}

var portHook *atomic.Int32
var requestStopHook func()

// Loaded 返回 agnes 插件实例（壳在 MountAll 之后取）。本包 init 必然已把
// 唯一实例注册进契约包；这里直接回自己的单例——壳要能处理「agnes 被 tag
// 排除」的构建：那种构建里整个 plugins/agnes 包不参与编译，壳侧引用点
// 同样在 tag 文件里（cmd/agnesproxy/plugins_agnes.go），不会调用到这里。
func Loaded() *Plugin { return singleton }

// singleton 是 init 注册的那个实例。
var singleton = New()

// IssueToken / IssueTokenOneShot / RunPersistLoop / Icon / WarnIcon：
// 壳用的高层动作（开面板、写令牌文件、落盘循环、托盘图标）。

func (p *Plugin) IssueToken(oneShot bool) (string, time.Duration) {
	if p.r == nil {
		return "", 0
	}
	return p.r.sess.IssueToken(oneShot)
}

func (p *Plugin) IssueTokenOneShot() (string, time.Duration) {
	return p.IssueToken(true)
}

func (p *Plugin) RunPersistLoop() {
	if p.r != nil {
		p.r.PersistLoop()
	}
}

// Icon / WarnIcon 转发 ui 包（壳原来直接 import ui；改经插件转发，
// 壳对「托盘图标来自哪里」不再有认知）。
func Icon() []byte     { return ui.Icon() }
func WarnIcon() []byte { return ui.WarnIcon() }

// ---- --selftest 专用门面 ----
//
// selftest 要走生产装配路径（加测试 key → 载入 → 转发一次 → 落盘校验），
// 必然要摸编辑器/池/落盘。这是**测试后门而非面板能力**：只被 cmd 的
// runSelftest 使用，ShellHooks 与面板路由都不经过这里。

// SelftestFacade 暴露 selftest 所需的最小内部面。
type SelftestFacade struct{ p *Plugin }

// Selftest 取自检门面（插件未装配时 nil，调用方自行报错）。
func (p *Plugin) Selftest() *SelftestFacade {
	if p.r == nil {
		return nil
	}
	return &SelftestFacade{p: p}
}

// AddKey 经编辑器写测试 key（走生产密文路径，FR-1.9）。
func (f *SelftestFacade) AddKey(secret, host string) error {
	_, err := f.p.r.ed.Add(secret, host)
	return err
}

// ReloadKeys 重新解析载入池（selftest 写完 key 后调用）。
func (f *SelftestFacade) ReloadKeys() { f.p.r.loadKeys() }

// PoolSize 报池内 key 数。
func (f *SelftestFacade) PoolSize() int {
	if f.p.r.pl == nil {
		return 0
	}
	return f.p.r.pl.Size()
}

// SaveState 落盘一次（selftest 校验 state.json 可读回）。
func (f *SelftestFacade) SaveState() error { return f.p.r.saveState() }
