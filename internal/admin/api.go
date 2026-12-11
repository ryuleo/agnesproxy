package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"runtime"
	"strconv"
	"strings"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/config"
	"agnesproxy/internal/feedback"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/models"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
)

// errNotSupported：这台机器上没有自启能力时的友好报错（非 panic）。
var errNotSupported = errors.New("autostart unavailable")

// Deps 是管理面依赖。写动作（revive/cooldown/shutdown）以回调注入，
// Reload 用于面板写操作成功后刷新内存池（不再对外暴露手动 /reload）。
// admin 不 import proxy/tray（设计方案 §3 依赖方向）。
type Deps struct {
	Keys      *keys.Pool
	Pool      *pool.Pool
	Stats     *stats.Engine
	Sess      *Sessions
	StatePath func() string

	Reload   func() error
	Shutdown func()
	// Restart 原地重启：拉起新实例、本进程优雅退出（FR-13.4）。纯重启，不碰文件。
	Restart func()
	// MarkDirty 在管理动作改变池状态（冷却/复活/启停/重载）后调用，main 触发落盘。
	MarkDirty func()
	Wake      func(oneShot bool) (url string, err error) // 签发令牌并返回带令牌的登录 URL
	LogTail   func(n int) []string
	Version   string
	StartedAt time.Time
	// PortOf 用于 /status 里回显监听地址。必须是**请求期回调**而非装配期
	// int 快照：装配（建 admin）发生在壳 bind 之前，快照永远是 0。
	// 未接线（测试/旧装配方）时回落 Port 快照字段——它保留只为兼容。
	PortOf func() int
	// Port 是 PortOf 未接线时的静态兜底（见上）。新装配方请只接 PortOf。
	Port int
	// InFlight 读 proxy 侧并发计数（main 装配时指向 Handler.InFlight）。
	// 口径：执行中 + 排队中（FR-7.5），可以大于 ConcurrencyLimit。
	InFlight func() int
	// Active / Queued 把 InFlight 拆成「真在打上游」与「等闸门」两段。
	// 没接线时回落成 InFlight/0（测试与 selftest 常只装部分依赖）。
	Active func() int
	Queued func() int
	// InFlightPeak 是本次运行的最大并发（Handler.Peak，含排队）
	InFlightPeak func() int
	// ActivePeak 是本次运行的最大「执行中」（Handler.PeakActive）
	ActivePeak func() int
	// ConcurrencyLimit 是全局并发闸门上限（Handler.Limit）
	ConcurrencyLimit func() int
	// InternalSecret 读锁文件里的唤醒密钥（main 注入，admin 不碰文件）
	InternalSecret func() string
	// IndexHTML / Static 由 ui 包提供（embed），走回调避免 admin→ui 依赖
	IndexHTML func() []byte
	Static    func(name string) ([]byte, bool)
	// RequireLogin 控制面板是否要登录（FR-13.13 v1.8，默认 false）。
	// false ⇒ 写接口免登录（Host 守卫 + Origin 守卫仍在），仅 /reveal 例外：
	// 那个接口无论此项如何都要会话，否则本机任何进程都能取走 key 明文。
	// 函数而非快照：带外改 config.json（如 CLI --set-password 清密码）被
	// persistConfig 采纳后要热生效，不能停在启动时的旧值。
	RequireLogin func() bool
	// Exposed 报「这次运行是否把面板暴露到本机之外」（监听到非环回地址）。
	// 为 true 时必须已经有管理密码（main 启动前就拦了），于是：
	// hostGuard 放行非环回 Host（手机要用 192.168.x.y 访问），Origin 放宽到同源。
	Exposed func() bool
	// Listen 读当前监听地址（面板要显示，也要据此判断改完要不要重启）。
	Listen func() string
	// SetListen 落盘新的监听地址（字符串形如 "0.0.0.0" / "192.168.1.5"）。
	SetListen func(addr string) error
	// SetPort 落盘新的监听端口（壳级配置：<exe目录>/config.json 的 port）。
	// 端口归壳的 bind 职责，插件只提供面板入口；实现方负责可用性校验。
	SetPort func(port int) error
	// SetPassword 落盘管理密码（空串 = 清除）。实现里负责哈希后存入 config。
	SetPassword func(pw string) error
	// LocalIP 报本机在局域网中的地址（用于面板提示「手机访问 http://…」）。空 = 猜不到。
	LocalIP func() string
	// ExportConfig 生成配置包（含 key 明文，FR-9.13）。nil = 不支持。
	ExportConfig func() ([]byte, error)
	// ImportConfig 用配置包覆盖 key.txt / config.json，返回摘要。
	ImportConfig func(b []byte) (any, error)
	// PollSettings 读/写视频查询参数（FR-4.12 修订 v1.63，设置页「视频查询」卡）。
	// PollSettings 回显（first_poll_s / interval_ms）；SetPollSettings 整快照
	// 写入（nil 字段 = 未改动）。两者 nil = 该卡不可编辑。
	PollSettings    func() map[string]int
	SetPollSettings func(firstPollS *int) error
	// RPM 表与单价来源（FR-8.8：免费档显示「—」）
	RPM     map[string][]int
	RPMFree bool
	Pricing *stats.PricingTable
	// PollerLastSweep 读代轮询器最近一次扫描时刻（/status 心跳，FR-14.3）。
	PollerLastSweep func() int64
	// PluginsSnapshot 读插件注册表快照。nil = 旧装配（无插件层），
	// /status 不带 plugins 字段——面板要兼容两者。
	PluginsSnapshot func() []map[string]any
	// Feedback 是反馈通道存储（FR-16）：面板读列表/忽略。nil = 关闭。
	Feedback  *feedback.Store
	Autostart func() (bool, error)
	SetAuto   func(on bool) error

	// Editor 是 key.txt 的写入口（FR-9.4 增删改）。为 nil 时写接口一律 501，
	// 面板要能显示「只读模式」而不是假装保存成功。
	Editor *keys.Editor
	// Notes 读/写每把 key 的备注。备注**不进 key.txt**（FR-1.2 禁止行内注释），
	// 只活在 state.json 里。
	Notes   func() map[string]string
	SetNote func(id, note string) error
	// 每 key 调用过滤（FR-3.16）。Filters 回全部条目（/keys 回显）；
	// SetFilter 整快照替换（nil = 清除）；MoveFilter 换 secret ⇒ id 变化时随迁。
	// 三个都可为 nil（未装配 = 过滤不可编辑，面板回显为空）。
	Filters    func() map[string]config.ModelFilterCfg
	SetFilter  func(id string, mf *config.ModelFilterCfg) error
	MoveFilter func(oldID, newID string) error
	// 每 key 时段禁用（FR-3.17）。与过滤同款三件套，可为 nil（未装配 = 不可编辑）。
	Schedules    func() map[string]config.KeyScheduleCfg
	SetSchedule  func(id string, ks *config.KeyScheduleCfg) error
	MoveSchedule func(oldID, newID string) error

	// ListModels 取上游模型清单（FR-15）。nil ⇒ 面板显示「不支持」而不是报错页。
	ListModels func(fresh bool) []models.Station
	// ModelCatalog 回清单落盘历史（FR-15.7）：键 = 站标签。nil = 无历史。
	// /models 响应顶层带 catalog 字段——某站取不到时前端用历史 + 时间兜底显示。
	ModelCatalog func() map[string]models.CatalogEntry
	// MoveKey 在某一套列表里调整 key 的优先级（FR-3.12/3.13）：面板列表的顺序
	// 就是选号顺序，delta<0 上移、>0 下移。
	// class 为空表示改 key.txt 行序（旧行为）；否则改 priority.json 里那一套。
	MoveKey func(id string, delta int, class string) error
	// MoveKeyTo 把 key 直接放到第 to 位（拖动排序用；0 = 最优先）。
	MoveKeyTo func(id string, to int, class string) error
	// Audit 把登录/鉴权事件写进运行日志。暴露档下手机能不能登录是远程问题，
	// 没有这一行日志就只能靠用户描述「输入一直不行」来猜（FR-13.17）。
	Audit func(msg string)
}

