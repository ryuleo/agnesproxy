// Package tray 封装托盘图标与菜单。
//
// 为什么要有这一层而不是直接调 energye/systray：
//  1. 库的 Run() 阻塞且要求调用者持有 OS 线程，且**初始化失败只写日志不报错**
//     （registerSystray 失败后 onReady 永不触发）——直接调用会得到一个「进程活着、
//     图标不在、也没人知道」的状态。M0 就踩过一次：溢出区按钮数 +1 让我们误判成功。
//  2. Windows 下一次双击会依次派发 OnClick、OnDClick、OnClick（M0 实测整串 229ms），
//     不去抖就会连开三个面板标签，而每个标签各自兑换令牌 ⇒ 前两个立刻失效。
//  3. 退出必须等 NIM_DELETE 走完，否则任务栏溢出区会留一个点不动的幽灵图标（M0 实测）。
//
// 本包分两半：纯逻辑（TooltipText / MenuSpec / Debouncer，可单测）
// 与薄包装（Run / Quit / SetTooltip / SetWarning，直接转发 systray）。
package tray

import (
	"errors"
	"fmt"
	"runtime"
	"sync"
	"time"

	"github.com/energye/systray"
)

// 菜单文案：不用 emoji。Win32 菜单走 GDI，不支持彩色字体（COLR），
// 写 emoji 只会得到一块豆腐，而且不同系统版本块数还不一样。
const (
	MenuOpen     = "打开主界面"
	MenuSettings = "系统设置"
	MenuLogs     = "查看日志"
	MenuRestart  = "重启服务"
	MenuQuit     = "退出"
)

// ReadyTimeout 是「按下启动后多久没出现图标就认定托盘不可用」的上限。
// 超过它就返回 ErrNotReady，让主程序退回无托盘模式（仍然把服务跑起来），
// 而不是静静挂着一个空进程。
const ReadyTimeout = 3 * time.Second

// DClickDebounce 是单击/双击合并窗口。M0 实测一次双击的三个事件总跨度 229ms，
// 400ms 足够覆盖，又短到让单击「几乎立刻」有反应。
const DClickDebounce = 400 * time.Millisecond

// QuitTimeout 是等待图标从任务栏消失的上限。
const QuitTimeout = 3 * time.Second

// ErrNotReady 表示托盘在 ReadyTimeout 内没有就绪（注册失败或系统没有通知区域）。
var ErrNotReady = errors.New("tray: 托盘未就绪")

// Health 是 tooltip 需要的健康度快照，由主程序定时喂进来。
type Health struct {
	Healthy int // 当前可用 key 数
	Total   int // key 总数
	Today   int // 今日请求次数
}

// TooltipText 生成托盘悬停文案（FR-13.2）。
//
// Windows 的 SetTitle 在 systray v1.0.3 里是空实现（systray_windows.go:1012），
// 所以健康度只能走 tooltip，别指望标题栏。
func TooltipText(h Health) string {
	switch {
	case h.Total == 0:
		return "未加载到可用 key · 请在面板点「添加」"
	case h.Healthy == 0:
		return fmt.Sprintf("全部 key 不可用（0/%d） · 今日 %d 次", h.Total, h.Today)
	default:
		return fmt.Sprintf("健康 key %d/%d · 今日 %d 次", h.Healthy, h.Total, h.Today)
	}
}

// AllDown 表示该换警示图标了（全挂时换红图标，比只看 tooltip 容易发现）。
func AllDown(h Health) bool { return h.Total == 0 || h.Healthy == 0 }

// Actions 是托盘菜单与双击的回调。三个回调都必须是「立刻返回」的，
// 它们运行在消息循环的 goroutine 上，阻塞它会让整个托盘点不动。
type Actions struct {
	Open func()
	// Settings 打开面板「设置」页（托盘右键「系统设置」）。本机会话可直接
	// 重置管理密码——这是忘记密码时的兜底入口。
	Settings func()
	Logs     func()
	// Restart 是「原地重启本服务」。它必须是异步的：回调里只能「拉起新实例 +
	// 请求本进程退出」，绝不能自己 Wait 新进程 —— 那会把托盘消息循环卡死。
	Restart func()
	Quit    func()
	// Ready 在图标真的建好之后回调（此时 SetIcon/SetTooltip 才生效）。
	// 它存在的理由：主程序要能测出「双击 exe → 托盘可用」的耗时（FR-11.14），
	// 以及在就绪后才开始推送 tooltip（早于它就绪的调用会被 systray 静默丢弃）。
	Ready func()
}

