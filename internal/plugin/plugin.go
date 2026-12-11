// Package plugin 是插件契约：宿主与插件之间唯一的共同语言。
//
// 设计立场：
//   - 这是本包存在的唯一理由——插件不准 import 宿主内部包，宿主不准 import
//     插件；两边只认这里的一组小接口。契约改动视为破坏性变更，必须两侧同步。
//   - 无 build tag，永远编译（壳要认识插座）；合计百来行，体积可忽略。
//   - 插件代码必须完全独立成文件夹（plugins/<name>/），并各自挂包级 build tag；
//     不打 tag 时该插件的文件对编译器不存在（不是「编译了但不用」）。
//
// 可选能力用类型断言识别（Activator/CatchAll/Shutdowner/TrayObserver），
// 插件缺省即无此能力——宿主不得要求全部实现。
package plugin

import (
	"context"
	"fmt"
	"net/http"
	"sort"
	"sync"
)

// Plugin 是每个插件必须实现的最小接口。
type Plugin interface {
	// Name 返回插件标识（同时是数据目录名与 /status.plugins 的 name 字段）。
	// 必须与注册时一致，注册表按它查重。
	Name() string

	// Version 返回插件自己的版本号（随宿主发布号注入）。
	// 与宿主版本无关：宿主壳有自己的版本，插件各自跟各自的功能走。
	Version() string

	// Mount 在宿主启动期被调用：登记路由、声明能力。
	// 约束：必须快、无副作用——不读插件配置文件、不起 goroutine、
	// 不碰子进程、不做网络调用。真正的一次性初始化放 Activate。
	Mount(h Host) error

	// StatusJSON 返回汇入 /status.plugins[] 的本插件条目。
	// 纪律（对齐 FR-13.13）：不得含 key 明文、密码、令牌等敏感字段——
	// /status 免登录可读，这里只放名称与状态布尔。
	StatusJSON() any
}

// Activator 是惰性激活能力（可选）。实现了它，插件才能配 lazy=true：
// 宿主挂路由但不初始化，打到插件前缀的首个请求触发 Activate。
// Activate 必须幂等由宿主保证（once 语义），实现里不必自己加锁；
// 失败会被宿主缓存（不逐请求重试），页面用「重试激活」显式重置。
type Activator interface {
	Activate(ctx context.Context) error
}

// CatchAll 是端口兜底转发能力（可选）。当前只有 agnes 插件实现：
// 未被任何精确/前缀路由接走的请求（含 /）交给它。agnes 缺席或停用时
// 宿主回 404（带提示文案）。
type CatchAll interface {
	CatchAll() http.Handler
}

// Shutdowner 是收尾能力（可选）。宿主停机时按 FR-13.5 顺序调用；
// 只有**已激活**的插件进收尾队列，休眠的天然无事可做。
type Shutdowner interface {
	Shutdown()
}

// TrayObserver 是托盘状态观察能力（可选）。agnes 用它报告
// 「全部 key 不可用 → 换警示图标」（托盘本身是壳的私产，FR-13.4 四项菜单不动）。
type TrayObserver interface {
	// TrayState 返回警示位与 tooltip 文案；warn=true 时壳换 tray_warn.ico。
	TrayState() (warn bool, tip string)
}

// Host 是宿主提供给插件的能力面。契约包只声明形状，实现在 internal/host。
type Host interface {
	// DataDir 返回 exe 同目录（FR-11.1 的数据根，宿主级文件所在）。
	DataDir() string
	// PluginDir 返回插件私有数据目录 <exe目录>/plugins/<name>/（不代建，用时插件自己 mkdir）。
	PluginDir(name string) string
	// RegisterRoute 把路由登记进宿主分流表。pattern 可以是精确路径（"/"、
	// "/status"）或前缀（"/static/"、"/assets/"，必须以 / 结尾）。
	// 禁登根**前缀** "/"（会吞掉 catch-all，复刻 admin 防吞纪律）；
	// 精确路径 "/" 合法（agnes 面板首页）。重复路径返回错误。
	RegisterRoute(pattern string, h http.Handler) error
	// Auth 包一层「必须登录」鉴权（复用面板同一套会话，不搞第二套登录）。
	Auth(h http.HandlerFunc) http.HandlerFunc
	// Audit 把一行消息写进运行日志（/logs/tail 可见，FR-12）。
	Audit(msg string)
	// OpenBrowser 用系统默认浏览器打开 URL。
	OpenBrowser(url string)
	// OnShutdown 把 fn 注册进 FR-13.5 收尾队列（仅已激活插件会收到）。
	OnShutdown(fn func())
}

// ------------------------------------------------------------------
// 注册表：插件 init() 自注册，宿主启动时按序取走。
// ------------------------------------------------------------------

var (
	regMu    sync.Mutex
	registry []Plugin
	taken    bool
)

// Register 由插件包的 init() 调用（blank import 触发）。
// 同名重复注册直接 panic——这是装配期错误，静默容忍只会变成
// 「为什么面板里有两个同名插件」这种排查半天的事故。
func Register(p Plugin) {
	if p == nil {
		panic("plugin: Register(nil)")
	}
	regMu.Lock()
	defer regMu.Unlock()
	if taken {
		panic("plugin: 宿主已取走注册表，注册时机过晚（blank import 必须在 main 前执行）")
	}
	for _, q := range registry {
		if q.Name() == p.Name() {
			panic(fmt.Sprintf("plugin: 插件 %q 重复注册", p.Name()))
		}
	}
	registry = append(registry, p)
}

// Drain 取走全部已注册插件（宿主启动时调一次），按注册名排序保证
// 装配确定性（日志顺序、收尾顺序可复现）。取走后注册表封口：再 Register 即 panic。
func Drain() []Plugin {
	regMu.Lock()
	defer regMu.Unlock()
	taken = true
	out := make([]Plugin, len(registry))
	copy(out, registry)
	sort.Slice(out, func(i, j int) bool { return out[i].Name() < out[j].Name() })
	registry = nil
	return out
}

// RegisteredNames 供 --selftest / 测试报告当前注册了哪些插件（不改注册表）。
func RegisteredNames() []string {
	regMu.Lock()
	defer regMu.Unlock()
	names := make([]string, 0, len(registry))
	for _, p := range registry {
		names = append(names, p.Name())
	}
	sort.Strings(names)
	return names
}