// 下面几个小方法把 nil 回调兑成安全值：单测里常只装部分依赖，
// 直接调 nil 回调会 panic，排查起来像「面板 500」。
func (d *Deps) inFlight() int {
	if d.InFlight == nil {
		return 0
	}
	return d.InFlight()
}

// audit 把消息交给上层日志；没接线（单测、selftest）时丢掉。
func (d *Deps) audit(msg string) {
	if d.Audit != nil {
		d.Audit(msg)
	}
}

// active：没接线时把全部并发当成执行中（宁可不显示「排队」，也不要报个假的 0 执行 + 假排队）。
func (d *Deps) active() int {
	if d.Active != nil {
		return d.Active()
	}
	return d.inFlight()
}

func (d *Deps) queued() int {
	if d.Queued != nil {
		return d.Queued()
	}
	return 0
}

func (d *Deps) activePeak() int {
	if d.ActivePeak != nil {
		return d.ActivePeak()
	}
	return d.inFlightPeak()
}

func (d *Deps) inFlightPeak() int {
	if d.InFlightPeak == nil {
		return 0
	}
	return d.InFlightPeak()
}

func (d *Deps) concLimit() int {
	if d.ConcurrencyLimit == nil {
		return 0
	}
	return d.ConcurrencyLimit()
}

func (d *Deps) internalSecret() string {
	if d.InternalSecret == nil {
		return ""
	}
	return d.InternalSecret()
}

// portOf nil 安全地读监听端口：优先请求期回调 PortOf（壳 bind 后才有真值），
// 未接线时回落装配期快照 Port（测试/旧装配方，见 Deps 注释）。
func (d *Deps) portOf() int {
	if d.PortOf != nil {
		return d.PortOf()
	}
	return d.Port
}

func (d *Deps) indexHTML() []byte {
	if d.IndexHTML == nil {
		return []byte("<!doctype html><title>agnes-proxy</title><p>面板资源未内嵌</p>")
	}
	return d.IndexHTML()
}

func (d *Deps) static(name string) ([]byte, bool) {
	if d.Static == nil {
		return nil, false
	}
	return d.Static(name)
}

func (d *Deps) autostartSafe() (bool, error) {
	if d.Autostart == nil {
		return false, errNotSupported
	}
	return d.Autostart()
}

func (d *Deps) pricingSource() string {
	if d.Pricing == nil {
		return ""
	}
	return d.Pricing.Source()
}

func (d *Deps) listen() string {
	if d.Listen == nil {
		return "127.0.0.1"
	}
	if v := d.Listen(); v != "" {
		return v
	}
	return "127.0.0.1"
}

// heartbeat nil 安全地读代轮询心跳（FR-14.3）。
func (s *Server) heartbeat() int64 {
	if s.d.PollerLastSweep == nil {
		return 0
	}
	return s.d.PollerLastSweep()
}

// allowRemote：本次运行是否暴露到本机之外。
func (s *Server) allowRemote() bool {
	return s.d.Exposed != nil && s.d.Exposed()
}

func (d *Deps) localIP() string {
	if d.LocalIP == nil {
		return ""
	}
	return d.LocalIP()
}

// needLogin 汇总三档：显式开了、设了管理密码、或监听到了局域网。
// 第三档没有选择余地——已经把面板摆到局域网上了，就不能再免登录。
func (s *Server) needLogin() bool {
	return (s.d.RequireLogin != nil && s.d.RequireLogin()) || s.d.Sess.HasPassword() || s.allowRemote()
}

// Server 是管理面 HTTP handler（不含 catch-all 转发）。
type Server struct {
	d   Deps
	mux *http.ServeMux

	// exact/prefix 是「哪些路径归管理面管」的登记表，由 route() 在注册时自动填。
	// cmd/agnesproxy 分流时读它（Routes），不再手抄一份 —— 手抄那份漏了 /models，
	// 结果面板点「模型」实际打到上游去了（沙箱实测收到 Cloudflare 403 页）。
	exact  map[string]bool
	prefix []string
}

// Routes 返回管理面占用的精确路径与前缀，供上层分流。
func (s *Server) Routes() (map[string]bool, []string) { return s.exact, s.prefix }

// ExactPaths / Prefixes 是 Routes 的只读展开（agnes 插件装配用，
// 语义与 Routes 一致：exact 是去重的路径集合，prefix 依注册序）。
func (s *Server) ExactPaths() []string {
	out := make([]string, 0, len(s.exact))
	for p := range s.exact {
		out = append(out, p)
	}
	return out
}

func (s *Server) Prefixes() []string { return append([]string(nil), s.prefix...) }

// route 注册一条管理路由，同时把它的路径登记进分流表。
// 带 {id} 这类参数的，登记其**父前缀**（/keys/{id} ⇒ "/keys/"）。
func (s *Server) route(pattern string, h http.HandlerFunc) {
	s.mux.HandleFunc(pattern, h)
	_, path, _ := strings.Cut(pattern, " ")
	if i := strings.IndexAny(path, "{*"); i >= 0 {
		pre := path[:strings.LastIndex(path[:i], "/")+1]
		// "/" 当前缀会把所有请求都吞进管理面，catch-all 直接失效 —— 宁可乐出不来
		if pre == "/" {
			panic("admin route " + pattern + " 会吞掉全部转发请求")
		}
		for _, p := range s.prefix {
			if p == pre {
				return
			}
		}
		s.prefix = append(s.prefix, pre)
		return
	}
	s.exact[path] = true
}

func New(d Deps) *Server {
	s := &Server{d: d, mux: http.NewServeMux(), exact: map[string]bool{}}
	// 全部先于 catch-all 注册（C-3）：管理路径永不进转发
	s.route("GET /", s.handleIndex)
	// 面板的图标也由自己提供，别让它落到 catch-all 去打扰上游
	// （实测过一次：浏览器请求 /favicon.ico，被转发到了 Agnes 上游并计进 stats）。
	s.route("GET /favicon.ico", s.handleFavicon)
	s.route("GET /help", s.handleHelp)
	s.route("GET /static/{name}", s.handleStatic)
	s.route("GET /status", s.handleStatus)
	s.route("GET /stats", s.handleStats)
	s.route("POST /login", s.handleLogin)
	s.route("POST /logout", s.handleLogout)
	s.route("POST /wake", s.handleWake)
	s.route("POST /revive/{id}", s.auth(s.handleRevive))
	s.route("POST /cooldown/{id}", s.auth(s.handleCooldown))
	s.route("POST /pending/discard", s.auth(s.handlePendingDiscard))
	s.route("POST /shutdown", s.auth(s.handleShutdown))
	s.route("POST /restart", s.auth(s.handleRestart))
	s.route("GET /reveal/{id}", s.authStrict(s.handleReveal))
	s.route("GET /logs/tail", s.auth(s.handleLogTail))
	s.route("GET /keys", s.auth(s.handleKeys))
	s.route("GET /models", s.auth(s.handleModels))
	s.route("GET /feedback", s.auth(s.handleFeedbackList))
	s.route("POST /feedback/dismiss", s.auth(s.handleFeedbackDismiss))
	s.route("POST /keys", s.auth(s.handleKeyAdd))
	s.route("POST /keys/move", s.auth(s.handleKeyMove))
	s.route("PATCH /keys/{id}", s.auth(s.handleKeyPatch))
	s.route("DELETE /keys/{id}", s.auth(s.handleKeyDelete))
	s.route("GET /settings", s.auth(s.handleSettings))
	s.route("GET /settings/export", s.auth(s.handleExport))
	s.route("POST /settings/import", s.auth(s.handleImport))
	s.route("POST /settings/autostart", s.auth(s.handleAutostart))
	s.route("POST /settings/password", s.auth(s.handlePassword))
	s.route("POST /settings/listen", s.auth(s.handleListen))
	s.route("POST /settings/port", s.auth(s.handlePort))
	s.route("GET /settings/poll", s.auth(s.handlePollSettings))
	s.route("PATCH /settings/poll", s.auth(s.handlePollSettingsSave))
	return s
}

