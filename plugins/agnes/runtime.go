//go:build agnes

// runtime.go：agnes 插件的装配与运行编排。
//
// 内容源自原 cmd/agnesproxy/app.go 的装配段（newApp 的池/统计/handler/admin 部分）
// 与配置持久化（persistConfig/adoptAuth 及其依赖）。逻辑一行不改地搬，只有两类
// 机械改动：① app 字段引用改为 rt 字段；② 「壳职责」（日志文件、锁、托盘、
// http.Server、信号）留在 cmd，agnes 经 plugin.Host 回调与壳交互。
package agnes

import (
	"errors"
	"fmt"
	"log"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agnesproxy/internal/admin"
	"agnesproxy/internal/config"
	"agnesproxy/internal/facade"
	"agnesproxy/internal/feedback"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/models"
	"agnesproxy/internal/pool"

	"agnesproxy/internal/plugin"
	"agnesproxy/internal/proxy"
	"agnesproxy/internal/stats"
	"agnesproxy/internal/store"
	"agnesproxy/internal/transport"
	"agnesproxy/internal/ui"
)

// version 由 build.ps1 -ldflags 注入（与 cmd/agnesproxy 同名变量同值——
// 壳经 SetVersion 在装配前设置；默认值给源码直跑/测试用）。
var version = "0.1.0-dev"

// SetVersion 供壳在启动最早期注入 ldflags 版本（插件包是 blank import，
// 不能像 main 那样直接被 -X 定位到——main 收到注入后转手调用这里）。
func SetVersion(v string) { version = v }

// adminServer / proxyHandler 是类型别名：agnes 包内部沿用原命名可读性，
// 同时避免本包 import 集合出现裸 admin/proxy 之外的困惑。
type (
	adminServer  = admin.Server
	proxyHandler = proxy.Handler
)

// runtime 是 agnes 插件的整套运行时。
// 字段顺序与原 app 保持一致（装配顺序有讲究，见 newApp 原注释）。
type runtime struct {
	h   plugin.Host
	dir string // 数据目录（原 a.dir）

	cfg config.Config
	// savedAuth 是上次写盘/采纳时的 auth 状态快照（断「哈希复活链」，见 adoptAuth）。
	savedAuth config.AuthCfg

	kp  *keys.Pool
	ed  *keys.Editor
	pl  *pool.Pool
	eng *stats.Engine
	fac *facade.Facade
	fbk *feedback.Store
	st  *store.Store
	cl  *transport.Clients
	aff *proxy.Affinity

	mag *models.Aggregator
	// midx 是「站 → 模型名集合」索引（FR-15.8）：选号闸门用它回答
	// 「这个模型在 key 所在站的清单里吗」。数据来源 = 启动时的落盘历史 +
	// 每次清单成功刷新；清单未知时池层放行（见 pool.Config.StationModels）。
	midx *models.Index

	ph   *proxy.Handler
	sess *admin.Sessions
	adm  *admin.Server

	notesMu sync.Mutex
	// catalog / catMu 是清单落盘历史的内存面（FR-15.7）。catalog 只增改不删，
	// snapshotState 时整体拷进 store.State.ModelsCatalog。
	catMu   sync.Mutex
	catalog map[string]store.CatalogEntry
	notes   map[string]string

	dirty   chan struct{}
	stopped chan struct{}

	version string
	started time.Time

	// port 是壳 bind 成功后回填的（面板 /status 回显用）；真实读口见 currentPort
	//（优先壳注入的包级 portHook，兜底本字段——单测/源码直跑没有壳）。
	// 0.2.54 修的断桥：portHook 只存不读、rt.port 只读不写，/status 恒报
	// port=0，唤醒与「复制登录链接」拼出 127.0.0.1:0 死链。
	port atomic.Int32
	// pluginsSnapshot 由宿主断言注入（§6.3 /status.plugins 数据源；可 nil）。
	pluginsSnapshot func() []map[string]any
}