// MenuSpec 返回菜单项（顺序即显示顺序；配置与密码一律进面板，「系统设置」
// 是进入设置页的快捷入口，见 SRS FR-13）。
//
// 「重启服务」是 v1.24 应要求加的（用户 m07165/m07166：右键要一个重启按钮）。
// 它排在退出之前：两者都是终结性动作，但重启无损失、可常用，退出要二次确认。
func MenuSpec() []string { return []string{MenuOpen, MenuSettings, MenuLogs, MenuRestart, MenuQuit} }

// Debouncer 把「同一意图的连击」合并成一次触发。
// 单独拿出来的原因是：它是这一层唯一的逻辑，能用假时钟精确单测，
// 而不必真的去点一次托盘图标。
type Debouncer struct {
	window time.Duration
	now    func() time.Time
	fire   func()

	mu      sync.Mutex
	pending int64 // 待触发的序号；0 表示没有待触发
}

// NewDebouncer 建一个去抖器。window<=0 时用 DClickDebounce。
func NewDebouncer(window time.Duration, fire func()) *Debouncer {
	if window <= 0 {
		window = DClickDebounce
	}
	if fire == nil {
		fire = func() {}
	}
	return &Debouncer{window: window, now: time.Now, fire: fire}
}

// SetClock 注入时钟（测试用）。
func (d *Debouncer) SetClock(now func() time.Time) {
	if now == nil {
		now = time.Now
	}
	d.mu.Lock()
	d.now = now
	d.mu.Unlock()
}

// Trigger 记一次点击。窗口内重复调用只会合并成一次触发，且窗口从最后一次点击重新计时。
// 返回 true 表示这次点击落在合并窗口里（调用方可据此跳过日志）。
func (d *Debouncer) Trigger() bool {
	d.mu.Lock()
	merged := d.pending != 0
	d.pending++
	seq := d.pending
	window := d.window
	d.mu.Unlock()

	time.AfterFunc(window, func() {
		d.mu.Lock()
		latest := d.pending == seq
		if latest {
			d.pending = 0
		}
		d.mu.Unlock()
		if latest {
			d.fire()
		}
	})
	return merged
}

// Cancel 丢弃尚未触发的合并窗口（退出前调用，避免已经关掉的窗口又弹出来）。
func (d *Debouncer) Cancel() {
	d.mu.Lock()
	d.pending = 0
	d.mu.Unlock()
}

var (
	readyMu sync.Mutex
	readyCh chan struct{}
)

// Ready 返回「托盘已就绪」的通道；就绪即关闭。未启动过托盘时返回 nil。
// 存在的理由：systray 的调用不能在窗口建好前生效（会静默丢），main 需要知道
// 什么时候可以开始更新 tooltip/图标。
func Ready() <-chan struct{} {
	readyMu.Lock()
	defer readyMu.Unlock()
	return readyCh
}

var (
	stateMu    sync.Mutex
	normalIcon []byte
	warnIcon   []byte
	exitCh     chan struct{}
	debounce   *Debouncer
	warnShown  bool
)

// Run 启动托盘并阻塞到退出。
//
// 它会：建菜单（恰好三项）→ 设置常态图标与 tooltip → 装单击/双击去抖 → 等退出。
// 若 ReadyTimeout 内没就绪，返回 ErrNotReady（图标不会出现，但函数已返回，
// 主程序可以据此决定是否继续以无托盘方式提供服务）。
func Run(icon, warn []byte, h Health, a Actions) error {
	// 没有桌面会话就不启动：非 Windows 上库会在 DBus 连不上时 nil 解引用 panic，
	// 而托盘只是锦上添花，绝不该带走正在转发/轮询的代理进程（见 session_other.go）。
	if !sessionUsable() {
		return ErrNotReady
	}
	stateMu.Lock()
	normalIcon, warnIcon = icon, warn
	stateMu.Unlock()

	ready := make(chan struct{})
	exited := make(chan struct{})
	// failed 单独一条通道：库在部分环境里会 panic（见上），用 recover 兜住后
	// 让 Run 走「托盘不可用」分支，而不是让 panic 从 goroutine 冒到进程。
	failed := make(chan struct{})
	readyMu.Lock()
	readyCh = ready
	readyMu.Unlock()

	go func() {
		// LockOSThread 必须在这个 goroutine 内部调用：Windows 消息循环绑在
		// 创建窗口的那个 OS 线程上，goroutine 一旦被调度到别的线程，消息就再也收不到了。
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		defer func() {
			if r := recover(); r != nil {
				close(failed)
			}
		}()

		systray.Run(func() {
			buildMenu(h, a)
			if a.Ready != nil {
				a.Ready()
			}
			close(ready)
		}, func() {
			close(exited)
		})
	}()

	select {
	case <-ready:
	case <-exited:
		return ErrNotReady
	case <-failed:
		return ErrNotReady
	case <-time.After(ReadyTimeout):
		return ErrNotReady
	}

	stateMu.Lock()
	exitCh = exited
	stateMu.Unlock()

	select {
	case <-exited:
	case <-failed: // 就绪后又崩了：托盘没了，但服务继续
	}
	return nil
}

