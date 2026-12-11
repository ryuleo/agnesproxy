// Package host 是插件宿主运行时：注册表装载、三层开关（enabled/lazy/激活）、
// per-plugin panic 隔离、收尾队列。
//
// 边界：host 不 import 任何插件；插件只 import internal/plugin
// 契约。host 拿到的全是 plugin.Plugin 接口值，能力靠类型断言。
//
// 隔离立场（评审后补强）：各插件活在同一 Go runtime，
// 隔离等级是「包边界 + 纪律」，防不住写飞的 goroutine 把进程带崩；但
// HTTP handler、Mount 与激活路径的 panic 必须被拦在插件边界上——
// panic 的插件标记故障态、该插件后续请求 500，其他插件与 catch-all 照常。
//
// 锁纪律（-race 实测教训）：调用 p.Mount / Activate / 插件 handler 时
// **绝不持有 h.mu** —— 插件在 Mount 里 RegisterRoute 要拿同一把锁，
// sync.Mutex 不可重入，锁内回调等于当场死锁（首版测试 600s 超时的根因）。
package host

import (
	"context"
	"fmt"
	"net/http"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"sync"

	"agnesproxy/internal/plugin"
)

// 编译期断言：view 必须满足 plugin.Host 契约（形状变了这里立刻红）。
var _ plugin.Host = (*view)(nil)

// Switches 是一个插件的运行时开关（来自宿主 config.json 的 plugins 段，§4.1）。
type Switches struct {
	Enabled bool `json:"enabled"` // false ⇒ 路由不登记、StatusJSON 报 disabled、零副作用
	Lazy    bool `json:"lazy"`    // true  ⇒ 挂路由但惰性激活，首个请求触发 Activate
}

// Deps 是宿主回调，由壳（cmd/agnesproxy）注入。
type Deps struct {
	Audit       func(msg string)
	OpenBrowser func(url string)
	// Auth 包一层「必须登录」鉴权（装配时指向 admin.Server 的会话包装）。
	// nil 时直通（selftest/单测场景），插件不得依赖「Auth 一定存在」。
	Auth func(h http.HandlerFunc) http.HandlerFunc
}

// Host 既是宿主运行时，也向每个插件发放一个 plugin.Host 视图（view，
// 绑定插件名，防一个插件替别的插件登记路由）。
type Host struct {
	d       Deps
	dataDir string
	ctx     context.Context

	mu       sync.Mutex
	mounted  map[string]*entry // name → 条目
	prefixes []string          // 已登记前缀（登记序，供上层分流循环）
	handlers map[string]http.Handler
	catchAll http.Handler // 实现了 CatchAll 且 enabled 的插件（当前=agnes）；nil ⇒ 上层回 404
	// catchAllName 记录它属于谁（日志、防重复声明与 selftest 用）。
	catchAllName string
	shutdown     []namedFunc // 已激活插件的收尾（登记序）
}

type entry struct {
	p      plugin.Plugin
	sw     Switches
	state  string // "dormant"（懒，未激活）| "active" | "fault"（Mount/激活曾失败或 panic）
	actErr error  // 激活失败缓存（不逐请求重试；「重试激活」显式重置）
}

type namedFunc struct {
	name string
	fn   func()
}

// New 构造宿主。dataDir 为 exe 同目录（FR-11.1）。
func New(ctx context.Context, dataDir string, d Deps) *Host {
	return &Host{
		d:        d,
		dataDir:  dataDir,
		ctx:      ctx,
		mounted:  map[string]*entry{},
		handlers: map[string]http.Handler{},
	}
}

// MountAll 依序挂载插件（启动期顺序调用，无并发）。开关表缺某个插件名 ⇒
// 默认 enabled 且不 lazy（宽容策略：config.json 没有 plugins 段时行为与无开关一致）。
func (h *Host) MountAll(plugins []plugin.Plugin, sw map[string]Switches) error {
	for _, p := range plugins {
		s, ok := sw[p.Name()]
		if !ok {
			s = Switches{Enabled: true}
		}
		if err := h.mount(p, s); err != nil {
			return fmt.Errorf("插件 %s 挂载失败: %w", p.Name(), err)
		}
	}
	return nil
}

func (h *Host) mount(p plugin.Plugin, sw Switches) error {
	h.mu.Lock()
	if _, dup := h.mounted[p.Name()]; dup {
		h.mu.Unlock()
		return fmt.Errorf("插件 %q 重复挂载", p.Name())
	}
	m := &entry{p: p, sw: sw, state: "dormant"}
	h.mounted[p.Name()] = m
	h.mu.Unlock() // Mount 必须在锁外调（锁纪律见包注释）

	if !sw.Enabled {
		return nil // disabled：不调 Mount、不登记路由，StatusJSON 如实报 disabled
	}

	defer func() {
		if r := recover(); r != nil {
			h.auditf("插件 %s Mount panic（已隔离）: %v", p.Name(), r)
			h.mu.Lock()
			m.state = "fault"
			h.mu.Unlock()
		}
	}()
	if err := p.Mount(&view{h: h, name: p.Name()}); err != nil {
		h.mu.Lock()
		m.state = "fault"
		h.mu.Unlock()
		return err
	}

	// 激活时机：lazy 且实现了 Activator 才等首个请求；其余（含 agnes 这种
	// 无 Activator 的）挂载即激活——收尾队列此刻登记，休眠插件零收尾。
	if _, isAct := p.(plugin.Activator); isAct && sw.Lazy {
		return nil // 保持 dormant，wrap 里 once 激活
	}
	h.activateEntry(m)
	return nil
}