// newRuntime 对应原 newApp 的装配段（池/统计/handler/admin）。
// 壳职责（数据目录保障、日志、单实例锁）由壳完成后，把 dir/version 传进来。
func newRuntime(h plugin.Host, dir, version string) (*runtime, error) {
	rt := &runtime{
		h:       h,
		dir:     dir,
		version: version,
		started: time.Now(),
		dirty:   make(chan struct{}, 1),
		stopped: make(chan struct{}),
		notes:   map[string]string{},
	}

	cfg, cfgErr := config.Load(dir)
	rt.cfg = cfg
	rt.savedAuth = cfg.Auth
	if cfgErr != nil {
		log.Printf("警告: config.json 读取失败，已回退默认值: %v", cfgErr)
	}

	rt.ed = keys.NewEditor(rt.cfgKeyRows, rt.cfgSaveRows)
	rt.kp = keys.New(nil)
	// 站点模型索引必须先于 pool 建好：选号闸门的回调要摸它（FR-15.8）。
	// 清单本身在 store 载入后才灌（历史）与刷新（上游），指针先立住即可。
	rt.midx = models.NewIndex()
	rt.eng = stats.New(pricingTable(cfg), cfg.Log.FailRing)
	rt.aff = proxy.NewAffinity(cfg.Affinity.Enabled,
		time.Duration(cfg.Affinity.TTLH)*time.Hour, cfg.Affinity.Cap)
	rt.sess = admin.NewSessions()
	if cfg.Auth.PasswordHash != "" {
		rt.sess.SetPasswordHash(cfg.Auth.PasswordHash)
	}
	// 暴露到局域网 ↔ 必须有管理密码：硬约束（启动期在此拦截）。
	if cfg.Auth.Exposed() && !rt.sess.HasPassword() {
		return nil, fmt.Errorf("监听到 %s 时必须先设管理密码：在面板设置页先设密码，或把 config.json 的 auth.listen 改回 127.0.0.1", cfg.Auth.Listen)
	}
	rt.loadKeys()

	soft, hard, model, threshold := cfg.CooldownCfg()
	rt.pl = pool.New(pool.Config{Soft: soft, Hard: hard, Model: model, Threshold: threshold,
		CreateRest: cfg.CreateRestCfg(),
		Event:      func(f string, args ...any) { log.Printf("[池] "+f, args...) },
		BusyOf:     func(id string) int { return rt.eng.PendingOf(id) },
		// FR-15.8：模型不在 key 所在站的清单里就不许路由过去（清单未知时放行）。
		StationModels: rt.midx.AllowsHost},
		rt.kp.IDs(), rt.hostOf, rt.paidOf)
	rt.syncKeyScope()
	if len(cfg.Orders) > 0 {
		rt.pl.SetOrders(classOrders(cfg.Orders))
	}
	// 选号规则（模型过滤 + 时段禁用）必须在启动装配里落一次。
	//
	// 这里曾漏装（0.2.87 修）：loadKeys 在 pool.New 之前跑，池级规则的装配
	// 写在 loadKeys 的 `if rt.pl != nil` 里 ⇒ 每次启动整块被跳过，表现是
	// 重启后 model_filters / key_schedules 全部失效，直到面板里改一次配置
	// 触发 reload()。2026-12-16 凌晨实测踩到：00:00–08:00 的视频时段禁用
	// 没生效，视频建单一路走到被禁的号上。
	rt.applyPoolRules()

	rt.st = store.New(filepath.Join(dir, "state.json"))
	var catalogHist map[string]store.CatalogEntry
	if st, _, err := rt.st.Load(); err != nil {
		log.Printf("警告: state.json 读取异常（已按空状态继续）: %v", err)
	} else if st != nil {
		rt.pl.Load(st.Keys)
		if len(st.Stats) > 0 {
			if err := rt.eng.Unmarshal(st.Stats); err != nil {
				log.Printf("警告: 统计快照解析失败，已从零开始: %v", err)
			}
		}
		if len(rt.cfg.Notes) > 0 {
			rt.notes = rt.cfg.Notes
		}
		if rt.cfg.Affinity.Persist && len(st.Affinity) > 0 {
			rt.aff.Load(st.Affinity)
		}
		// 清单历史（FR-15.7）：先记下，mag 建好后灌进 Aggregator。
		catalogHist = st.ModelsCatalog
	}

	rt.cl = transport.New(transport.Params{
		Connect:  cfg.ConnectTimeout(),
		Idle:     cfg.StreamIdle(),
		Headers:  headerTimeouts(cfg),
		PoolSize: 64,
	})

	rt.fbk = feedback.New(filepath.Join(dir, "feedback.json"))
	// 门面必须先于 handler 装配（0.2.31 顺序写反 = 门面静默失效三个版本的教训）。
	rt.fac = facade.New(filepath.Join(dir, "tasks"))
	rt.mag = models.NewAggregator()
	// 清单落盘（FR-15.7）：历史预载 + 成功即记，随 30s 落盘链路写盘。
	if len(catalogHist) > 0 {
		hist := make(map[string]struct {
			Models    []string
			FetchedAt time.Time
		}, len(catalogHist))
		for label, e := range catalogHist {
			hist[label] = struct {
				Models    []string
				FetchedAt time.Time
			}{Models: e.Models, FetchedAt: e.FetchedAt}
		}
		rt.mag.Preload = func() map[string]struct {
			Models    []string
			FetchedAt time.Time
		} {
			return hist
		}
	}
	// 落盘历史同时灌进站点索引（FR-15.8）：冷启动后的第一个请求就能按清单判站，
	// 不必等面板点一次「刷新」；清单真的取不到时这份历史就是唯一依据。
	for label, e := range catalogHist {
		rt.midx.Set(label, e.Models)
	}
	rt.mag.OnPersist = func(label string, names []string, at time.Time) {
		rt.midx.Set(label, names) // FR-15.8：刷新成功即更新选号闸门
		rt.catMu.Lock()
		if rt.catalog == nil {
			rt.catalog = map[string]store.CatalogEntry{}
		}
		rt.catalog[label] = store.CatalogEntry{Models: names, FetchedAt: at}
		rt.catMu.Unlock()
		rt.markDirty() // 走既有去抖落盘（C-11），不为清单单独开一路写盘
	}

	// handler 必须先于 admin（adminDeps 的回调要摸 rt.ph 的并发计数；
	// 原装配里 ph 建好后 serve() 才重建 admin——拆壳后一次建对，顺序锁定）。
	rt.ph = proxy.NewHandler(proxy.Deps{
		Keys: rt.kp, Pool: rt.pl, Stats: rt.eng, Clients: rt.cl, Affinity: rt.aff, Facade: rt.fac,
		Feedback:       rt.fbk,
		Version:        rt.version,
		MaxBody:        cfg.MaxBody(),
		GlobalConc:     cfg.GlobalConcurrency,
		QueueWait:      time.Duration(cfg.QueueWaitS) * time.Second,
		PollIntervalMS: cfg.Poll.IntervalMS,
		RetryNonIdem:   cfg.RetryNonIdempotent,
		OnStateChange:  rt.markDirty,
		Log:            func(msg string) { log.Printf("[转发] %s", msg) },
		PollMaxWait:    time.Duration(cfg.Poll.MaxWaitS) * time.Second,
		Stopped:        rt.stopped,
		PollInterval:   time.Duration(cfg.Poll.IntervalMS) * time.Millisecond,
		PollFirstPoll:  cfg.FirstPollCfg(),
	})

	rt.eng.SetPollObservers(rt.ph.PollMetaOf, func(keyID string) bool {
		return rt.pl.CoolingOn(keyID, pool.EPVideoPoll)
	})

	// 代轮询启动重接管（FR-14.3）。
	if n := rt.ph.TrackInflight(rt.fac.List()); n > 0 {
		log.Printf("代轮询已接管 %d 个在跑任务", n)
	}

	// ph 就位后才能建 admin（adminDeps 回调要摸 rt.ph）。
	// 插件注册表快照接进 /status（§6.3）：契约 Host 没有这个口，
	// 断言宿主提供的扩展接口（internal/host 的 *Host 满足它）；
	// 断不上（如单测 mock）= /status 不带 plugins 字段，面板兼容。
	if ps, ok := rt.h.(pluginsSnapshotHost); ok {
		rt.pluginsSnapshot = ps.PluginsSnapshot
	}
	rt.adm = admin.New(rt.adminDeps())
	return rt, nil
}

