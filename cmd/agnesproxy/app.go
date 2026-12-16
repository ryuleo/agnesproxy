// Package main 是 AgnesProxy 的**壳**：
// 命令行、单实例锁、日志文件、http.Server + 分流、托盘、信号与 FR-13.5 收尾、
// 插件装载。agnes 的全部功能（转发/面板/统计/记账）住在 plugins/agnes，
// 经 plugin.Drain() 装配；壳对插件内部的唯一认知是契约接口与少量回调注入。
//
// 分流语义与拆壳前逐字节一致（FR-10.6 回归锁 routes_test.go 不变）：
// admin 的 exact/prefix 先判（经 agnes 插件登记进宿主），其余进 catch-all 转发。
package main

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"agnesproxy/internal/config"
	"agnesproxy/internal/host"
	"agnesproxy/internal/platform"
	"agnesproxy/internal/plugin"
	"agnesproxy/internal/tray"
)

// takeoverWait 是给旧实例让开的时间上限（原 restart.go 常量，重启逻辑随壳）。
const takeoverWait = 20 * time.Second

// options 是启动方式（v1.68 起不再暴露用户级命令行开关：双击即用，
// 端口/监听/密码全部走面板；只剩内部装配位）。
type options struct {
	NoTray    bool // selftest 用：不建托盘
	Open      bool // 双击启动时自动开面板（内部推导，不是参数）
	Autostart bool // 由注册表自启拉起（抑制开机弹面板）
	Takeover  bool // 重启子进程：等旧实例让开后再接管
}

// app 是壳：宿主运行时 + 壳级资源。
type app struct {
	opt options

	dir string
	exe string
	cfg config.Config

	logw  *platform.DailyWriter
	logmu sync.Mutex
	ring  []string

	lock   *platform.Lock
	secret string
	port   atomic.Int32

	hst   *host.Host
	agnes agnesFace
	srv   *http.Server

	stopped  chan struct{}
	stopOnce sync.Once
	// restarting 防连点托盘「重启」攒出两个子进程（原 app 字段，随壳）。
	restarting atomic.Bool

	trayOn   chan struct{}
	trayDead chan struct{}

	started time.Time
	version string
}

