package host

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"agnesproxy/internal/plugin"
)

// 测试里插件实现的 Host 类型直接用契约接口。
type pluginHost = plugin.Host

// ---- 测试桩 ----

type stubPlugin struct {
	name          string
	mountErr      error
	panics        bool
	routePfx      string // Mount 时登记的前缀（空 = 不登记）
	handler       http.Handler
	activator     bool
	activatePanic bool
	activateErr   error
	actCalls      atomic.Int32
	handlerPanic  bool
	shutdowns     *[]string // Shutdown 顺序记录（指向测试 slice）
}

func (s *stubPlugin) Name() string    { return s.name }
func (s *stubPlugin) Version() string { return "0.0.0-stub" }
func (s *stubPlugin) StatusJSON() any { return map[string]any{"name": s.name} }
func (s *stubPlugin) Mount(h pluginHost) error {
	if s.panics {
		panic("mount boom")
	}
	if s.routePfx != "" {
		hh := s.handler
		if hh == nil {
			hh = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if s.handlerPanic {
					panic("handler boom")
				}
				w.WriteHeader(200)
			})
		}
		if err := h.RegisterRoute(s.routePfx, hh); err != nil {
			return err
		}
	}
	return s.mountErr
}

func (s *stubPlugin) Activate(ctx context.Context) error {
	s.actCalls.Add(1)
	if s.activatePanic {
		panic("activate boom")
	}
	return s.activateErr
}

func (s *stubPlugin) Shutdown() {
	if s.shutdowns != nil {
		*s.shutdowns = append(*s.shutdowns, s.name)
	}
}

// ---- Deps 构造 ----

func testHost(t *testing.T, audit *[]string) *Host {
	t.Helper()
	d := Deps{Audit: func(msg string) {
		if audit != nil {
			*audit = append(*audit, msg)
		}
	}}
	return New(context.Background(), t.TempDir(), d)
}

// ---- 用例 ----

func TestDisabledPluginNoRoutes(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "demo", routePfx: "/demo"}
	if err := h.MountAll([]plugin.Plugin{stub}, map[string]Switches{
		"demo": {Enabled: false},
	}); err != nil {
		t.Fatal(err)
	}
	if pfx := h.Prefixes(); len(pfx) != 0 {
		t.Fatalf("disabled 插件不得登记路由，得到 %v", pfx)
	}
	// disabled 时 Mount 都不该被调：用前缀注册副作用验证——
	// routePfx 非空但没登记 ⇒ Mount 未被调用 ✓（上面已断言）。
	sp := h.StatusPlugins()
	if len(sp) != 1 || sp[0]["enabled"] != false || sp[0]["state"] != "dormant" {
		t.Fatalf("StatusPlugins 应报 enabled=false / dormant，得到 %v", sp)
	}
}

func TestLazyActivatesOnce(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "demo", routePfx: "/demo", activator: true}
	if err := h.MountAll([]plugin.Plugin{stub}, map[string]Switches{
		"demo": {Enabled: true, Lazy: true},
	}); err != nil {
		t.Fatal(err)
	}
	hnd := h.Handler("/demo")
	if hnd == nil {
		t.Fatal("/demo 应有处理器")
	}
	// 50 并发首击：激活必须恰好一次（-race 门禁覆盖 data race）。
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			hnd.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/demo", nil))
		}()
	}
	wg.Wait()
	if got := stub.actCalls.Load(); got != 1 {
		t.Fatalf("并发首击 50 次，Activate 应恰好 1 次，得到 %d", got)
	}
}

func TestLazyActivateErrorCached(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "demo", routePfx: "/demo", activator: true,
		activateErr: context.DeadlineExceeded}
	_ = h.MountAll([]plugin.Plugin{stub}, map[string]Switches{"demo": {Enabled: true, Lazy: true}})
	hnd := h.Handler("/demo")
	rec := httptest.NewRecorder()
	hnd.ServeHTTP(rec, httptest.NewRequest("GET", "/demo", nil))
	if rec.Code != 500 {
		t.Fatalf("激活失败应 500，得到 %d", rec.Code)
	}
	if got := stub.actCalls.Load(); got != 1 {
		t.Fatalf("激活失败必须缓存不重试（1 次），得到 %d", got)
	}
}

func TestActivatePanicIsolated(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "boom", routePfx: "/boom", activator: true, activatePanic: true}
	_ = h.MountAll([]plugin.Plugin{stub}, map[string]Switches{"boom": {Enabled: true, Lazy: true}})
	rec := httptest.NewRecorder()
	h.Handler("/boom").ServeHTTP(rec, httptest.NewRequest("GET", "/boom", nil))
	if rec.Code != 500 {
		t.Fatalf("激活 panic 应被拦成 500，得到 %d", rec.Code)
	}
}

func TestHandlerPanicIsolated(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "boom", routePfx: "/boom", handlerPanic: true}
	_ = h.MountAll([]plugin.Plugin{stub}, map[string]Switches{"boom": {Enabled: true}})
	rec := httptest.NewRecorder()
	h.Handler("/boom").ServeHTTP(rec, httptest.NewRequest("GET", "/boom", nil))
	if rec.Code != 500 {
		t.Fatalf("handler panic 应被拦成 500，得到 %d", rec.Code)
	}
	if !strings.Contains(rec.Body.String(), "boom") {
		t.Fatalf("500 文案应含插件名，得到 %q", rec.Body.String())
	}
}