// touch 通知 main 落盘（Deps.MarkDirty 可为 nil）。
func (s *Server) touch() {
	if s.d.MarkDirty != nil {
		s.d.MarkDirty()
	}
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Host 守卫包在最外层：任何管理路径都先过（FR-10.5/13.11）。
	// 局域网模式下它放行非环回 Host（手机要用 192.168.x.y 访问），
	// 那时代替它挡门的是「必须登录」——启动时已强制这种模式必须有密码。
	s.hostGuard(s.mux).ServeHTTP(w, r)
}

// auth 是鉴权分级里「必须登录」的那一档（写动作 + logs）。
// GET /status 与 /stats 故意不在这里：面板首屏与 curl 排障要能免登录用（FR-13.13），
// 所以这两个响应结构里绝不能出现 key 明文与令牌。
//
// RequireLogin=false 时（默认，FR-13.13 v1.8）这一档等于「只查 Origin」：
// 自己架的本地代理，再要一次登录对单人自用只是纯摩擦。跨站写仍被 Origin 守卫挡住，
// DNS rebinding 仍被 hostGuard 挡住 —— 登录层挡的是「本机其他进程」，而本机进程
// 本来就能读锁文件里的唤醒密钥，所以这一层收益有限，代价却是每次都要找令牌。
func (s *Server) auth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && !s.originOK(r) {
			writeJSON(w, http.StatusForbidden, map[string]string{
				"error": "proxy_bad_origin", "hint": "写操作的 Origin 必须属环回",
			})
			return
		}
		if s.needLogin() {
			if _, ok := s.d.Sess.fromRequest(r); !ok {
				writeJSON(w, http.StatusUnauthorized, map[string]string{
					"error": "proxy_login_required", "hint": "双击托盘图标重新唤起面板即可登录",
				})
				return
			}
		}
		next(w, r)
	}
}

// authStrict 是「无论如何都要登录」的一档：给 /reveal 用。
// 它把 key 明文交出去——但在**本机档**（未暴露、未设密码、未显式 require_login）
// 下降级为与其它管理接口同一边界（hostGuard + originOK），不再要求会话。
//
// v1.50 修订（用户 bug 报告：「本地部署根本没有密码，点显示明文要输密码，
// 没办法显示」）：FR-13.13 规定本机档唯一例外是 reveal，但本机档下用户没有
// 密码、浏览器面板也拿不到唤起令牌（FR-14.4 的结论），这条会话事实上永远
// 取不到 ⇒ 死路。而同一鉴权矩阵里 FR-9.13 的 /settings/export 含**全部**
// key 明文，本机档下免登录可达——reveal 只吐一条却被锁死，严格门没有提供
// 真实安全增益，只挡住了合法用户。修订后本机档的威胁面不变（export 本来
// 就开着）：DNS rebinding 由 hostGuard 挡，跨源网页由 Origin 校验挡，
// 恶意本机进程本来就能读锁文件内部密钥（FR-14.4 已论证）。
// 局域网档 / 设了密码 / 显式 require_login ⇒ 维持必须会话（零松动）。
func (s *Server) authStrict(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.d.Sess.fromRequest(r); ok {
			next(w, r) // 有会话（局域网登录 / 托盘唤起）照旧
			return
		}
		if s.needLogin() {
			// 局域网档 / 设了密码 / 显式 require_login：维持旧铁律，绝不放行。
			writeJSON(w, http.StatusUnauthorized, map[string]string{
				"error": "proxy_login_required",
				"hint":  "查看 key 明文需要登录：局域网访问用管理密码登录后再试",
			})
			return
		}
		// 本机档免登录（needLogin=false ⇔ 未暴露 ∧ 无密码 ∧ 未开开关）：
		// 边界与 auth 一致（hostGuard 在外层已挡 DNS rebinding；
		// GET 无写语义，Origin 校验不适用——浏览器同源 GET 本就不带 Origin）。
		next(w, r)
	}
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false) // 面板里的中文与 URL 不该被 \uXXXX 化
	_ = enc.Encode(v)
}

// ---- 只读 ----

// statusView 是 /status 的响应。**不含明文 key，也不含掩码串**
// （FR-9.4：脱敏串本身就是「未改动」的记号，面板要比对就得回原文 —— 干脆不给）。
type statusView struct {
	OK           bool   `json:"ok"`
	Version      string `json:"version"`
	UptimeSec    int64  `json:"uptime_s"`
	Port         int    `json:"port"`
	InFlight     int    `json:"in_flight"`
	InFlightPeak int    `json:"in_flight_peak"`
	// Active/Queued 是 InFlight 的拆分（FR-7.5）：执行中 / 等闸门。
	// 旧字段 in_flight 保留且仍是两者之和，不能改含义 —— 托盘 tooltip 与旧书签在用。
	Active       int `json:"in_flight_active"`
	Queued       int `json:"in_flight_queued"`
	ActivePeak   int `json:"in_flight_active_peak"`
	PendingVideo int `json:"pending_video"`
	ConcLimit    int `json:"concurrency_limit"`
	KeysTotal    int `json:"keys_total"`
	KeysHealthy  int `json:"keys_healthy"`
	TodayCalls   int `json:"today_calls"`
	// PollsToday 单列（FR-8.16）：今日调用次数从 0.2.16 起**不含**视频轮询，
	// 面板要在旁边写明轮询多少遍，否则数字变小会被当成丢数据。
	PollsToday     int              `json:"polls_today"`
	TodayCostMicro int64            `json:"today_cost_cny_micro"`
	TodaySecs      int              `json:"today_seconds"`
	SecEstimated   bool             `json:"seconds_estimated"`
	KeyStates      []keyState       `json:"key_states"`
	Warnings       []keyWarning     `json:"warnings,omitempty"`
	RPM            map[string][]int `json:"rpm,omitempty"`
	RPMNote        string           `json:"rpm_note,omitempty"`
	// LoginRequired 给面板看：false 时前端不得因为写操作 401 就弹登录框
	LoginRequired bool `json:"login_required"`
	// Listening / Exposed / HasPassword：手机访问相关的三件事
	Listening   string `json:"listening"`
	Exposed     bool   `json:"exposed"`
	HasPassword bool   `json:"has_password"`
	LocalIP     string `json:"local_ip"`
	Go          string `json:"go"`
	// PollerLastSweep 最近一次代轮询扫描 unix nano（FR-14.3 心跳；0 = 未运行）。
	PollerLastSweep int64 `json:"poller_last_sweep,omitempty"`
	// Plugins 是插件注册表快照：免登录纪律内（仅名称/布尔/
	// 状态字符串），面板导航据此渲染入口（灰显/休眠徽标）。
	Plugins []map[string]any `json:"plugins,omitempty"`
}

type keyState struct {
	ID         string `json:"id"`
	Masked     string `json:"masked"`
	Host       string `json:"host"`
	Paid       bool   `json:"paid"`
	State      string `json:"state"`
	Reason     string `json:"reason,omitempty"`
	Until      string `json:"until,omitempty"`
	ErrCount   int    `json:"err_count"`
	ProbeCount int    `json:"probe_count,omitempty"`
	Total      int    `json:"total"`
	Fail       int    `json:"fail"`
	Today      int    `json:"today"`
}