// pluginsSnapshotHost 是宿主扩展口（避免 agnes import internal/host）。
type pluginsSnapshotHost interface {
	PluginsSnapshot() []map[string]any
}

// currentPort nil 安全地读监听端口：优先壳注入的 portHook（shell.go WireShell
// 装上，壳 bind 后 Store），未注入（单测/源码直跑）回退 rt.port 兜底。
func (rt *runtime) currentPort() int {
	if portHook != nil {
		return int(portHook.Load())
	}
	return int(rt.port.Load())
}

// adminDeps 与原 app.adminDeps 逐字段一致；壳相关的差异只有三处：
// Shutdown→requestStop（壳注入）、Port→原子读、Audit 走壳日志（原来直接 log）。
func (rt *runtime) adminDeps() admin.Deps {
	return admin.Deps{
		Keys: rt.kp, Pool: rt.pl, Stats: rt.eng, Sess: rt.sess, Feedback: rt.fbk,
		PollerLastSweep: func() int64 {
			if rt.ph == nil {
				return 0
			}
			return rt.ph.PollerLastSweep()
		},
		StatePath: rt.st.Path,
		Reload:    rt.reload,
		Shutdown:  rt.stopSelf,
		Restart:   rt.requestRestart,
		Wake: func(oneShot bool) (string, error) {
			tok, _ := rt.sessIssue(oneShot)
			return rt.urlFor(tok), nil
		},
		LogTail:          rt.logTail,
		Audit:            func(msg string) { log.Printf("管理面: %s", msg) },
		Version:          rt.version,
		StartedAt:        rt.started,
		PortOf:           rt.currentPort,
		InFlight:         rt.ph.InFlight,
		Active:           rt.ph.Active,
		Queued:           rt.ph.Queued,
		InFlightPeak:     rt.ph.Peak,
		ActivePeak:       rt.ph.PeakActive,
		ConcurrencyLimit: rt.ph.Limit,
		InternalSecret: func() string {
			return rt.internalSecret()
		},
		IndexHTML:    ui.Index,
		Static:       ui.Static,
		RPM:          rt.cfg.RPMKnown.AgentPlan,
		RPMFree:      rt.cfg.RPMKnown.Free == nil,
		Pricing:      pricingTable(rt.cfg),
		Autostart:    rt.autostartEnabled,
		SetAuto:      rt.setAutostart,
		Editor:       rt.ed,
		Notes:        rt.notesSnapshot,
		SetNote:      rt.setNote,
		Filters:      rt.filterSnapshot,
		SetFilter:    rt.setFilter,
		MoveFilter:   rt.moveFilter,
		Schedules:    rt.scheduleSnapshot,
		SetSchedule:  rt.setSchedule,
		MoveSchedule: rt.moveSchedule,
		MoveKey:      rt.moveKey,
		MoveKeyTo:    rt.moveKeyTo,
		ListModels:   rt.listModels,
		ModelCatalog: func() map[string]models.CatalogEntry {
			// store.CatalogEntry → models.CatalogEntry（FR-15.7）：admin 不 import
			// store（依赖方向 §3），同构类型在插件层适配。
			src := rt.catalogSnapshot()
			if len(src) == 0 {
				return nil
			}
			out := make(map[string]models.CatalogEntry, len(src))
			for k, v := range src {
				out[k] = models.CatalogEntry{Models: v.Models, FetchedAt: v.FetchedAt}
			}
			return out
		},
		PluginsSnapshot: rt.pluginsSnapshot,
		MarkDirty:       rt.markDirty,
		RequireLogin:    func() bool { return rt.cfg.Auth.RequireLogin },
		Exposed:         rt.exposed,
		Listen:          func() string { return rt.cfg.Auth.Listen },
		SetListen:       rt.setListen,
		SetPort:         rt.setPort,
		SetPassword:     rt.setPassword,
		LocalIP:         rt.localIP,
		ExportConfig:    rt.exportConfig,
		ImportConfig:    func(b []byte) (any, error) { return rt.importConfig(b) },
		PollSettings:    rt.pollSettings,
		SetPollSettings: rt.setPollSettings,
	}
}