func buildMenu(h Health, a Actions) {
	systray.SetIcon(pickIcon(h, false))
	systray.SetTooltip(TooltipText(h))

	open := systray.AddMenuItem(MenuOpen, "打开 agnes 代理面板")
	settings := systray.AddMenuItem(MenuSettings, "打开系统设置（密码、端口、监听地址）")
	logs := systray.AddMenuItem(MenuLogs, "打开日志目录")
	restart := systray.AddMenuItem(MenuRestart, "重启代理服务（在途请求会先结束）")
	quit := systray.AddMenuItem(MenuQuit, "停止代理并退出")

	// 双击（以及单击）都走同一个去抖器，保证「一次手势 = 一个标签页」。
	d := NewDebouncer(DClickDebounce, func() {
		if a.Open != nil {
			a.Open()
		}
	})
	stateMu.Lock()
	debounce = d
	stateMu.Unlock()

	systray.SetOnClick(func(systray.IMenu) { d.Trigger() })
	systray.SetOnDClick(func(systray.IMenu) { d.Trigger() })
	// 不设 SetOnRClick：默认行为就是右键弹菜单，M0 实测三项菜单文字与回调都正常。

	open.Click(func() {
		d.Cancel()
		if a.Open != nil {
			a.Open()
		}
	})
	settings.Click(func() {
		d.Cancel() // 与「打开主界面」同理：菜单点开前可能攒下单击事件
		if a.Settings != nil {
			a.Settings()
		}
	})
	logs.Click(func() {
		if a.Logs != nil {
			a.Logs()
		}
	})
	restart.Click(func() {
		d.Cancel() // 菜单点开后可能已攒下单击事件，不取消会顺手开一个面板
		if a.Restart != nil {
			a.Restart()
		}
	})
	quit.Click(func() {
		d.Cancel()
		if a.Quit != nil {
			a.Quit()
		}
		if !Quit(QuitTimeout) {
			// 走到这里说明 NIM_DELETE 没能按时完成，任务栏多半留了幽灵图标；
			// 交给调用方去记日志，这里不 panic（用户按了退出，不该看到崩溃）。
			return
		}
	})
}

func pickIcon(h Health, warn bool) []byte {
	stateMu.Lock()
	normal, warning := normalIcon, warnIcon
	stateMu.Unlock()
	if warn || AllDown(h) {
		if len(warning) > 0 {
			return warning
		}
	}
	return normal
}

// SetHealth 更新 tooltip，并在「全挂/恢复」翻转时切换图标（FR-13.2）。
func SetHealth(h Health) {
	stateMu.Lock()
	changing := AllDown(h) != warnShown
	warnShown = AllDown(h)
	stateMu.Unlock()

	systray.SetTooltip(TooltipText(h))
	if changing {
		systray.SetIcon(pickIcon(h, false))
	}
}

// SetTooltip 直接改悬停文案。
func SetTooltip(s string) { systray.SetTooltip(s) }

// SetWarning 强制切到警示图标（手动测试 / 冒烟用）。
func SetWarning(on bool) {
	stateMu.Lock()
	warnShown = on
	stateMu.Unlock()
	systray.SetIcon(pickIcon(Health{Healthy: 1, Total: 1}, on))
}

// Quit 请求退出并等待图标真正被移除（NIM_DELETE 在 WM_DESTROY 里执行，
// 直接 os.Exit 会跳过它 ⇒ Windows 任务栏残留幽灵图标，M0 实测过）。
// 返回 false 表示超时未确认移除。
func Quit(timeout time.Duration) bool {
	if timeout <= 0 {
		timeout = QuitTimeout
	}
	stateMu.Lock()
	ch := exitCh
	d := debounce
	stateMu.Unlock()

	if d != nil {
		d.Cancel()
	}
	if ch == nil {
		// Run 还没走到注册退出通道（或托盘从未就绪）：至少把手势停掉再请求退出。
		systray.Quit()
		return true
	}

	select {
	case <-ch:
		return true
	default:
	}

	systray.Quit()
	select {
	case <-ch:
		return true
	case <-time.After(timeout):
		return false
	}
}

// ResetForTest 清空包级状态，避免测试之间互相污染。
func ResetForTest() {
	stateMu.Lock()
	defer stateMu.Unlock()
	normalIcon, warnIcon, exitCh, debounce, warnShown = nil, nil, nil, nil, false
}