type keyWarning struct {
	Line int    `json:"line"`
	Msg  string `json:"msg"`
}

func (s *Server) handleStatus(w http.ResponseWriter, r *http.Request) {
	v := statusView{
		OK: true, Version: s.d.Version, Port: s.d.portOf(),
		InFlight: s.d.inFlight(), InFlightPeak: s.d.inFlightPeak(), ConcLimit: s.d.concLimit(),
		Active: s.d.active(), Queued: s.d.queued(), ActivePeak: s.d.activePeak(),
		Go:              runtime.Version(),
		PollerLastSweep: s.heartbeat(),
		LoginRequired:   s.needLogin(),
		Listening:       s.d.listen(),
		Exposed:         s.allowRemote(),
		HasPassword:     s.d.Sess.HasPassword(),
		LocalIP:         s.d.localIP(),
	}
	if !s.d.StartedAt.IsZero() {
		v.UptimeSec = int64(time.Since(s.d.StartedAt).Seconds())
	}
	if s.d.PluginsSnapshot != nil {
		v.Plugins = s.d.PluginsSnapshot()
	}
	v.KeysTotal = s.d.Pool.Size()
	snap := s.d.Pool.List()
	masked := map[string]string{}
	for _, k := range s.d.Keys.Keys() {
		masked[k.ID] = keys.Mask(k.Secret)
	}
	st := s.d.Stats.Snapshot()
	v.PendingVideo = st.PendingVideo
	for _, k := range snap {
		ks := keyState{
			ID: k.ID, Masked: masked[k.ID], Host: k.Host, Paid: k.Paid,
			State: string(k.State), Reason: k.Reason, ErrCount: k.ErrCount,
			ProbeCount: k.ProbeCount,
		}
		if !k.Until.IsZero() {
			ks.Until = k.Until.Format(time.RFC3339)
		}
		if ks.Reason == "" {
			ks.Reason = k.UnavailableReason
		}
		if c, ok := st.PerKey[k.ID]; ok {
			ks.Total, ks.Fail, ks.Today = c.Total, c.Fail, c.Today
		}
		if ks.State == string(pool.StateOK) {
			v.KeysHealthy++
		}
		v.KeyStates = append(v.KeyStates, ks)
	}
	for _, wn := range s.d.Keys.Warnings() {
		v.Warnings = append(v.Warnings, keyWarning{Line: wn.Line, Msg: wn.Reason})
	}
	v.TodayCalls = s.d.Stats.TodayCount()
	v.PollsToday = s.d.Stats.TodayPolls()
	v.TodayCostMicro, v.TodaySecs, v.SecEstimated = microOf(s.d.Stats)
	if s.d.RPM != nil {
		v.RPM = s.d.RPM
	}
	if s.d.RPMFree {
		v.RPMNote = "免费/企业档限额由服务端动态调整，面板不提供（OQ-18）"
	}
	writeJSON(w, http.StatusOK, v)
}

func microOf(e *stats.Engine) (int64, int, bool) {
	sec, micro, est := e.TodayCost()
	return micro, sec, est
}

// handleModels 回上游模型清单（FR-15）。
//
// ?fresh=1 ⇒ 绕过 60s 缓存真问一次。面板的自动轮询**不带**这个参数 ——
// 带上就等于每 3s 打一次上游，白送一路 RPM（官方视频类只有 2~5/min）。
// 清单本身不含任何密钥，但它是「要带 key 才能问」的接口，所以走 auth（暴露档要登录）。
func (s *Server) handleModels(w http.ResponseWriter, r *http.Request) {
	if s.d.ListModels == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]any{
			"ok": false, "error": "proxy_unsupported", "detail": "本实例未接入模型清单"})
		return
	}
	fresh := r.URL.Query().Get("fresh") == "1"
	st := s.d.ListModels(fresh)
	if st == nil {
		st = []models.Station{}
	}
	resp := map[string]any{"ok": true, "stations": st}
	// FR-15.7：顶层带落盘历史（键 = 站标签，含 fetched_at）。某站本次取不到时
	// 前端拿同标签的历史兜底显示「历史清单 + 上次成功时间 + 失败原文」三样。
	if s.d.ModelCatalog != nil {
		if cat := s.d.ModelCatalog(); len(cat) > 0 {
			resp["catalog"] = cat
		}
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleFeedbackList 面板读反馈列表（FR-16）。
func (s *Server) handleFeedbackList(w http.ResponseWriter, r *http.Request) {
	if s.d.Feedback == nil {
		writeJSON(w, http.StatusOK, map[string]any{"entries": []any{}, "count": 0})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"entries": s.d.Feedback.List(), "count": s.d.Feedback.Count()})
}

// handleFeedbackDismiss 忽略一条或全部（FR-16）。
func (s *Server) handleFeedbackDismiss(w http.ResponseWriter, r *http.Request) {
	if s.d.Feedback == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_feedback_disabled"})
		return
	}
	var body struct {
		ID  string `json:"id"`
		All bool   `json:"all"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "需要 JSON {id} 或 {all:true}"})
		return
	}
	if body.All {
		if err := s.d.Feedback.DismissAll(); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_feedback_failed", "hint": err.Error()})
			return
		}
		auditf("feedback dismiss all by=%s", clientIP(r))
		s.touch()
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	if body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "id 不能为空"})
		return
	}
	okf, err := s.d.Feedback.Dismiss(body.ID)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_feedback_failed", "hint": err.Error()})
		return
	}
	if !okf {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_unknown_feedback"})
		return
	}
	auditf("feedback dismiss id=%s by=%s", body.ID, clientIP(r))
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleStats 原有入口
func (s *Server) handleStats(w http.ResponseWriter, r *http.Request) {
	v := s.d.Stats.Snapshot()
	// 明文与令牌本来就不在 View 里；这里再兜一层断言，防以后有人往 View 加字段
	for _, e := range v.FailLog {
		if strings.Contains(e.Reason, "sk-") || strings.Contains(e.Reason, "cpk-") {
			e.Reason = "（已脱敏）"
		}
	}
	writeJSON(w, http.StatusOK, v)
}

// ---- 登录 ----

// handleLogin 两条路径共用一个入口：
//   - 本机（双击托盘唤起）：一次性/唤起令牌，url 里带 ?t= 自动登录；
//   - 手机（局域网）：没有令牌可用（手机点不到托盘），只能用管理密码。
//
// 两者都会拿到同一张 session cookie，后面的鉴权不再区分来源。
func (s *Server) handleLogin(w http.ResponseWriter, r *http.Request) {
	ip := clientIP(r)
	var body struct {
		Token    string `json:"token"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "需要 JSON {token} 或 {password}"})
		return
	}
	if body.Token == "" {
		body.Token = r.URL.Query().Get("t") // 面板首屏用 ?t= 自动登录（FR-13.10）
	}
	// 模式先定下来：失败提示要能区分「密码不对」和「令牌过期」。以前两者共用一句
	// 「令牌或密码无效；本机双击托盘图标可重新唤起」，手机上根本无从下手 ——
	// 他既不知道面板此刻要的是哪个，也无法双击托盘。
	mode := "令牌"
	var cookie string
	var ok bool
	if strings.TrimSpace(body.Password) != "" {
		mode = "密码"
		cookie, ok = s.d.Sess.ExchangePassword(body.Password, ip)
	} else {
		cookie, ok = s.d.Sess.ExchangeToken(strings.TrimSpace(body.Token), ip)
	}
	if !ok {
		s.d.audit("登录失败: 方式=" + mode + " ip=" + ip)
		if !s.d.Sess.noteFail(ip) {
			s.d.audit("登录被限流: 方式=" + mode + " ip=" + ip)
			writeJSON(w, http.StatusTooManyRequests, map[string]string{
				"error": "proxy_login_throttled", "hint": "失败次数过多，请 1 分钟后再试",
			})
			return
		}
		code, hint := "proxy_bad_token", "令牌无效或已过期；本机双击托盘图标可重新唤起面板"
		if mode == "密码" {
			code, hint = "proxy_bad_password", "管理密码不正确"
		}
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": code, "hint": hint})
		return
	}

	s.d.Sess.clearFail(ip)
	s.d.audit("登录成功: 方式=" + mode + " ip=" + ip)
	s.d.Sess.setCookie(w, cookie)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "redirect": "/"})
}