// activateEntry 激活一个插件条目：调 Activate（若有）、置 active、登记收尾。
// 三类失败（Activate 返回错误 / Activate panic）都收敛为 fault + actErr 缓存，
// 该插件后续请求 500，宿主与其他插件不受影响。
func (h *Host) activateEntry(m *entry) {
	defer func() {
		if r := recover(); r != nil {
			h.auditf("插件 %s 激活 panic（已隔离）: %v", m.p.Name(), r)
			h.mu.Lock()
			m.state = "fault"
			m.actErr = fmt.Errorf("激活 panic: %v", r)
			h.mu.Unlock()
		}
	}()
	if a, ok := m.p.(plugin.Activator); ok {
		if err := a.Activate(h.ctx); err != nil {
			h.auditf("插件 %s 激活失败: %v", m.p.Name(), err)
			h.mu.Lock()
			m.state = "fault"
			m.actErr = err
			h.mu.Unlock()
			return
		}
	}
	h.mu.Lock()
	m.state = "active"
	h.mu.Unlock()
	if sd, ok := m.p.(plugin.Shutdowner); ok {
		h.mu.Lock()
		h.shutdown = append(h.shutdown, namedFunc{m.p.Name(), sd.Shutdown})
		h.mu.Unlock()
	}
	h.auditf("插件 %s 已激活", m.p.Name())
}

// ---- view：发给单个插件的 plugin.Host 视图 ----

type view struct {
	h    *Host
	name string
}

func (v *view) DataDir() string              { return v.h.dataDir }
func (v *view) PluginDir(name string) string { return filepath.Join(v.h.dataDir, "plugins", name) }
func (v *view) Audit(msg string)             { v.h.auditf("%s", "["+v.name+"] "+msg) }

func (v *view) OpenBrowser(url string) {
	if v.h.d.OpenBrowser != nil {
		v.h.d.OpenBrowser(url)
	}
}

func (v *view) Auth(next http.HandlerFunc) http.HandlerFunc {
	if v.h.d.Auth == nil {
		return next
	}
	return v.h.d.Auth(next)
}

// RegisterRoute 登记一条路由。pattern 可以是：
//   - 精确路径（如 "/"、"/status"、"/favicon.ico"）——分流时全等匹配；
//   - 前缀（如 "/static/"、"/assets/"）——必须以 / 结尾，分流时 HasPrefix 匹配。
//
// 唯一禁的是**前缀 "/"**（即以 / 结尾的根前缀）：它会把 catch-all 全吞掉
// （复刻 admin.route 的防吞纪律）。精确路径 "/" 是面板首页，合法——
// agnes 挂载 admin 全表时它必须能进来（首版守卫误伤，selftest 抓到）。
func (v *view) RegisterRoute(pattern string, hnd http.Handler) error {
	if pattern == "" {
		return fmt.Errorf("插件 %s 登记了空路径", v.name)
	}
	if !strings.HasPrefix(pattern, "/") {
		return fmt.Errorf("插件 %s 登记的路径必须以 / 开头：%q", v.name, pattern)
	}
	if hnd == nil {
		return fmt.Errorf("插件 %s 登记了 nil handler：%q", v.name, pattern)
	}
	// 形态判定："/" 本身视为**精确路径**（agnes 面板首页需要它）；
	// 其余以 / 结尾的才是前缀。根前缀没有任何合法登记场景（会吞 catch-all），
	// 防吞纪律由「没有别的入口能登记出根前缀」保持。
	isPrefix := strings.HasSuffix(pattern, "/") && len(pattern) > 1
	if isPrefix && strings.TrimSuffix(pattern, "/") == "" {
		return fmt.Errorf("插件 %s 试图登记前缀 %q：禁登根前缀（会吞掉 catch-all）", v.name, pattern)
	}
	v.h.mu.Lock()
	defer v.h.mu.Unlock()
	// 去重按**原始串**：精确 "/keys" 与前缀 "/keys/" 是两条不同的合法路由
	//（admin 同时有 GET /keys 与 /keys/{id}），归一化会误伤（selftest 抓到）。
	for _, p := range v.h.prefixes {
		if p == pattern {
			return fmt.Errorf("插件 %s 重复登记路径 %q", v.name, pattern)
		}
	}
	e := v.h.mounted[v.name]
	if e == nil || e.state == "fault" {
		return fmt.Errorf("插件 %s 未挂载成功，不许登记路由", v.name)
	}
	v.h.prefixes = append(v.h.prefixes, pattern)
	v.h.handlers[pattern] = v.h.wrap(v.name, e, hnd)
	v.h.auditf("插件 %s 登记路由 %s", v.name, pattern)
	return nil
}