// 重复登记同一路径必拒；"/" 本身是合法精确路径（面板首页），重复登记同样拒绝。
func TestRouteRejectDuplicate(t *testing.T) {
	h := testHost(t, nil)
	err := h.MountAll([]plugin.Plugin{&exactRootPlugin{name: "er"}}, nil)
	if err != nil {
		t.Fatalf("首次登记 / 应放行，得到 %v", err)
	}
	err = h.MountAll([]plugin.Plugin{&exactRootPlugin{name: "er2"}}, nil)
	if err == nil {
		// exactRootPlugin 名字不同不会撞「重复挂载」，只会撞重复路径
		t.Fatal("重复登记 / 必须报错")
	}
	_ = h
}

// 精确路径 "/" 必须放行：agnes 面板首页靠它（首版守卫误伤，selftest 抓到）。
func TestRouteAllowsExactRoot(t *testing.T) {
	h := testHost(t, nil)
	p := &exactRootPlugin{name: "er"}
	if err := h.MountAll([]plugin.Plugin{p}, nil); err != nil {
		t.Fatalf("精确路径 / 应放行（面板首页），得到 %v", err)
	}
	if h.Handler("/") == nil {
		t.Fatal("精确路径 / 应已登记")
	}
}

type exactRootPlugin struct{ name string }

func (p *exactRootPlugin) Name() string  { return p.name }
func (*exactRootPlugin) StatusJSON() any { return nil }
func (*exactRootPlugin) Version() string { return "0.0.0-stub" }
func (p *exactRootPlugin) Mount(h pluginHost) error {
	return h.RegisterRoute("/", http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
}

type routeErrPlugin struct{ pfx string }

func (r *routeErrPlugin) Name() string    { return "r" }
func (r *routeErrPlugin) Version() string { return "0.0.0-stub" }
func (r *routeErrPlugin) StatusJSON() any { return nil }
func (r *routeErrPlugin) Mount(h pluginHost) error {
	return h.RegisterRoute(r.pfx, http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
}

func TestMountPanicIsolated(t *testing.T) {
	h := testHost(t, nil)
	stub := &stubPlugin{name: "boom", panics: true}
	err := h.MountAll([]plugin.Plugin{stub}, nil)
	if err != nil {
		// mount panic 被转成 state=fault 而不是传播；MountAll 不应因 panic 失败
		t.Fatalf("Mount panic 应被隔离（state=fault），不应返回错误，得到 %v", err)
	}
	sp := h.StatusPlugins()
	if sp[0]["state"] != "fault" {
		t.Fatalf("Mount panic 后应标 fault，得到 %v", sp)
	}
}

func TestShutdownOrderActivatedOnly(t *testing.T) {
	var order []string
	h := testHost(t, nil)
	sleepy := &stubPlugin{name: "demo", routePfx: "/demo", activator: true, shutdowns: &order}
	_ = h.MountAll([]plugin.Plugin{sleepy}, map[string]Switches{"demo": {Enabled: true, Lazy: true}})
	// 不访问 ⇒ 休眠 ⇒ Shutdown 不得波及。
	h.Shutdown()
	if len(order) != 0 {
		t.Fatalf("休眠插件不得进收尾队列，得到 %v", order)
	}
	// 访问一次 ⇒ 激活 ⇒ 收尾收到。
	h.Handler("/demo").ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("GET", "/demo", nil))
	h.Shutdown()
	if len(order) != 1 || order[0] != "demo" {
		t.Fatalf("已激活插件应被收尾一次，得到 %v", order)
	}
	h.Shutdown()
	if len(order) != 1 {
		t.Fatalf("收尾队列必须一次性取空（防重复收尾），得到 %v", order)
	}
}

func TestStatusPluginsSummary(t *testing.T) {
	h := testHost(t, nil)
	a := &stubPlugin{name: "agnes", routePfx: "/x"} // 无 Activator ⇒ 挂载即 active
	b := &stubPlugin{name: "demo", routePfx: "/demo", activator: true}
	c := &stubPlugin{name: "off", routePfx: "/off"}
	_ = h.MountAll([]plugin.Plugin{a, b, c}, map[string]Switches{
		"off": {Enabled: false},
	})
	// b（demo）不配 Lazy ⇒ 即使有 Activator 也挂载即激活（开关缺失=宽容默认）。
	// 另用 d 验证 lazy:true 才保持 dormant。
	d := &stubPlugin{name: "dorm", routePfx: "/dorm", activator: true}
	_ = h.MountAll([]plugin.Plugin{d}, map[string]Switches{
		"dorm": {Enabled: true, Lazy: true},
	})
	sp := h.StatusPlugins()
	byName := map[string]map[string]any{}
	for _, m := range sp {
		byName[m["name"].(string)] = m
	}
	if byName["agnes"]["state"] != "active" {
		t.Fatalf("无 Activator 插件挂载即 active，得到 %v", byName["agnes"])
	}
	if byName["demo"]["state"] != "active" {
		t.Fatalf("有 Activator 但未配 lazy ⇒ 挂载即激活，得到 %v", byName["demo"])
	}
	if byName["dorm"]["state"] != "dormant" {
		t.Fatalf("lazy:true 应保持 dormant 等首访，得到 %v", byName["dorm"])
	}
	if byName["off"]["enabled"] != false {
		t.Fatalf("disabled 应如实上报，得到 %v", byName["off"])
	}
	// 免登录纪律：summary 只许 name/enabled/state 三个键。
	for k := range byName["agnes"] {
		if k != "name" && k != "enabled" && k != "state" {
			t.Fatalf("StatusPlugins 出现多余键 %q（/status 免登录，不得泄字段）", k)
		}
	}
}