// newApp 建壳 + 装配插件。顺序沿用原纪律：数据目录 → 日志 → 单实例锁（锁必须
// 在任何状态文件写入之前）→ 插件装配。
func newApp(opt options, version string) (*app, error) {
	exe := platform.ExePath()
	dir := platform.DataDir(exe)
	if err := platform.EnsureDir(dir); err != nil {
		return nil, fmt.Errorf("数据目录不可用 %s: %w", dir, err)
	}

	a := &app{
		opt: opt, dir: dir, exe: exe,
		secret: randomSecret(), started: time.Now(), version: version,
		stopped: make(chan struct{}),
		trayOn:  make(chan struct{}), trayDead: make(chan struct{}),
	}
	cfgDir := configDir(dir)
	cfg, cfgErr := config.Load(cfgDir)
	a.cfg = cfg

	logDir := filepath.Join(dir, "logs")
	if err := platform.EnsureDir(logDir); err != nil {
		return nil, fmt.Errorf("日志目录不可用 %s: %w", logDir, err)
	}
	lw, err := platform.OpenLog(logDir, "agnes-proxy")
	if err != nil {
		return nil, fmt.Errorf("打不开日志文件: %w", err)
	}
	a.logw = lw
	log.SetFlags(log.Ldate | log.Ltime | log.Lmicroseconds)
	log.SetOutput(io.MultiWriter(lw, &ringWriter{a: a}))
	if cfgErr != nil {
		log.Printf("警告: config.json 读取失败，已回退默认值: %v", cfgErr)
	}

	acquire := platform.Acquire
	if opt.Takeover {
		acquire = func(d string) (*platform.Lock, error) {
			return platform.AcquireWait(d, takeoverWait)
		}
	}
	if lk, err := acquire(dir); err != nil {
		var running *platform.ErrAlreadyRunning
		if errors.As(err, &running) {
			lw.Close()
			return nil, err // main 负责唤醒旧实例并退出 0
		}
		lw.Close()
		return nil, fmt.Errorf("单实例锁失败: %w", err)
	} else {
		a.lock = lk
	}

	// ---- 插件装载 ----
	// 壳级开关：config.json 的 plugins 段（§4.1/§4.4 默认策略）。
	// config 没写的插件名用「按性质定的默认」：agnes 开机即激活
	//（转发服务不等谁点它）。
	sw := map[string]host.Switches{
		"agnes": {Enabled: true},
	}
	if cfg.Plugins != nil {
		for name, s := range cfg.Plugins {
			sw[name] = host.Switches{Enabled: s.Enabled, Lazy: s.Lazy}
		}
	}

	a.hst = host.New(context.Background(), dir, host.Deps{
		Audit:       func(msg string) { log.Printf("%s", msg) },
		OpenBrowser: func(u string) { _ = platform.OpenURL(u) },
		Auth:        nil, // 会话鉴权由 admin 内部处理（agnes 面板自带），插件路由暂无第二消费者
	})
	// 壳回调注入（经 shellface 间接层，壳不 import 插件；tag 决定真实现还是 no-op）。
	agnesHooks := shellHooksAll{
		InternalSecret: func() string { return a.secret },
		AutostartOn:    platform.AutostartEnabled,
		AutostartSet:   platform.SetAutostart,
		LocalIP:        platform.LocalIP,
		RequestRestart: a.requestRestart,
		RequestStop:    func() { a.RequestStop() },
		LogTail:        a.logTail,
		NotifyHealth:   func() { a.notifyHealth() },
		Port:           &a.port,
		SetPort:        a.savePort,
	}
	// bindAgnesPlugin 由 tag 化绑定文件的 init 装上（无插件构建为 nil）。
	// 版本纪律（统一）：所有插件版本跟随宿主发布号（各绑定文件内 SetVersion）——
	// 插件不独立发布，版本与宿主一致，一眼可辨构建批次。
	if bindAgnesPlugin != nil {
		a.agnes = bindAgnesPlugin(agnesHooks, version)
	}
	// 暴露档必须已有密码的拦截原来在装配里（admin sessions 建立前）；
	// 现在经插件 Mount 返回错误冒泡，错误文案不变（FR-13.18 语义保留）。
	if err := a.hst.MountAll(plugin.Drain(), sw); err != nil {
		lw.Close()
		return nil, err
	}

	a.srv = &http.Server{
		Handler:           a.mux(),
		ReadHeaderTimeout: 30 * time.Second,
		// 不设 WriteTimeout：SSE 会被它整段掐断（FR-4.4）
	}
	return a, nil
}

// adminOwns 判定一个路径是否归管理面（纯函数，routes_test.go 回归锁沿用）。
// 分流语义与拆壳前逐字节一致：exact 命中或任一前缀命中即管理面。
// 插件登记的前缀走同型判定（mux 里对 host 前缀循环 HasPrefix）。
func adminOwns(exact map[string]bool, prefixes []string) func(string) bool {
	return func(path string) bool {
		if exact[path] {
			return true
		}
		for _, p := range prefixes {
			if strings.HasPrefix(path, p) {
				return true
			}
		}
		return false
	}
}

// mux 明确分流（原语义不变）：插件登记的路由（agnes=admin 全表）先判，
// 其余进 catch-all 转发。agnes 停用/缺席时 catch-all 回 404 + 提示。
//
// 路由形态由登记值的结尾斜杠区分：以 / 结尾 = 前缀（HasPrefix），
// 否则 = 精确路径（全等）。仍**故意不用 ServeMux**：面板首页 `GET /` 与
// catch-all `/` 冲突会 panic（§33）。
func (a *app) mux() http.Handler {
	patterns := a.hst.Prefixes() // 语义已扩为「精确路径 + 前缀混合表」
	handlers := map[string]http.Handler{}
	for _, p := range patterns {
		handlers[p] = a.hst.Handler(p)
	}
	catchAll := a.hst.CatchAll()
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		path := r.URL.Path
		for _, pat := range patterns {
			if len(pat) > 1 && strings.HasSuffix(pat, "/") { // 前缀（"/" 是精确路径）
				if strings.HasPrefix(path, pat) {
					handlers[pat].ServeHTTP(w, r)
					return
				}
			} else if path == pat {
				handlers[pat].ServeHTTP(w, r)
				return
			}
		}
		if catchAll != nil {
			catchAll.ServeHTTP(w, r)
			return
		}
		http.Error(w, "agnes plugin disabled (config.json plugins.agnes.enabled)", http.StatusNotFound)
	})
}