func (v *view) OnShutdown(fn func()) {
	if fn == nil {
		return
	}
	v.h.mu.Lock()
	defer v.h.mu.Unlock()
	e := v.h.mounted[v.name]
	if e == nil || e.state != "active" {
		return // 未激活插件不许预埋收尾（激活路径会重新收）
	}
	v.h.shutdown = append(v.h.shutdown, namedFunc{v.name, fn})
}

// PluginsSnapshot 转发给宿主注册表（agnes 经扩展口取 /status.plugins 数据源）。
func (v *view) PluginsSnapshot() []map[string]any { return v.h.PluginsSnapshot() }

// ---- 分流供出口 ----

// Prefixes 返回已登记的插件前缀（登记序拷贝）。上层分流循环逐前缀
// strings.HasPrefix 匹配，命中即交给 Handler(prefix)。
func (h *Host) Prefixes() []string {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]string, len(h.prefixes))
	copy(out, h.prefixes)
	return out
}

// Handler 取某前缀的处理器（miss 返回 nil）。
func (h *Host) Handler(prefix string) http.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.handlers[prefix]
}

// CatchAll 返回兜底转发处理器；没有可用插件时 nil（上层回 404 + 提示）。
func (h *Host) CatchAll() http.Handler {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.catchAll
}

// SetCatchAll 供插件经 view 声明兜底能力（当前只有 agnes）。
func (v *view) SetCatchAll(hnd http.Handler) error {
	if hnd == nil {
		return fmt.Errorf("插件 %s 设了 nil catch-all", v.name)
	}
	v.h.mu.Lock()
	defer v.h.mu.Unlock()
	if v.h.catchAll != nil {
		return fmt.Errorf("catch-all 已被 %q 占用，插件 %s 不得再声明", v.h.catchAllName, v.name)
	}
	v.h.catchAll = v.h.wrap(v.name, v.h.mounted[v.name], hnd)
	v.h.catchAllName = v.name
	return nil
}

// StatusPlugins 产出 /status.plugins 数组（免登录纪律：只含名称与状态）。
// 同时是 agnes 插件经 pluginsSnapshotHost 扩展口取的快照（§6.3）。
func (h *Host) StatusPlugins() []map[string]any { return h.PluginsSnapshot() }

// PluginsSnapshot 是扩展口方法（plugins/agnes 以本地接口断言调用，避免 import 本包）。
func (h *Host) PluginsSnapshot() []map[string]any {
	h.mu.Lock()
	defer h.mu.Unlock()
	names := make([]string, 0, len(h.mounted))
	for n := range h.mounted {
		names = append(names, n)
	}
	sort.Strings(names)
	out := make([]map[string]any, 0, len(names))
	for _, n := range names {
		m := h.mounted[n]
		out = append(out, map[string]any{
			"name":    n,
			"enabled": m.sw.Enabled,
			"state":   m.state,
		})
	}
	return out
}

// Shutdown 按 FR-13.5 扩展顺序收尾：只有已激活插件在队列里（休眠/故障的天然缺席）。
func (h *Host) Shutdown() {
	h.mu.Lock()
	fns := h.shutdown
	h.shutdown = nil
	h.mu.Unlock()
	for _, nf := range fns {
		safeCall(nf.name, nf.fn)
	}
}

// ---- 核心：wrap = per-plugin recover（最外层） + 惰性激活 ----

func (h *Host) wrap(name string, e *entry, next http.Handler) http.Handler {
	var once sync.Once
	lazy := func() {
		if _, isAct := e.p.(plugin.Activator); !isAct {
			return // 非懒插件已在 mount 时激活
		}
		h.auditf("插件 %s 首次访问，激活…", name)
		h.activateEntry(e)
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				h.auditf("插件 %s handler panic（已隔离）: %v\n%s", name, rec, debug.Stack())
				http.Error(w, "插件 "+name+" 内部错误（已记录日志）", http.StatusInternalServerError)
			}
		}()
		h.mu.Lock()
		st := e.state
		h.mu.Unlock()
		if st == "dormant" {
			once.Do(lazy)
			h.mu.Lock()
			st = e.state
			h.mu.Unlock()
		}
		if st == "fault" {
			// fault 可能来自 Mount 失败、激活失败或激活 panic：
			// actErr 有值给具体原因；Mount panic 没有原因就给通用文案。
			h.mu.Lock()
			aerr := e.actErr
			h.mu.Unlock()
			if aerr == nil {
				aerr = fmt.Errorf("插件装配失败（详见运行日志）")
			}
			http.Error(w, "插件 "+name+" 激活失败: "+aerr.Error(), http.StatusInternalServerError)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// ---- 内部工具 ----

func (h *Host) auditf(format string, args ...any) {
	if h.d.Audit != nil {
		h.d.Audit(fmt.Sprintf(format, args...))
	}
}

func safeCall(name string, fn func()) {
	defer func() {
		if r := recover(); r != nil {
			fmt.Printf("[plugin:%s] shutdown panic: %v\n", name, r)
		}
	}()
	fn()
}