// ---- 壳回调（由 cmd 经 Start 注入；未注入时用安全兜底） ----

// internalSecret / urlFor / sessIssue：唤醒与令牌（原 app 同名方法）。
// internalSecret 原来读锁文件；锁是壳职责，壳经 SetSecret 注入。
var internalSecretHook func() string

func (rt *runtime) internalSecret() string {
	if internalSecretHook != nil {
		return internalSecretHook()
	}
	return ""
}

func (rt *runtime) urlFor(token string) string {
	return fmt.Sprintf("http://127.0.0.1:%d/?t=%s", rt.currentPort(), token)
}

func (rt *runtime) sessIssue(oneShot bool) (string, time.Duration) {
	return rt.sess.IssueToken(oneShot)
}

// autostartEnabled / setAutostart：注册表自启是壳职责（FR-11.12），
// 经函数钩子注入，未注入时如实报「不可用」。
var autostartEnabledHook func() (bool, error)
var setAutostartHook func(on bool) error

func (rt *runtime) autostartEnabled() (bool, error) {
	if autostartEnabledHook != nil {
		return autostartEnabledHook()
	}
	return false, errors.New("autostart unavailable")
}

func (rt *runtime) setAutostart(on bool) error {
	if setAutostartHook != nil {
		return setAutostartHook(on)
	}
	return errors.New("autostart unavailable")
}

// localIP 经宿主回调（platform.LocalIP 的注入点）。
var localIPHook func() string

func (rt *runtime) localIP() string {
	if localIPHook != nil {
		return localIPHook()
	}
	return ""
}

// requestRestart 由壳注入（原地重启是壳职责）。
var requestRestartHook func()

func (rt *runtime) requestRestart() {
	if requestRestartHook != nil {
		requestRestartHook()
		return
	}
	log.Printf("重启: 宿主未注入重启能力（测试环境），忽略")
}

// stopSelf 请求壳停机：面板「退出服务」与 POST /shutdown 的终点（FR-13.5）。
//
// 钩子必须**按调用时读**，不能装配时快照进字段：WireShell 的注入时机由壳决定，
// 快照一旦发生在注入之前就永久是 nil。0.2.88 修的就是这个——0.2.86 起
// /shutdown 一直返回 200「正在优雅停机」，进程却纹丝不动（当时读的
// rt.requestStop 字段全仓没有任何赋值）。2026-12-16 换包时实测踩到。
func (rt *runtime) stopSelf() {
	if requestStopHook != nil {
		requestStopHook()
		return
	}
	log.Printf("停机: 宿主未注入停机能力（测试环境），忽略")
}

// ---- key 池 / 状态（原 app 同名方法原样搬） ----

// hostHook 仅测试注入：非空时 hostOf 直接返回它（探活单测把上游指到 httptest）。
var hostHook atomic.Pointer[string]

func (rt *runtime) hostOf(id string) string {
	if p := hostHook.Load(); p != nil {
		return *p
	}
	for _, k := range rt.kp.Keys() {
		if k.ID == id {
			return k.Host
		}
	}
	return keys.DefaultHost
}

func (rt *runtime) paidOf(id string) bool {
	for _, k := range rt.kp.Keys() {
		if k.ID == id {
			return k.Paid
		}
	}
	return false
}

func (rt *runtime) syncKeyScope() {
	if rt.pl == nil || rt.kp == nil {
		return
	}
	all := make([]string, 0, len(rt.kp.Keys()))
	for _, k := range rt.kp.Keys() {
		all = append(all, k.ID)
	}
	rt.pl.SetScope(all)
}