// serve 开始监听（原逻辑：bind → 回填端口 → 重建 mux → 锁文件更新 → Serve）。
func (a *app) serve() error {
	port := a.cfg.Port
	ln, err := net.Listen("tcp", net.JoinHostPort(a.cfg.Auth.Listen, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("监听 %s:%d 失败（端口被占用或权限不足）: %w", a.cfg.Auth.Listen, port, err)
	}
	a.port.Store(int32(ln.Addr().(*net.TCPAddr).Port))
	a.srv.Handler = a.mux() // 前缀表现在含真实端口语义（闭包重建）
	if err := a.lock.Update(int(a.port.Load()), a.secret); err != nil {
		log.Printf("警告: 更新锁文件失败（二次启动将无法唤醒本实例）: %v", err)
	}
	log.Printf("agnes-proxy %s 已启动: http://127.0.0.1:%d 数据目录=%s",
		a.version, a.port.Load(), a.dir)
	go func() {
		if err := a.srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			log.Printf("服务退出: %v", err)
			a.RequestStop()
		}
	}()
	if a.agnes != nil {
		go a.agnes.RunPersistLoop()
	}
	return nil
}

// Run 装配后跑起来：托盘（可选）→ 信号 → 优雅停机（原逻辑）。
func (a *app) Run() int {
	if opt := a.opt; !opt.NoTray {
		go a.runTray()
	} else {
		close(a.trayOn)
		platform.AttachParentConsole()
		log.Printf("已按无托盘模式启动（selftest），地址 http://127.0.0.1:%d（Ctrl+C 退出）", a.port.Load())
	}

	if a.opt.Open {
		go func() {
			time.Sleep(300 * time.Millisecond)
			a.openUI()
		}()
	}

	sig := make(chan os.Signal, 2)
	signal.Notify(sig, os.Interrupt, syscall.SIGTERM)
	select {
	case s := <-sig:
		log.Printf("收到信号 %v，开始优雅停机", s)
	case <-a.stopped:
	}
	return a.shutdown()
}

// RequestStop 请求停机（托盘/面板/信号共用，FR-13.5）。
func (a *app) RequestStop() {
	a.stopOnce.Do(func() { close(a.stopped) })
}

// shutdown 严格按 FR-13.5 顺序，扩展插件收尾（§5.3 红线）：
// 停止接新 → 在途收尾 → **插件落盘（agnes）** → 摘图标 → 释放锁 → 退出。
func (a *app) shutdown() int {
	log.Printf("停机: 停止接受新连接")
	a.srv.SetKeepAlivesEnabled(false)
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := a.srv.Shutdown(ctx); err != nil {
		log.Printf("停机: 在途请求未在 2s 内结束（继续）: %v", err)
	}
	a.hst.Shutdown() // 已激活插件的 Shutdown（agnes: state.json 落盘）
	if a.opt.NoTray == false {
		if !tray.Quit(3 * time.Second) {
			log.Printf("停机: 托盘退出超时（图标可能残留，FR-13.5）")
		}
	}
	a.lock.Release()
	log.Printf("停机: 已退出")
	a.logw.Close()
	return 0
}

// ---- 托盘（壳私产，FR-13.4 四项不变） ----

func (a *app) runTray() {
	actions := tray.Actions{
		// 双击直接唤出管理面板并自动登录（FR-13.3）。
		Open: a.openUI,
		// 「系统设置」进面板设置页；本机会话可直接重置管理密码（忘记密码兜底）。
		Settings: a.openSettings,
		Ready: func() {
			log.Printf("托盘已就绪（启动后 %dms）", time.Since(a.started).Milliseconds())
			close(a.trayOn)
		},
		Logs: func() {
			if err := platform.OpenURL(a.logw.Dir()); err != nil {
				log.Printf("打开日志目录失败: %v", err)
			}
		},
		Restart: a.requestRestart,
		Quit: func() {
			if platform.Confirm("AgnesProxy", "确定退出？代理将停止转发（正在进行的请求会先结束）。") {
				a.RequestStop()
			}
		},
	}
	go a.watchHealth()

	icon, warn := agnesIcons()
	err := tray.Run(icon, warn, a.health(), actions)
	if err != nil {
		close(a.trayDead)
		log.Printf("警告: 托盘不可用（%v），已降级为无托盘继续服务", err)
	}
}