func (s *Server) handleLogout(w http.ResponseWriter, r *http.Request) {
	if c, err := r.Cookie(cookieName); err == nil {
		s.d.Sess.Revoke(c.Value)
	}
	s.d.Sess.clearCookie(w)
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleWake 只有一个合法调用方：第二进程唤醒本机实例（FR-6.7/13.7）——
// 持锁文件里的内部密钥（X-Internal-Auth）。v1.69 起面板「复制登录链接」
// 按钮已删除（本机免登录用不上、局域网/密码模式链接又指向 127.0.0.1），
// 会话调用方随之一并撤掉：浏览器直呼拿不到内部密钥 ⇒ 一律 401。
func (s *Server) handleWake(w http.ResponseWriter, r *http.Request) {
	secret := r.Header.Get("X-Internal-Auth")
	if secret == "" || !constantTimeEq(secret, s.d.internalSecret()) {
		writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "proxy_bad_internal_auth"})
		return
	}
	u, err := s.d.Wake(false)
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_wake_failed", "hint": err.Error()})
		return
	}
	auditf("wake by=内部密钥")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "url": u})
}

// ---- 运维动作 ----

func (s *Server) handleRevive(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.d.Pool.HasKey(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_unknown_key", "hint": "id 不在池里: " + id})
		return
	}
	s.d.Pool.ClearPenalty(id)
	auditf("revive key=%s by=%s", id, clientIP(r))
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleCooldown 是冒烟测试的正解（FR-6.5）：直接改内存池，state 文件是无效的 ——
// 内存才是权威，写文件只会造成「面板看着好，重启就变」的假象。
func (s *Server) handleCooldown(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if !s.d.Pool.HasKey(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_unknown_key", "hint": id})
		return
	}
	var body struct {
		Dim      string `json:"dim"` // key | key_endpoint | key_model（缺省：按 reason 推）
		Reason   string `json:"reason"`
		Seconds  int    `json:"seconds"`
		Endpoint string `json:"endpoint"`
		Model    string `json:"model"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	kind := classify.ErrRateLimit
	if body.Reason != "" {
		k, ok := classify.ByName(body.Reason)
		if !ok {
			// 未知 kind 名不许静默按 rate_limit 处理：那会让冒烟结果假绿
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_kind", "hint": "未知 reason: " + body.Reason})
			return
		}
		kind = k
	}
	// dim 缺省从 kind 推（与真运行时同一规则），但显式传了就用显式的：
	// 冒烟需要能单独验证「(key,端点类) 不冻整把 key」这类维度隔离。
	dim := kind.CooldownDim()
	if dim == classify.DimNone {
		dim = classify.DimKey
	}
	switch body.Dim {
	case "":
	case "key":
		dim = classify.DimKey
	case "key_endpoint":
		dim = classify.DimKeyEndpoint
	case "key_model":
		dim = classify.DimKeyModel
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_dim", "hint": "dim 需 key|key_endpoint|key_model，收到: " + body.Dim})
		return
	}
	d := time.Duration(body.Seconds) * time.Second
	if body.Seconds == 0 {
		s.d.Pool.ClearPenalty(id)
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "cleared": true})
		return
	}
	if d < 0 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_seconds", "hint": "seconds 不能为负"})
		return
	}
	// 走 Penalize 而非 ApplyResult：后者会从 kind 推维度并自带进/退档规则，
	// 而冒烟要的是「指哪冻哪」的原始旋钮。阈值累加也不应被手工调用伪造。
	state := pool.StateCooldown
	if kind == classify.ErrAuthInvalid {
		state = pool.StateDead
	}
	reason := body.Reason
	if reason == "" {
		reason = kind.String()
	}
	ep := pool.EPOther
	if body.Endpoint != "" {
		if !pool.ValidEndpoint(body.Endpoint) {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_endpoint", "hint": "endpoint 需 chat|images|video_create|video_poll|other，收到: " + body.Endpoint})
			return
		}
		ep = pool.Endpoint(body.Endpoint)
	}
	switch dim {
	case classify.DimKeyEndpoint:
		if ep == pool.EPOther {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "dim=key_endpoint 必须给 endpoint"})
			return
		}
		reason = pool.EncodeReason(reason, ep)
	case classify.DimKeyModel:
		if body.Model == "" {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "dim=key_model 必须给 model"})
			return
		}
		reason = pool.EncodeReason(reason, pool.EPOther, body.Model)
	}
	// 走 Penalize 而非 ApplyResult：后者从 kind 推维度并自带进/退档规则，
	// 而冒烟要的是「指哪冻哪」的原始旋钮。
	s.d.Pool.Penalize(id, dim, d, state, reason)
	auditf("cooldown key=%s dim=%s kind=%s %ds", id, body.Dim, kind, body.Seconds)
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "state": string(s.d.Pool.StateOf(id))})
}

// handlePendingDiscard 手动放弃一个在跑任务（FR-8.24）：轮询路径已断的孤儿单，
// 用户从面板点了就删（不记产出）。未知 task_id 404。
func (s *Server) handlePendingDiscard(w http.ResponseWriter, r *http.Request) {
	var body struct {
		TaskID string `json:"task_id"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "需要 JSON {task_id}"})
		return
	}
	if body.TaskID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "task_id 不能为空"})
		return
	}
	if s.d.Stats == nil || !s.d.Stats.DiscardPending(body.TaskID) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_unknown_task", "hint": "该任务不在在跑列表里（可能已结算/已放弃/已过期）"})
		return
	}
	auditf("discard pending task=%s by=%s", body.TaskID, clientIP(r))
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleShutdown(w http.ResponseWriter, r *http.Request) {
	auditf("shutdown by=%s", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "hint": "正在优雅停机"})
	// 先回响应再停机：否则客户端只会看到一个连接中断
	go func() {
		time.Sleep(80 * time.Millisecond)
		if s.d.Shutdown != nil {
			s.d.Shutdown()
		}
	}()
}

// handleRestart 原地重启（FR-13.4）。与 /shutdown 的差别必须说清：
// shutdown 是「停了」，restart 是「停了并由新进程接管同一端口」。
// v1.67 起重启是纯重启：不再检查/安装 `<exe>.new`（升级与重启已拆开）。
func (s *Server) handleRestart(w http.ResponseWriter, r *http.Request) {
	auditf("restart by=%s", clientIP(r))
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":   true,
		"hint": "正在重启，新实例起来后继续服务（端口以当前配置为准）",
	})
	go func() {
		time.Sleep(120 * time.Millisecond)
		if s.d.Restart != nil {
			s.d.Restart()
		}
	}()
}

// handleReveal 吐单条明文 key（FR-9.5：一次交互一条，不做「全部导出」）。
func (s *Server) handleReveal(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	secret, ok := s.d.Keys.Secret(id)
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_unknown_key", "hint": id})
		return
	}
	auditf("reveal key=%s ip=%s", id, clientIP(r))
	writeJSON(w, http.StatusOK, map[string]string{"id": id, "secret": secret})
}