func (rt *runtime) loadKeys() {
	rows, err := rt.cfgKeyRows()
	np, perr := keys.ParseRows(rows)
	if np == nil {
		np = keys.New(nil)
	}
	rt.kp.Replace(np)
	if rt.pl != nil {
		rt.pl.Reload(np.IDs(), rt.hostOf, rt.paidOf)
		rt.syncKeyScope()
		rt.applyPoolRules()
	}
	for _, w := range np.Warnings() {
		log.Printf("key 配置第 %d 行已跳过: %s", w.Line, w.Reason)
	}
	if perr != nil && len(np.IDs()) == 0 {
		log.Printf("key 配置没有可用 key（%v）：在面板里点「添加」补", perr)
	} else if err != nil {
		log.Printf("key 配置读取失败: %v", err)
	}
}

// applyPoolRules 把 config 里的「模型过滤 + 时段禁用」整表灌进池子。
//
// 两个调用时机，必须是同一份代码：启动装配（pool.New/SetOrders 之后）与
// reload（loadKeys 尾）。分开写两遍必然漂移——0.2.87 之前只有 loadKeys 里
// 那一份，于是启动时整块被跳过。
func (rt *runtime) applyPoolRules() {
	if rt.pl == nil {
		return
	}
	// 过滤装配（FR-3.16）：config 的 model_filters 是事实来源，
	// reload 时整表重灌（Reload 只保留存活 key 的内存态，整灌幂等）。
	fs := make(map[string]pool.Filter, len(rt.cfg.ModelFilters))
	filtered := 0
	for id, mf := range rt.cfg.ModelFilters {
		fs[id] = pool.NewFilter(mf.DisabledClasses, mf.BlockedModels)
		if len(mf.BlockedModels) > 0 || len(mf.DisabledClasses) > 0 {
			filtered++
		}
	}
	rt.pl.SetFilters(fs)

	// 时段禁用装配（FR-3.17）：与过滤同款整表重灌。字符串 "HH:MM" → 本地时刻
	// 在这里换算（pool.Schedule 只认 time.Time，解析失败整条跳过并留痕）。
	ss := make(map[string]pool.Schedule, len(rt.cfg.KeySchedules))
	for id, ks := range rt.cfg.KeySchedules {
		if strings.TrimSpace(ks.Start) == "" && strings.TrimSpace(ks.End) == "" {
			if len(ks.DisabledClasses) > 0 {
				// 只给类别不给时间是「未启用」而不是「全天禁用」——这条静默语义
				// 踩过：8a74 的 disabled_classes:["video"] 一直当没配处理。
				log.Printf("key %s 的时段禁用只有类别没有起止时间，按未启用处理"+
					"（要全天禁用请改用模型过滤的 disabled_classes）", id)
			}
			continue
		}
		s, perr := pool.NewSchedule(ks.Start, ks.End, ks.DisabledClasses)
		if perr != nil {
			log.Printf("key %s 的时段禁用配置无效已跳过: %v", id, perr)
			continue
		}
		if len(s.ClassesDisabled) == 0 {
			continue // 未启用，或类别名全部不认识
		}
		ss[id] = s
	}
	rt.pl.SetSchedules(ss)

	// 一行启动留痕：这条日志是「规则到底装上没有」的唯一现场证据，
	// 没有它就只能在 0 点后看选号结果反推（本次事故的排查代价）。
	if filtered > 0 || len(ss) > 0 {
		log.Printf("选号规则已装配: 模型过滤 %d 把 · 时段禁用 %d 条", filtered, len(ss))
	}
}

func (rt *runtime) cfgKeyRows() ([]byte, error) {
	return rt.cfg.Keys.OpenKeysRows()
}

func (rt *runtime) cfgSaveRows(rows []byte) error {
	blob, err := config.SealKeysRows(rows)
	if err != nil {
		return err
	}
	rt.cfg.Keys = blob
	return rt.persistConfig()
}

func (rt *runtime) persistConfig() error {
	rt.adoptAuth()
	return config.Save(rt.dir, rt.cfg)
}

func (rt *runtime) adoptAuth() {
	disk, err := config.Load(rt.dir)
	if err != nil {
		return
	}
	if disk.Auth == rt.savedAuth {
		return
	}
	rt.cfg.Auth.PasswordHash = disk.Auth.PasswordHash
	rt.cfg.Auth.RequireLogin = disk.Auth.RequireLogin
	if disk.Auth.PasswordHash != rt.savedAuth.PasswordHash {
		rt.sess.SetPasswordHash(disk.Auth.PasswordHash)
		if disk.Auth.PasswordHash == "" {
			log.Printf("已采纳外部修改：config.json 的管理密码被清除，面板恢复免登录（监听 %s）", rt.cfg.Auth.Listen)
		} else {
			log.Printf("已采纳外部修改：config.json 的管理密码已变更")
		}
	}
	if disk.Auth.RequireLogin != rt.savedAuth.RequireLogin {
		log.Printf("已采纳外部修改：require_login => %v", disk.Auth.RequireLogin)
	}
	rt.savedAuth = disk.Auth
}