func (a *app) trayReady() bool {
	select {
	case <-a.trayOn:
		return true
	default:
		return false
	}
}

func (a *app) health() tray.Health {
	if a.agnes == nil {
		return tray.Health{} // 无插件构建：托盘显示「未加载到可用 key」口径
	}
	h, total, today := a.agnes.HealthData()
	return tray.Health{Healthy: h, Total: total, Today: today}
}

func (a *app) notifyHealth() {
	if a.trayReady() {
		tray.SetHealth(a.health())
	}
}

// watchHealth 是托盘健康度的 5s 心跳（空闲时的常驻循环之一）。
//
// 之所以抽成方法并单独加 recover：它是进程里没有安全网的定时循环之一，
// 2026-12-15 那次静默死亡（日志断在半路、系统侧无任何记录）最可能就是
// 这类循环里的意外把整个进程带走了。刷新失败只能丢一次刷新，不能丢代理。
func (a *app) watchHealth() {
	t := time.NewTicker(5 * time.Second)
	defer t.Stop()
	for {
		select {
		case <-a.stopped:
			return
		case <-t.C:
			a.refreshHealth()
		}
	}
}

// refreshHealth 拉一次健康度推给托盘：池/统计/托盘任何一处异常都只影响这一次
// 刷新，记日志后继续下一拍，转发与代轮询不受影响。
func (a *app) refreshHealth() {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("托盘健康刷新 panic（已隔离，心跳继续）: %v", r)
		}
	}()
	a.notifyHealth()
}

// openSettings 打开面板「设置」页（托盘右键「系统设置」）。
// 与双击走同一条唤起令牌路径：本机会话因此可以直接重置管理密码，
// 这是删掉 --set-password 之后忘记密码的唯一兜底入口。
func (a *app) openSettings() {
	if a.agnes == nil {
		log.Printf("本构建未包含 agnes 插件（无面板），编译时需要 -tags agnes")
		return
	}
	tok, _ := a.agnes.IssueToken(false)
	u := fmt.Sprintf("http://127.0.0.1:%d/?t=%s#settings", a.port.Load(), tok)
	if err := platform.OpenURL(u); err != nil {
		log.Printf("打开系统设置失败（可手动访问 http://127.0.0.1:%d/#settings）: %v", a.port.Load(), err)
	}
}

// openUI 打开面板（托盘双击、二次双击唤醒共用：签令牌 → 浏览器）。
// 无插件构建没有面板，提示后直接返回。
func (a *app) openUI() {
	if a.agnes == nil {
		log.Printf("本构建未包含 agnes 插件（无面板/转发），编译时需要 -tags agnes")
		return
	}
	tok, _ := a.agnes.IssueToken(false)
	u := a.urlFor(tok)
	if err := platform.OpenURL(u); err != nil {
		log.Printf("打开浏览器失败（可手动访问 %s）: %v", u, err)
	}
}

func (a *app) urlFor(token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/?t=%s", a.port.Load(), token)
}

// requestRestart 原地重启（壳职责）。纯重启：**不碰文件**——旧实现在这里
// 先安装同目录的 `<exe>.new`，把「重启」和「升级」耦合在一起；升级改为
// 停服务后手动替换 exe，重启只负责拉一个新进程接管。
func (a *app) requestRestart() {
	if !a.restarting.CompareAndSwap(false, true) {
		log.Printf("重启: 上一次重启还在进行中，忽略这次")
		return
	}
	if a.exe == "" {
		a.restarting.Store(false)
		log.Printf("重启: 取不到自身 exe 路径，放弃")
		return
	}
	args := restartArgs()
	if err := platform.SpawnDetached(a.exe, args); err != nil {
		a.restarting.Store(false)
		log.Printf("重启: 拉起新实例失败: %v（继续以当前进程服务）", err)
		go platform.ErrorBox("AgnesProxy 重启失败", err.Error()+"\n\n服务将继续以当前版本运行。")
		return
	}
	log.Printf("重启: 新实例已拉起（args=%v，本进程 pid=%d 退出）", args, os.Getpid())
	a.RequestStop()
}