func (s *Server) handleKeys(w http.ResponseWriter, r *http.Request) {
	type kv struct {
		ID     string `json:"id"`
		Masked string `json:"masked"`
		Host   string `json:"host"`
		// Station 是给人看的站点名（国内站/国际站）。两站互不相通，
		// 标错了会直接 401，所以不靠用户自己认 URL。
		Station  string `json:"station"`
		Paid     bool   `json:"paid"`
		Line     int    `json:"line"`
		Explicit bool   `json:"explicit"`
		State    string `json:"state"`
		Disabled bool   `json:"disabled_in_file"`
		Reason   string `json:"reason,omitempty"`
		// FreeAt 是这把 key 在当前类别下「什么时候恢复」（RFC3339）。
		// 只给绝对时刻不给倒计时：面板 5s 才刷一次，跳动的秒表会来回跳（m06024）。
		FreeAt string `json:"free_at,omitempty"`
		// FreeLeft 是 Go duration 串（"59m3s"），只给 curl/命令行排障用；
		// 面板自己按 free_at 现算剩余量级，不解析这个串。
		FreeLeft string `json:"free_left,omitempty"`
		Today    int    `json:"today"`
		Total    int    `json:"total"`
		Fail     int    `json:"fail"`
		// Polls/TodayPolls 单列（FR-8.16）：today/total 从 0.2.16 起不含轮询，
		// 不带上这行就会「数字凭空变小」，用户没法知道少掉的是什么。
		Polls      int    `json:"polls"`
		TodayPolls int    `json:"today_polls"`
		Note       string `json:"note,omitempty"`
		Endpoints  int    `json:"cooling_endpoints"`
		Models     int    `json:"cooling_models"`
		// ModelFilter 是这把 key 的调用过滤（FR-3.16）。nil = 没配置（全开）。
		ModelFilter *config.ModelFilterCfg `json:"model_filter,omitempty"`
		// KeySchedule 是这把 key 的时段禁用（FR-3.17）。nil = 没配置（不限时段）。
		KeySchedule *config.KeyScheduleCfg `json:"key_schedule,omitempty"`
	}
	notes := map[string]string{}
	if s.d.Notes != nil {
		notes = s.d.Notes()
	}
	filters := map[string]config.ModelFilterCfg{}
	if s.d.Filters != nil {
		filters = s.d.Filters()
	}
	schedules := map[string]config.KeyScheduleCfg{}
	if s.d.Schedules != nil {
		schedules = s.d.Schedules()
	}
	class := pool.ClassChat
	if rawClass := r.URL.Query().Get("class"); rawClass != "" {
		c, ok := pool.ValidClass(rawClass)
		if !ok {
			writeJSON(w, http.StatusBadRequest, map[string]string{
				"error": "proxy_bad_class", "hint": "class 只能是 chat / images / video",
			})
			return
		}
		class = c
	}
	// 行的顺序 = 该类列表的优先级顺序（面板按这个画上下移按钮与拖动落点）。
	list := s.d.Keys.Keys()
	if s.d.Pool != nil {
		list = orderByIDs(list, s.d.Pool.Order(class))
	}
	var out []kv
	for _, k := range list {
		row := kv{
			ID: k.ID, Masked: keys.Mask(k.Secret), Host: k.Host, Paid: k.Paid,
			Station: keys.StationOf(k.Host),
			Line:    k.Line, Explicit: k.Explicit, Note: notes[k.ID],
		}
		if mf, ok := filters[k.ID]; ok {
			row.ModelFilter = &mf
		}
		if ks, ok := schedules[k.ID]; ok {
			row.KeySchedule = &ks
		}
		if s.d.Pool != nil {
			if sn, ok := s.d.Pool.SnapshotOf(k.ID); ok {
				row.State = string(sn.State)
				// 只显示「现在确实还不可用」的原因（FR-9.15）：pool 的快照层已经把
				// 完全可用的 key 的 Reason 清空了，这里不再回落到历史原因。
				row.Reason = sn.UnavailableReason
				if row.Reason == "" {
					row.Reason = sn.Reason
				}
				row.Endpoints = len(sn.EndpointCooling)
				row.Models = len(sn.ModelCooling)
			}
			if until, ok := s.d.Pool.NextFree(k.ID, class); ok {
				row.FreeAt = until.Format(time.RFC3339)
				row.FreeLeft = time.Until(until).Round(time.Second).String()
			}
			if c, ok := s.d.Stats.PerKey()[k.ID]; ok {
				row.Today, row.Total, row.Fail = c.Today, c.Total, c.Fail
				row.Polls, row.TodayPolls = c.Polls, c.TodayPolls
			}
		}
		if k.Disabled {
			// key.txt 里被 # 停用（面板「停用」按钮的效果）。列表里照样展示，
			// 只是灰显 + 标「已停用」，否则用户会以为 key 被删了（m04387）。
			row.Disabled = true
			if row.State == "" {
				row.State = "disabled"
			}
		}
		if e := s.d.Editor; e != nil && !e.Has(k.ID) && k.Line > 0 {
			// 只出现在 state.json 历史里的旧 key（已从文件删除）：仍要能展示，
			// 否则用户会以为统计丢了；但标记成 disabled 免得去冻它。
			row.Disabled = true
		}
		out = append(out, row)
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"keys": out, "warnings": s.d.Keys.Warnings(), "class": string(class),
		"state_path": func() string {
			if s.d.StatePath != nil {
				return s.d.StatePath()
			}
			return ""
		}(),
	})
}

// orderByIDs 按 ids 的顺序重排 key 列表；ids 里没提到的接在末尾。
// ids 来自 pool.Order(class)，已经与池内 id 对过账，这里再兜一次未知 id。
func orderByIDs(list []keys.Key, ids []string) []keys.Key {
	if len(ids) == 0 {
		return list
	}
	byID := make(map[string]keys.Key, len(list))
	for _, k := range list {
		byID[k.ID] = k
	}
	out := make([]keys.Key, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, id := range ids {
		if k, ok := byID[id]; ok && !seen[id] {
			seen[id] = true
			out = append(out, k)
		}
	}
	for _, k := range list {
		if !seen[k.ID] {
			seen[k.ID] = true
			out = append(out, k)
		}
	}
	return out
}

// keyWriteGuard 是所有 key 写接口的公共前置：没有编辑器就没法写。
func (s *Server) keyWriteGuard(w http.ResponseWriter) bool {
	if s.d.Editor == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{
			"error": "proxy_keys_readonly", "hint": "本次运行未装配 key 写入口，面板为只读模式",
		})
		return false
	}
	return true
}

// reloadIfPossible 在写操作后刷新生效。失败**不隐藏**：文件写成功了但内存没重载
// 是最容易让人误判的状态（面板显示旧数据，用户以为没保存成功，于是又改一遍）。
func (s *Server) reloadIfPossible(w http.ResponseWriter) bool {
	if s.d.Reload == nil {
		return true
	}
	if err := s.d.Reload(); err != nil {
		writeJSON(w, http.StatusOK, map[string]any{"ok": true, "reload_error": err.Error(),
			"hint": "配置已写入文件，但本次重载失败，请检查文件后点「重载」"})
		return false
	}
	return true
}