func (rt *runtime) reload() error {
	before := rt.pl.Size()
	rt.loadKeys()
	if rt.mag != nil {
		rt.mag.Drop()
	}
	rt.markDirty()
	log.Printf("重载 key 列表: %d 把 → %d 把", before, rt.pl.Size())
	rt.notifyHealth()
	return nil
}

func (rt *runtime) markDirty() {
	select {
	case rt.dirty <- struct{}{}:
	default:
	}
}

// PersistLoop 对应原 persistLoop（30s 定期落盘 + 去抖）；壳在 serve 后启动它。
//
// 它是空闲时仅有的两个常驻循环之一（另一个是壳的 5s 托盘心跳），所以两件事
// 都要顾：
//   - 不空转：30s 那一拍只在「账本变了」或「刚跨日」时才写盘。原来无条件落盘，
//     空闲一天要 marshal 全量 state（约 62KB）再 fsync+rename 2880 次；
//   - 不带走进程：落盘/滚账的 panic 一律隔离并记日志。常驻 goroutine 里一次
//     意外就会让转发和代轮询一起消失（2026-12-15 那次静默死亡即此类）。
func (rt *runtime) PersistLoop() {
	// 标死探活自愈（FR-6.6 转正，方案 C）：与落盘循环同生命周期（stopped 通道
	// 同源），单飞 goroutine，壳停机即退。放这里而不是壳，壳对「探活」无认知。
	rt.StartProbeLoop()
	deb := time.NewTimer(time.Hour)
	deb.Stop()
	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()

	var saved uint64 // 上次成功落盘时账本的版本号（stats.Revision）
	for {
		select {
		case <-rt.stopped:
			return
		case <-rt.dirty:
			deb.Reset(300 * time.Millisecond)
		case <-deb.C:
			// 去抖路径由脏标记驱动，一定有意义。先记版本再快照：快照期间来的
			// 新变更会让 Revision 继续往前走，下一拍自然会再写一次。
			rev := rt.eng.Revision()
			if rt.persist("落盘失败") {
				saved = rev
			}
		case <-tick.C:
			// 跨日必须落盘：昨天那天的产出量只在滚账这一刻能固化。
			// 健康度不走这里——壳的 5s 心跳已经在刷，这里再刷只是多扫一次池。
			rolled := rt.rollDay()
			if !rolled && rt.eng.Revision() == saved {
				continue // 空闲且账本没变：这一拍不碰磁盘
			}
			rev := rt.eng.Revision()
			if rt.persist("定期落盘失败") {
				saved = rev
			}
		}
	}
}

// persist 落一次盘：错误与 panic 都只记日志（常驻循环不能因落盘异常退出）。
// 返回是否成功，调用方据此决定下一拍要不要重试。
func (rt *runtime) persist(what string) (ok bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("%s panic（已隔离，循环继续）: %v", what, r)
		}
	}()
	if err := rt.saveState(); err != nil {
		log.Printf("%s: %v", what, err)
		return false
	}
	return true
}

// rollDay 跨日滚账，异常只记日志；返回是否真的跨了日（据此决定要不要落盘）。
func (rt *runtime) rollDay() (rolled bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("跨日滚账 panic（已隔离，循环继续）: %v", r)
		}
	}()
	return rt.eng.RollIfNewDay()
}

// RequestStopDirty 关闭内部 stopped 通道（壳停机时调用，让 PersistLoop 退出）。
func (rt *runtime) RequestStopDirty() {
	select {
	case <-rt.stopped:
	default:
		close(rt.stopped)
	}
}

func (rt *runtime) snapshotState() *store.State {
	st := &store.State{Version: store.Version, UpdatedAt: time.Now(), Keys: rt.pl.List()}
	if b, err := rt.eng.Marshal(); err == nil {
		st.Stats = b
	}
	if rt.cfg.Affinity.Persist {
		st.Affinity = rt.aff.Snapshot()
	}
	if c := rt.catalogSnapshot(); len(c) > 0 {
		st.ModelsCatalog = c
	}
	return st
}

// catalogSnapshot 拷贝清单历史（FR-15.7）。持久化口径与 FR-15.7 一致：
// 所有历史都写（含过期），过期标注由面板按 fetched_at 算。
func (rt *runtime) catalogSnapshot() map[string]store.CatalogEntry {
	rt.catMu.Lock()
	defer rt.catMu.Unlock()
	if len(rt.catalog) == 0 {
		return nil
	}
	out := make(map[string]store.CatalogEntry, len(rt.catalog))
	for k, v := range rt.catalog {
		out[k] = v
	}
	return out
}

func (rt *runtime) saveState() error { return rt.st.Save(rt.snapshotState()) }

func (rt *runtime) notesSnapshot() map[string]string {
	rt.notesMu.Lock()
	defer rt.notesMu.Unlock()
	out := make(map[string]string, len(rt.notes))
	for k, v := range rt.notes {
		out[k] = v
	}
	return out
}