// restartArgs 是重启子进程的固定参数：接管旧实例 + 不自动开面板。
// 端口/监听/密码全部由子进程从 config.json 读——重启只负责换一个进程，
// 不顺带安装 .new（v1.67），也不再复述一遍配置（v1.68 撤参数）。
func restartArgs() []string { return []string{"--takeover", "--no-open"} }

func platformIsLoopback(listen string) bool {
	return listen == "127.0.0.1" || listen == "localhost" || listen == "::1" || listen == ""
}

// configDir 返回配置文件所在目录：插件版 = <dataDir>/plugins/agnes，
// 单体老布局（没有插件目录）= <dataDir> 本身。
//
// 壳启动读配置必须走这一处：拆壳后曾出现「面板写 plugins/agnes/config.json、
// 壳读 exe 根 config.json」的断桥，表现是端口/局域网/密码设置重启后丢失。
func configDir(dataDir string) string {
	pd := filepath.Join(dataDir, "plugins", "agnes")
	if fi, err := os.Stat(pd); err == nil && fi.IsDir() {
		return pd
	}
	return dataDir
}

// savePort 校验监听端口是否可绑（端口是壳的 bind 职责，面板提供入口，
// plugins/agnes 的 setPort 转交过来；真正的落盘由插件完成）。
//
// 端口被占必须在保存前说清楚：重启时子进程 bind 失败即退出，而旧进程已经停了，
// 一次手滑就能把整个服务带走，所以先试绑再落盘。
func (a *app) savePort(port int) error {
	if port < 1 || port > 65535 {
		return fmt.Errorf("端口需在 1–65535 之间")
	}
	if port == int(a.port.Load()) {
		return nil // 没变化：别去试绑自己（正在监听，试绑必失败）
	}
	ln, err := net.Listen("tcp", net.JoinHostPort(a.cfg.Auth.Listen, strconv.Itoa(port)))
	if err != nil {
		return fmt.Errorf("端口 %d 不可用（%v）", port, err)
	}
	_ = ln.Close()
	// 只校验不落盘：canonical config.json 的唯一写者是插件（persistConfig），
	// 壳再写一遍会在并发保存 key 时互相覆盖。插件 setPort 校验通过后自行落盘，
	// 子进程重启时直接读配置。
	log.Printf("面板设置监听端口: %d（校验通过，由插件落盘，重启后生效）", port)
	return nil
}

// ---- 日志尾巴（壳持有文件与内存环；插件经 ShellHooks.LogTail 读取） ----

func (a *app) logTail(n int) []string {
	if n <= 0 || n > 500 {
		n = 200
	}
	if lines := tailLines(a.logw.Path(), n); len(lines) > 0 {
		return lines
	}
	a.logmu.Lock()
	defer a.logmu.Unlock()
	if len(a.ring) <= n {
		return append([]string(nil), a.ring...)
	}
	return append([]string(nil), a.ring[len(a.ring)-n:]...)
}

type ringWriter struct{ a *app }

func (w *ringWriter) Write(p []byte) (int, error) {
	w.a.logmu.Lock()
	for _, line := range strings.Split(strings.TrimRight(string(p), "\n"), "\n") {
		w.a.ring = append(w.a.ring, line)
	}
	if len(w.a.ring) > 400 {
		w.a.ring = append([]string(nil), w.a.ring[len(w.a.ring)-400:]...)
	}
	w.a.logmu.Unlock()
	return len(p), nil
}

// tailLines 从文件尾部读最后 n 行（原样保留）。
func tailLines(path string, n int) []string {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil
	}
	const maxRead = 256 << 10
	size := st.Size()
	off := int64(0)
	if size > maxRead {
		off = size - maxRead
	}
	buf := make([]byte, size-off)
	if _, err := f.ReadAt(buf, off); err != nil && !errors.Is(err, io.EOF) {
		return nil
	}
	text := strings.TrimRight(string(buf), "\n")
	if text == "" {
		return nil
	}
	lines := strings.Split(text, "\n")
	if off > 0 && len(lines) > 0 {
		lines = lines[1:]
	}
	if len(lines) > n {
		lines = lines[len(lines)-n:]
	}
	return lines
}

// randomSecret 生成唤醒密钥（原样保留）。
func randomSecret() string {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return fmt.Sprintf("fallback-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}