func (s *Server) handleKeyAdd(w http.ResponseWriter, r *http.Request) {
	if !s.keyWriteGuard(w) {
		return
	}
	var body struct {
		Secret string `json:"secret"`
		Host   string `json:"host"`
		Note   string `json:"note"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if keys.IsMasked(body.Secret) {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_masked_secret",
			"hint": "新增时必须填真实 key（脱敏串只用于表示「未改动」）"})
		return
	}
	id, err := s.d.Editor.Add(body.Secret, body.Host)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_key_rejected", "hint": err.Error()})
		return
	}
	if body.Note != "" && s.d.SetNote != nil {
		_ = s.d.SetNote(id, body.Note)
	}
	if !s.reloadIfPossible(w) {
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleKeyMove(w http.ResponseWriter, r *http.Request) {
	if !s.keyWriteGuard(w) {
		return
	}
	var body struct {
		ID  string `json:"id"`
		Dir string `json:"dir"` // up | down
		// To 是拖动排序用的绝对位置（0 = 最优先）；给了它就忽略 dir。
		To *int `json:"to"`
		// Class 是改哪一套列表（chat / images / video，FR-3.13）；
		// 空 = 改 key.txt 行序（旧行为，留给脚本）。
		Class string `json:"class"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if body.ID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "缺少 id"})
		return
	}
	if body.To != nil {
		if s.d.MoveKeyTo == nil {
			writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_move_unavailable"})
			return
		}
		if err := s.d.MoveKeyTo(body.ID, *body.To, body.Class); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_move_failed", "hint": err.Error()})
			return
		}
		writeJSON(w, http.StatusOK, map[string]any{"ok": true})
		return
	}
	delta := 0
	switch body.Dir {
	case "up":
		delta = -1
	case "down":
		delta = 1
	default:
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "dir 只能是 up 或 down"})
		return
	}
	if s.d.MoveKey == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_move_unavailable"})
		return
	}
	if err := s.d.MoveKey(body.ID, delta, body.Class); err != nil {
		// 到头了 / 这把 key 不在文件里，两种都不是服务端故障。
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_move_failed", "hint": err.Error()})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

func (s *Server) handleKeyPatch(w http.ResponseWriter, r *http.Request) {
	if !s.keyWriteGuard(w) {
		return
	}
	id := r.PathValue("id")
	if !s.d.Editor.Has(id) {
		writeJSON(w, http.StatusNotFound, map[string]string{"error": "proxy_key_not_found",
			"hint": "文件里没有这把 key（可能已被其它窗口删除），请刷新"})
		return
	}
	var body struct {
		Secret string `json:"secret"` // 脱敏串 = 未改动（FR-9.4）
		Host   string `json:"host"`   // 空 = 未改动
		// Note 用指针：备注就是 key 的显示名（用户 m06659），必须能清空。
		// 早先用值类型 + `!= ""` 判据 ⇒ 前端 prompt 留空根本清不掉。
		Note    *string `json:"note"`    // nil = 未改动，"" = 清除
		Enabled *bool   `json:"enabled"` // nil = 未改动
		// ModelFilter 是每 key 调用过滤（FR-3.16）。nil = 未改动；对象 =
		// 整快照替换（前端每次 PATCH 携带完整黑名单，连点竞争「最后点击者胜」）。
		ModelFilter *config.ModelFilterCfg `json:"model_filter"`
		// KeySchedule 是每 key 时段禁用（FR-3.17）。nil = 未改动；对象 = 整快照
		// 替换；空对象（起止全空）= 清除条目（SetSchedule 回调内部判定）。
		KeySchedule *config.KeyScheduleCfg `json:"key_schedule"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 8192)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	cur := id
	if body.Secret != "" && !keys.IsMasked(body.Secret) {
		newID, err := s.d.Editor.SetSecret(id, body.Secret)
		if err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_key_rejected", "hint": err.Error()})
			return
		}
		if newID != id && s.d.MoveFilter != nil {
			// 过滤随迁（FR-3.16）：换 secret ⇒ id 变化，过滤条目跟过去。
			// 比 notes 随迁更严格——过滤丢了会烧积分。
			if err := s.d.MoveFilter(id, newID); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_filter_move_failed", "hint": err.Error()})
				return
			}
		}
		if newID != id && s.d.MoveSchedule != nil {
			// 时段随迁（FR-3.17）：与过滤同款（丢了同样会烧积分/额度）。
			if err := s.d.MoveSchedule(id, newID); err != nil {
				writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_schedule_move_failed", "hint": err.Error()})
				return
			}
		}
		cur = newID
	}
	if body.Host != "" {
		if err := s.d.Editor.SetHost(cur, body.Host); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_key_rejected", "hint": err.Error()})
			return
		}
	}
	if body.Enabled != nil {
		if err := s.d.Editor.SetEnabled(cur, *body.Enabled); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_key_rejected", "hint": err.Error()})
			return
		}
	}
	if body.Note != nil && s.d.SetNote != nil {
		_ = s.d.SetNote(cur, *body.Note)
	}
	if body.ModelFilter != nil && s.d.SetFilter != nil {
		// FR-3.16：整快照替换。空对象（两列表都空）= 清除 → SetFilter(nil 语义)
		// 由回调内部判定（空 = 删条目）。
		mf := *body.ModelFilter
		if err := s.d.SetFilter(cur, &mf); err != nil {
			writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_filter_save_failed", "hint": err.Error()})
			return
		}
	}
	if body.KeySchedule != nil && s.d.SetSchedule != nil {
		// FR-3.17：整快照替换。空对象（起止全空）= 清除条目；起止不成对或
		// "HH:MM" 非法 → SetSchedule 返回原错误，面板显示 400 原文。
		ks := *body.KeySchedule
		if err := s.d.SetSchedule(cur, &ks); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_schedule_save_failed", "hint": err.Error()})
			return
		}
	}
	if !s.reloadIfPossible(w) {
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": cur})
}

func (s *Server) handleKeyDelete(w http.ResponseWriter, r *http.Request) {
	if !s.keyWriteGuard(w) {
		return
	}
	id := r.PathValue("id")
	if err := s.d.Editor.Remove(id); err != nil {
		status := http.StatusBadRequest
		if err == keys.ErrNotFound {
			status = http.StatusNotFound
		}
		writeJSON(w, status, map[string]string{"error": "proxy_key_delete_failed", "hint": err.Error()})
		return
	}
	// 统计不删：state.json 里的历史账目要留着，否则昨天的报表会凭空变小（FR-9.4）。
	if !s.reloadIfPossible(w) {
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "id": id})
}

func (s *Server) handleSettings(w http.ResponseWriter, r *http.Request) {
	auto, err := s.d.autostartSafe()
	writeJSON(w, http.StatusOK, map[string]any{
		"autostart": auto, "autostart_err": errText(err),
		"pricing_source": s.d.pricingSource(),
		// 手机访问三件套：监听地址、是否已暴露、是否有密码
		"listen": s.d.listen(), "exposed": s.allowRemote(),
		"has_password": s.d.Sess.HasPassword(), "require_login": s.needLogin(),
		"local_ip": s.d.localIP(),
	})
}

// handlePollSettings 回视频查询参数（FR-4.12 修订 v1.63）。
func (s *Server) handlePollSettings(w http.ResponseWriter, r *http.Request) {
	if s.d.PollSettings == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_poll_settings_unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, s.d.PollSettings())
}

// handlePollSettingsSave 写首查延迟（FR-4.12 修订 v1.63）。只收 first_poll_s；
// 缺字段 = 未改动（PATCH 语义）。
func (s *Server) handlePollSettingsSave(w http.ResponseWriter, r *http.Request) {
	if s.d.SetPollSettings == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_poll_settings_unavailable"})
		return
	}
	var body struct {
		FirstPollS *int `json:"first_poll_s"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 2048)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if body.FirstPollS == nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "first_poll_s 必填"})
		return
	}
	if err := s.d.SetPollSettings(body.FirstPollS); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_poll_settings_failed", "hint": err.Error()})
		return
	}
	s.d.audit("管理面: 首查延迟 => " + strconv.Itoa(*body.FirstPollS) + "s")
	writeJSON(w, http.StatusOK, map[string]any{"ok": true})
}