func (rt *runtime) setNote(id, note string) error {
	rt.notesMu.Lock()
	if strings.TrimSpace(note) == "" {
		delete(rt.notes, id)
	} else {
		rt.notes[id] = note
	}
	rt.notesMu.Unlock()
	return rt.persistConfig()
}

// filterSnapshot 回全部过滤配置（FR-3.16，面板 /keys 回显）。返回 config 形态
// （稀疏列表），admin 层不再认识 pool.Filter。
func (rt *runtime) filterSnapshot() map[string]config.ModelFilterCfg {
	out := make(map[string]config.ModelFilterCfg, len(rt.cfg.ModelFilters))
	for id, mf := range rt.cfg.ModelFilters {
		out[id] = mf
	}
	return out
}

// setFilter 写一把 key 的过滤（FR-3.16）。mf == nil = 清除条目（面板把
// 三开关全开 + 黑名单清空时发这个语义）；其余整快照替换。config 与 pool
// 各写一份：config 是事实来源，pool 是判据热生效（不等下一次 reload）。
func (rt *runtime) setFilter(id string, mf *config.ModelFilterCfg) error {
	if mf == nil {
		delete(rt.cfg.ModelFilters, id)
		rt.pl.SetFilter(id, pool.Filter{})
	} else {
		f := *mf
		// 老配置没有 model_filters 键 ⇒ nil map，直接赋值 panic（0.2.56 线上实测：
		// 「assignment to entry in nil map」，被插件隔离层吃掉后面板只见「保存失败」）。
		// 第一次写入时懒初始化。
		if rt.cfg.ModelFilters == nil {
			rt.cfg.ModelFilters = map[string]config.ModelFilterCfg{}
		}
		rt.cfg.ModelFilters[id] = f
		rt.pl.SetFilter(id, pool.NewFilter(f.DisabledClasses, f.BlockedModels))
	}
	return rt.persistConfig()
}

// moveFilter 把过滤条目从旧 id 搬到新 id（FR-3.16 随迁：面板换 secret ⇒ id
// 变化）。比 notes 的随迁更严格——过滤丢了会烧积分。旧条目有就搬，没有就
// 什么都不做（幂等）。
func (rt *runtime) moveFilter(oldID, newID string) error {
	mf, ok := rt.cfg.ModelFilters[oldID]
	if !ok || oldID == newID {
		return nil
	}
	delete(rt.cfg.ModelFilters, oldID)
	rt.cfg.ModelFilters[newID] = mf
	return rt.persistConfig()
}

// setSchedule 写一把 key 的时段禁用（FR-3.17）。ks == nil = 清除条目；其余
// 整快照替换。与 setFilter 同款双写：config 是事实来源，pool 热生效。
// "HH:MM" → pool.Schedule 的换算在这里（解析失败整条拒收，面板显示原错误）。
func (rt *runtime) setSchedule(id string, ks *config.KeyScheduleCfg) error {
	if ks == nil {
		delete(rt.cfg.KeySchedules, id)
		rt.pl.SetSchedule(id, pool.Schedule{})
		return rt.persistConfig()
	}
	s, perr := pool.NewSchedule(ks.Start, ks.End, ks.DisabledClasses)
	if perr != nil {
		return perr
	}
	if rt.cfg.KeySchedules == nil {
		rt.cfg.KeySchedules = map[string]config.KeyScheduleCfg{}
	}
	rt.cfg.KeySchedules[id] = *ks
	rt.pl.SetSchedule(id, s)
	return rt.persistConfig()
}

// moveSchedule 把时段条目从旧 id 搬到新 id（FR-3.17 随迁：换 secret ⇒ id 变）。
// 与 moveFilter 同款幂等语义：旧条目有就搬，没有就什么都不做。
func (rt *runtime) moveSchedule(oldID, newID string) error {
	ks, ok := rt.cfg.KeySchedules[oldID]
	if !ok || oldID == newID {
		return nil
	}
	delete(rt.cfg.KeySchedules, oldID)
	rt.cfg.KeySchedules[newID] = ks
	return rt.persistConfig()
}

// scheduleSnapshot 回全部时段配置（FR-3.17，面板 /keys 回显）。返回 config
// 形态（字符串 "HH:MM"），admin 层不 import pool。
func (rt *runtime) scheduleSnapshot() map[string]config.KeyScheduleCfg {
	out := make(map[string]config.KeyScheduleCfg, len(rt.cfg.KeySchedules))
	for id, ks := range rt.cfg.KeySchedules {
		out[id] = ks
	}
	return out
}

// pollSettings 回视频查询参数（FR-4.12 修订 v1.63，面板设置页回显）。
func (rt *runtime) pollSettings() map[string]int {
	return map[string]int{
		"first_poll_s": rt.cfg.Poll.FirstPollS,
		"interval_ms":  rt.cfg.Poll.IntervalMS,
	}
}

// setPollSettings 写视频查询参数（面板设置页；only-specified 语义：nil = 未改动）。
// firstPollS 夹到 [0, 600]；热生效（poller.firstPoll 直改 + config 落盘）。
func (rt *runtime) setPollSettings(firstPollS *int) error {
	if firstPollS != nil {
		v := *firstPollS
		if v < 0 {
			v = 0
		}
		if v > 600 {
			v = 600
		}
		rt.cfg.Poll.FirstPollS = v
	}
	if err := rt.persistConfig(); err != nil {
		return err
	}
	if rt.ph != nil {
		rt.ph.SetPollFirstPoll(rt.cfg.FirstPollCfg())
	}
	return nil
}

// logTail 读当天日志最后 n 行。文件读兜底是壳职责（日志句柄在壳）；
// agnes 只保留内存环（ring 经壳注入的 AppendLog 回调喂养）。
func (rt *runtime) logTail(n int) []string {
	if logTailHook != nil {
		return logTailHook(n)
	}
	return nil
}

var logTailHook func(n int) []string

// notifyHealth 更新托盘 tooltip（壳职责；未注入时是 no-op）。
var notifyHealthHook func()

func (rt *runtime) notifyHealth() {
	if notifyHealthHook != nil {
		notifyHealthHook()
	}
}

// HealthData 给壳定时刷托盘用（壳不知道 pool/stats 内部）。
func (p *Plugin) HealthData() (healthy, total, today int) {
	if p.r == nil || p.r.pl == nil || p.r.eng == nil {
		return 0, 0, 0
	}
	// 只取一次 ID 列表：原来循环和返回值各调一次 IDs()，多分配一份切片，
	// 而这条路径 5s 跑一次、常驻好几天。
	ids := p.r.kp.IDs()
	for _, id := range ids {
		if p.r.pl.Healthy(id, pool.EPChat, "") {
			healthy++
		}
	}
	return healthy, len(ids), p.r.eng.TodayCount()
}

// moveKey / moveKeyTo / indexIn / classOrders / configOrders（原样搬）。

func (rt *runtime) moveKey(id string, delta int, class string) error {
	if class == "" {
		class = string(pool.ClassChat)
	}
	c, ok := pool.ValidClass(class)
	if !ok {
		return fmt.Errorf("class 只能是 chat / images / video")
	}
	cur := indexIn(rt.pl.Order(c), id)
	if cur < 0 {
		return fmt.Errorf("key 不在%s列表里", pool.ClassLabel(c))
	}
	return rt.moveKeyTo(id, cur+delta, class)
}

func (rt *runtime) moveKeyTo(id string, to int, class string) error {
	c, ok := pool.ValidClass(class)
	if !ok {
		return fmt.Errorf("class 只能是 chat / images / video")
	}
	orders := rt.pl.Orders()
	list := orders[c]
	cur := indexIn(list, id)
	if cur < 0 {
		return fmt.Errorf("key 不在%s列表里", pool.ClassLabel(c))
	}
	if to < 0 {
		to = 0
	}
	if to > len(list)-1 {
		to = len(list) - 1
	}
	if to == cur {
		return nil
	}
	moved := list[cur]
	rest := append(append([]string{}, list[:cur]...), list[cur+1:]...)
	next := append(append(append([]string{}, rest[:to]...), moved), rest[to:]...)
	orders[c] = next
	rt.pl.SetOrders(orders)
	rt.cfg.Orders = configOrders(rt.pl.Orders())
	if err := rt.persistConfig(); err != nil {
		return err
	}
	rt.markDirty()
	return nil
}

func indexIn(list []string, id string) int {
	for i, v := range list {
		if v == id {
			return i
		}
	}
	return -1
}

func classOrders(m map[string][]string) map[pool.Class][]string {
	out := make(map[pool.Class][]string, len(m))
	for k, v := range m {
		if c, ok := pool.ValidClass(k); ok {
			out[c] = v
		}
	}
	return out
}

func configOrders(m map[pool.Class][]string) map[string][]string {
	out := make(map[string][]string, len(m))
	for c, v := range m {
		out[string(c)] = v
	}
	return out
}

// headerTimeouts / pricingTable（原样搬）。

func headerTimeouts(cfg config.Config) map[transport.Class]time.Duration {
	return map[transport.Class]time.Duration{
		transport.Chat:        cfg.Timeout("chat", 15),
		transport.Images:      cfg.Timeout("images", 15),
		transport.VideoCreate: cfg.Timeout("video_create", 15),
		transport.VideoPoll:   cfg.Timeout("video_poll", 10),
		transport.Other:       cfg.Timeout("global", 15),
	}
}

func pricingTable(cfg config.Config) *stats.PricingTable {
	return &stats.PricingTable{
		VideoPerSec: cfg.Pricing.VideoPerSecondCNY,
		FlashPerSec: cfg.Pricing.VideoFlash720pCNY,
		ImagePer1k:  cfg.Pricing.ImagePer1kCNY,
		Src:         cfg.Pricing.Source,
		Free:        cfg.PricingFree(),
	}
}

// saveStateOnShutdown：宿主停机路径调用（Shutdowner 能力）。
func (rt *runtime) saveStateOnShutdown() {
	if err := rt.saveState(); err != nil {
		log.Printf("停机: 落盘失败: %v", err)
	}
	rt.RequestStopDirty()
}