// handleExport 导出配置包（FR-9.13）。
// 包里是明文 key —— 只有拿到面板会话的人能下载，禁止任何缓存。
func (s *Server) handleExport(w http.ResponseWriter, r *http.Request) {
	if s.d.ExportConfig == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_export_unavailable"})
		return
	}
	b, err := s.d.ExportConfig()
	if err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_export_failed", "hint": err.Error()})
		return
	}
	name := "agnesproxy-config-" + time.Now().Format("20060102-1504") + ".json"
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Content-Disposition", `attachment; filename="`+name+`"`)
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	_, _ = w.Write(b)
}

// handleImport 导入配置包（整体覆盖 key.txt，包里带 config 时一并覆盖 config.json）。
func (s *Server) handleImport(w http.ResponseWriter, r *http.Request) {
	if s.d.ImportConfig == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_import_unavailable"})
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 4<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": "读取上传内容失败"})
		return
	}
	sum, err := s.d.ImportConfig(body)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_import_failed", "hint": err.Error()})
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "result": sum})
}

// handlePassword 设置/清除管理密码（FR-13.13 v1.8）。
// 两个硬约束：
//  1. 监听到了局域网就不能清空密码（清完面板就成局域网公共物）；
//  2. 已经设了密码时，改密码要先验证旧密码（否则浏览器里任何脚本都能改）。
func (s *Server) handlePassword(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Old      string `json:"old"`
		Password string `json:"password"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4096)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if s.d.SetPassword == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_password_unavailable"})
		return
	}
	if s.d.Sess.HasPassword() && !s.d.Sess.CheckPassword(body.Old) {
		// 本机会话（托盘双击 / 右键「系统设置」签发的令牌换来的）允许免旧密码
		// 重置——这是忘记密码时的唯一救生口；远程密码登录的会话仍必须验旧密码。
		if !s.d.Sess.TokenSession(sessionCookie(r)) {
			// 与 CheckPassword 同口径：首尾空白是软键盘产物，不算密码的一部分。
			body.Old = strings.Trim(body.Old, " \t\r\n")
			body.Password = strings.Trim(body.Password, " \t\r\n")
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "proxy_bad_password", "hint": "旧密码不正确；忘记密码请用托盘右键「系统设置」在本机重置"})
			return
		}
	}
	if body.Password == "" && s.allowRemote() {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "proxy_password_required",
			"hint":  "面板已暴露到局域网，不能清除密码；请先把监听地址改回 127.0.0.1",
		})
		return
	}
	if body.Password != "" {
		if err := ValidatePasswordPolicy(body.Password); err != nil {
			writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_weak_password", "hint": err.Error()})
			return
		}
	}
	if err := s.d.SetPassword(body.Password); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_password_failed", "hint": err.Error()})
		return
	}
	// 改密码会把所有会话与令牌作废（旧 cookie 不能再用了）。
	// 但提出这次修改的浏览器不该因此被自己踢下线 —— 用刚设的密码给它签一个新会话。
	resp := map[string]any{"ok": true, "has_password": body.Password != ""}
	if body.Password != "" {
		if c, ok := s.d.Sess.ExchangePassword(body.Password, clientIP(r)); ok {
			s.d.Sess.setCookie(w, c)
			resp["session_renewed"] = true
		}
	}
	s.touch()
	writeJSON(w, http.StatusOK, resp)
}

// handleListen 改监听地址。不重启生效：改完提示用户重启（新监听没有热切换的理由，
// 而热切换意味着要同时广播两个地址，徒增一条易错路径）。
func (s *Server) handleListen(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Listen string `json:"listen"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	addr, err := NormalizeListen(body.Listen)
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_listen", "hint": err.Error()})
		return
	}
	if s.d.SetListen == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_listen_unavailable"})
		return
	}
	if addr != "127.0.0.1" && !s.d.Sess.HasPassword() {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "proxy_password_required",
			"hint":  "监听非本机地址前必须先设管理密码（否则局域网内任何设备都能打开面板、查看 key 明文）",
		})
		return
	}
	// restart_required 必须在 SetListen 之前取：SetListen 会把配置就地改成新值，
	// 之后再比对就永远相等（曾经这么写，面板于是看到「不用重启」，用户改了没生效）。
	changed := addr != s.d.listen()
	if err := s.d.SetListen(addr); err != nil {
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "proxy_listen_failed", "hint": err.Error()})
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "listen": addr, "restart_required": changed,
	})
}

// handlePort 改监听端口（v1.64）。与监听地址同款：不热切换，保存后由用户
// 重启生效（端口是壳的 bind 职责，SetPort 由壳实现并落壳级 config.json）。
func (s *Server) handlePort(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Port int `json:"port"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if body.Port < 1 || body.Port > 65535 {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_port", "hint": "端口需在 1–65535 之间"})
		return
	}
	if s.d.SetPort == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_port_unavailable"})
		return
	}
	// 与 handleListen 同一条时序红线：restart_required 必须在落盘前取
	//（落盘后配置已变，再比对永远相等 —— 面板会看到「不用重启」，用户改了没生效）。
	changed := body.Port != s.d.portOf()
	if err := s.d.SetPort(body.Port); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_port_failed", "hint": err.Error()})
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{
		"ok": true, "port": body.Port, "restart_required": changed,
	})
}

func (s *Server) handleAutostart(w http.ResponseWriter, r *http.Request) {
	var body struct {
		On bool `json:"on"`
	}
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1024)).Decode(&body); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_bad_request", "hint": err.Error()})
		return
	}
	if s.d.SetAuto == nil {
		writeJSON(w, http.StatusNotImplemented, map[string]string{"error": "proxy_autostart_unavailable"})
		return
	}
	if err := s.d.SetAuto(body.On); err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "proxy_autostart_failed", "hint": err.Error()})
		return
	}
	s.touch()
	writeJSON(w, http.StatusOK, map[string]any{"ok": true, "on": body.On})
}

func (s *Server) handleLogTail(w http.ResponseWriter, r *http.Request) {
	n, _ := strconv.Atoi(r.URL.Query().Get("n"))
	if n <= 0 || n > 500 {
		n = 200
	}
	writeJSON(w, http.StatusOK, map[string]any{"lines": s.d.LogTail(n)})
}

// ---- 静态页 ----

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	if r.URL.Path != "/" {
		http.NotFound(w, r)
		return
	}
	// FR-4.11：内嵌面板必须 no-cache。少了这行，改了 UI 拷过去exe 后面板还是旧的，
	// 排查方向会被带到「代码没生效」，实际是浏览器缓存。
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = w.Write(s.d.indexHTML())
}

// handleFavicon 用面板自带的小图标回浏览器，不让这个请求落到 catch-all 转发上游。
func (s *Server) handleFavicon(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	b, ok := s.d.static("icon.png")
	if !ok {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	w.Header().Set("Content-Type", "image/png")
	_, _ = w.Write(b)
}

func (s *Server) handleStatic(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	name := r.PathValue("name")
	b, ok := s.d.static(name)
	if !ok {
		http.NotFound(w, r)
		return
	}
	switch {
	case strings.HasSuffix(name, ".css"):
		w.Header().Set("Content-Type", "text/css; charset=utf-8")
	case strings.HasSuffix(name, ".js"):
		w.Header().Set("Content-Type", "application/javascript; charset=utf-8")
	case strings.HasSuffix(name, ".png"):
		w.Header().Set("Content-Type", "image/png")
	case strings.HasSuffix(name, ".ico"):
		w.Header().Set("Content-Type", "image/vnd.microsoft.icon")
	}
	_, _ = w.Write(b)
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

// auditf 记管理面审计动作（reveal/revive/cooldown/shutdown）。
// 默认丢弃：单测与 --selftest 不应往日志里灌噪声；main 用 SetAudit 接上真日志。
var auditf = func(format string, args ...any) { _ = format }

// SetAudit 让 main 注入审计实现。
func SetAudit(f func(format string, args ...any)) {
	if f != nil {
		auditf = f
	}
}
