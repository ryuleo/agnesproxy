// Package config 内置默认值与 config.json 覆盖（设计方案 §11）。
//
// 纪律：所有超时/上限**必须**经取值方法（Timeout/MaxBody/…）读取，它们内部走
// `atLeast` 只放大不压低（FR-4.4：本地值低于上游实际耗时会造成「本地先掐断」，
// 表现为随机失败且无法复现）。
package config

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Cooldown 冷却参数（秒）。CreateRestS 是视频建单成功后的端点级歇息秒数（FR-3.18）。
// 0 = 关闭；atLeast 下限 5s 防抖动。上限 300s：歇息是负载均衡手段不是惩罚。
type Cooldown struct {
	SoftS             int  `json:"soft_s"`
	HardS             int  `json:"hard_s"`
	ModelS            int  `json:"model_s"`
	ErrThreshold      int  `json:"err_threshold"`
	RespectRetryAfter bool `json:"respect_retry_after"`
	// CreateRestS 建单成功后该号 video_create 端点的歇息秒数（FR-3.18，
	// 默认 30，0 = 关闭，上限 300）。
	CreateRestS int `json:"create_rest_s,omitempty"`
}

// ProbeCfg 探活配置。
type ProbeCfg struct {
	IntervalMin int    `json:"interval_min"`
	Path        string `json:"path"`
	Anchor      string `json:"anchor"` // dead_at（FR-6.6）
}

// Timeouts 超时矩阵。
type Timeouts struct {
	ConnectS    int            `json:"connect_s"`
	Header      map[string]int `json:"header"` // chat/images/video_create/video_poll
	StreamIdleS int            `json:"stream_idle_s"`
}

// PollCfg 视频轮询节奏（FR-4.12：v1 用于回提示头，v2 代轮询用同一份）。
type PollCfg struct {
	IntervalMS   int `json:"interval_ms"`
	JitterMS     int `json:"jitter_ms"`
	BackoffMaxMS int `json:"backoff_max_ms"`
	MaxWaitS     int `json:"max_wait_s"`
	// FirstPollS 是建单成功到**第一次查询**的最小间隔（FR-4.12 修订 v1.63，
	// 用户实测：单任务独号建单后 5 秒首查必撞 429——上游对「刚建的单」有
	// 查询冷却期，官方文档嘴上的 1-2s 建议与实况不符）。默认 30s，0 = 不延迟
	//（旧行为）。轮询是"查进度"不是"发请求"，晚 30s 首查无副作用，换来的是
	// 首查一次过、少撞一轮 30-40s 的退避。
	FirstPollS int `json:"first_poll_s,omitempty"`
}

// AffinityCfg 亲和表。
type AffinityCfg struct {
	Enabled bool `json:"enabled"`
	TTLH    int  `json:"ttl_h"`
	Cap     int  `json:"cap"`
	Persist bool `json:"persist"` // FR-5.3：v1 默认 false
}

// Pricing 估算单价（人民币）。逐条带来源（设计方案 §4.6）。
type Pricing struct {
	VideoPerSecondCNY map[string]float64 `json:"video_per_second_cny"`
	VideoFlash720pCNY float64            `json:"video_flash_720p_cny"`
	ImagePer1kCNY     map[string]float64 `json:"image_per_1k_cny"`
	Source            string             `json:"source"`
	// FreeNow 表示「当前官方限时免费，实际支出为 0」。
	// 表里保留的是挂牌价：面板据此显示「已白嫖 ¥X」而不是「花费 ¥X」，
	// 免得用户以为钱真扣了（2026-10-30 用户反馈 m05053）。
	// nil 视为 true（缺省即免费），哪天官方收费了在 config.json 里写 false。
	FreeNow *bool `json:"free_now"`
}

func boolPtr(v bool) *bool { return &v }

// PricingFree 报告当前是否限时免费。
func (c Config) PricingFree() bool {
	return c.Pricing.FreeNow == nil || *c.Pricing.FreeNow
}

// RPMKnown 已知限额对照表。Free 为 null ⇒ 面板显示「—」（FR-8.8/OQ-18）。
type RPMKnown struct {
	AgentPlan map[string][]int  `json:"agent_plan"`
	Free      *map[string][]int `json:"free"`
}

// AuthCfg 面板鉴权。
//
// 默认 false（FR-13.13 v1.8）：本服务只绑 127.0.0.1，写操作另有 Host 守卫（FR-10.5）
// 与 Origin 守卫兜底，浏览器跨站与 DNS rebinding 都进不来；此时再要一次「登录」
// 对单人自用只等于多一道无收益的摩擦。
//
// **唯一例外**：`GET /reveal/{id}`（唯一会把 key 明文交出去的接口）无论此项如何
// 都要求登录令牌 —— 否则本机任何进程都能顺手取走可计费的 key。
type AuthCfg struct {
	RequireLogin bool `json:"require_login"`

	// Listen 是监听地址。默认 127.0.0.1：只有本机能连。
	// 想用手机/平板访问面板就把改 Listen 为 0.0.0.0（或某个局域网 IP）——
	// 但那时必须同时设 PasswordHash，否则程序拒绝启动：
	// 一个只要猜到 IP 就能改 key、看 key 明文的代理，比不能用更糟。
	Listen string `json:"listen"`

	// PasswordHash 是管理密码的 PBKDF2 摘要（见 internal/admin/password.go），
	// 从不存明文。设了密码就等于开启登录：手机浏览器输一次密码拿会话 cookie。
	PasswordHash string `json:"password_hash"`
}

// IsLoopback 判断当前配置是否只服务本机（空值按默认 127.0.0.1 处理）。
func (a AuthCfg) IsLoopback() bool {
	s := strings.TrimSpace(a.Listen)
	if s == "" || s == "127.0.0.1" || s == "localhost" || s == "::1" || s == "[::1]" {
		return true
	}
	if strings.HasPrefix(s, "127.") {
		return true
	}
	return false
}

// Exposed 表示这次运行会把面板暴露到本机之外（局域网可达）。
func (a AuthCfg) Exposed() bool { return !a.IsLoopback() }

// NeedLogin 汇总三档：显式开了、设了密码、或监听到了局域网。
// 前两档由用户选；第三档没有选择余地（暴露出去就必须登录）。
func (a AuthCfg) NeedLogin() bool {
	return a.RequireLogin || a.PasswordHash != "" || a.Exposed()
}

// LogCfg 日志留存。
type LogCfg struct {
	KeepDays int `json:"keep_days"`
	FailRing int `json:"fail_ring"`
}

// Config 是运行配置。
type Config struct {
	// ConfigVersion 是配置文件自身的格式版本（v3 = key/排序/备注并入本文件，FR-1.9）。
	// v2 及更早：key 在 key.txt、顺序在 priority.json、备注在 state.json，
	// 由 `--migrate-v2` 一次性迁移，平时绝不回读那三个文件。
	ConfigVersion int `json:"config_version"`

	Port               int         `json:"port"`
	GlobalConcurrency  int         `json:"global_concurrency"`
	QueueWaitS         int         `json:"queue_wait_s"`
	MaxBodyMB          int         `json:"max_body_mb"`
	RetryNonIdempotent bool        `json:"retry_non_idempotent"`
	Cooldown           Cooldown    `json:"cooldown"`
	Probe              ProbeCfg    `json:"probe"`
	Timeouts           Timeouts    `json:"timeouts"`
	Poll               PollCfg     `json:"poll"`
	Affinity           AffinityCfg `json:"affinity"`
	Auth               AuthCfg     `json:"auth"`
	Pricing            Pricing     `json:"pricing"`
	RPMKnown           RPMKnown    `json:"rpm_known"`
	Log                LogCfg      `json:"log"`

	// Orders 是三套调用类别的选号顺序（FR-3.13），键为 chat / images / video。
	// 面板拖动/上下移写这里；key.txt 退役后它是顺序的唯一事实来源。
	Orders map[string][]string `json:"orders,omitempty"`
	// Notes 是每把 key 的备注名（键 = key id，FR-9.16）。明文存放：名字不是秘密。
	Notes map[string]string `json:"notes,omitempty"`
	// ModelFilters 是每把 key 的调用过滤（FR-3.16）。键 = key id，明文存放
	// （模型名不是秘密）。与 Notes 同款纪律：**只存偏差**——没有条目的 key
	// 一切调用放行（默认全开），老配置零迁移。判据消费方是 pool.healthyLocked。
	ModelFilters map[string]ModelFilterCfg `json:"model_filters,omitempty"`
	// KeySchedules 是每把 key 的时段禁用（FR-3.17）。键 = key id，明文存放。
	// 与 ModelFilters 同款纪律：只存偏差，无条目 = 不限时段。判据是**现算**
	// 的时间窗（healthyLocked 拿 now 即判），不写状态、不起定时器。
	KeySchedules map[string]KeyScheduleCfg `json:"key_schedules,omitempty"`
	// Keys 是 key 行集合的密文（FR-1.9）。nil = 还没有 key。
	Keys *KeysBlob `json:"keys,omitempty"`

	// Plugins 是插件的宿主级开关（schema 只增不减）。
	// 缺失/nil = 全部插件 enabled（宽容默认：老配置行为不变）。
	// 键 = 插件名（"agnes"）；lazy 语义见 host 包。
	Plugins map[string]PluginSwitch `json:"plugins,omitempty"`

	// 运行时路径（随 exe 定位，FR-11.2；不由 config.json 提供）
	DataDir   string `json:"-"`
	StateFile string `json:"-"`
}

// PluginSwitch 是单个插件的宿主级开关。
type PluginSwitch struct {
	Enabled bool `json:"enabled"`
	Lazy    bool `json:"lazy"`
}

// ModelFilterCfg 是一把 key 的调用过滤（FR-3.16）。
// 两个零值都表示「不禁」：空 map/nil 切片 = 全开。类别按 pool.ClassOf 的
// 端点路径维度生效；模型黑名单**精确匹配**请求里的 model 名。
type ModelFilterCfg struct {
	// DisabledClasses 被禁的调用类别（chat/images/video）。空 = 全开。
	DisabledClasses []string `json:"disabled_classes,omitempty"`
	// BlockedModels 被禁的模型名（精确匹配）。空 = 不禁。
	BlockedModels []string `json:"blocked_models,omitempty"`
}

// KeyScheduleCfg 是一把 key 的时段禁用（FR-3.17）。
// Start/End 是本地时间 "HH:MM"（Start > End = 跨零点，如 00:00–08:00）；
// DisabledClasses 是窗口内被禁的调用类别（chat/images/video）。
// 三者全零 = 未启用（runtime 层判空删条目，config 只存偏差）。
type KeyScheduleCfg struct {
	Start           string   `json:"start,omitempty"`
	End             string   `json:"end,omitempty"`
	DisabledClasses []string `json:"disabled_classes,omitempty"`
}

// Default 返回 §11 的内置默认值。
func Default() Config {
	c := Config{ConfigVersion: 3, Port: 8787, GlobalConcurrency: 64, QueueWaitS: 60, MaxBodyMB: 32}
	c.Cooldown = Cooldown{SoftS: 60, HardS: 18000, ModelS: 60, ErrThreshold: 3, RespectRetryAfter: true,
		CreateRestS: 30}
	c.Probe = ProbeCfg{IntervalMin: 10, Path: "/v1/models", Anchor: "dead_at"}
	c.Timeouts = Timeouts{ConnectS: 10, StreamIdleS: 90,
		Header: map[string]int{"chat": 60, "images": 180, "video_create": 60, "video_poll": 30,
			"global": 120}} // global = 未归类端点的兜底（FR-4.4）
	c.Poll = PollCfg{IntervalMS: 1500, JitterMS: 500, BackoffMaxMS: 30000, MaxWaitS: 900, FirstPollS: 30}
	// Persist 默认 true（FR-5.3 v1.35 改判）：OQ-1 实测跨 key 不可查，亲和表丢了
	// 轮询就永远到不了建单号——今天 17 个卡死任务就是这么来的。
	c.Affinity = AffinityCfg{Enabled: true, TTLH: 24, Cap: 1000, Persist: true}
	c.Auth = AuthCfg{RequireLogin: false, Listen: "127.0.0.1"}
	c.Pricing = Pricing{
		VideoPerSecondCNY: map[string]float64{"720P": 0.15, "1080P": 0.25, "1K": 0.25, "2K": 0.35},
		VideoFlash720pCNY: 0,
		ImagePer1kCNY:     map[string]float64{"1K": 70, "2K": 120, "3K": 140, "4K": 160},
		Source:            "官方文档 pricing@2026-10-29",
		FreeNow:           boolPtr(true),
	}
	c.RPMKnown = RPMKnown{AgentPlan: map[string][]int{
		"text": {60, 100, 200, 500}, "img_1k": {60, 80, 100, 150},
		"img_2k": {40, 60, 80, 100}, "img_3k_4k": {1, 1, 1, 2}, "video": {2, 2, 3, 5},
	}}
	c.Log = LogCfg{KeepDays: 14, FailRing: 100}
	return c
}

// Load 读 dir/config.json。缺失 ⇒ 用默认（首次运行无配置是正常态，不报错）。
// 解析失败 ⇒ 返回默认值 + error（调用方记日志，绝不带着半套配置起，FR-11.3）。
func Load(dir string) (Config, error) {
	c := Default()
	path := filepath.Join(dir, "config.json")
	data, err := os.ReadFile(path)
	if errors.Is(err, os.ErrNotExist) {
		c.finish(dir)
		return c, nil
	}
	if err != nil {
		c.finish(dir)
		return c, err
	}
	if uerr := json.Unmarshal(data, &c); uerr != nil {
		d := Default()
		d.finish(dir)
		return d, uerr
	}
	c.finish(dir)
	return c, nil
}

func (c *Config) finish(dir string) {
	c.DataDir = dir
	c.StateFile = filepath.Join(dir, "state.json")
	if c.Timeouts.Header == nil {
		c.Timeouts.Header = Default().Timeouts.Header
	}
	if c.Pricing.VideoPerSecondCNY == nil {
		c.Pricing.VideoPerSecondCNY = Default().Pricing.VideoPerSecondCNY
	}
	if strings.TrimSpace(c.Auth.Listen) == "" {
		c.Auth.Listen = "127.0.0.1"
	}
}

// Save 把配置写回 dir/config.json（原子写）。
// 面板上「改监听地址」「设/清管理密码」都要落盘才能跨重启生效 ——
// 只存在内存里的安全设置，下次开机就悄悄变回默认（不设防），那才是真危险。
func Save(dir string, c Config) error {
	path := filepath.Join(dir, "config.json")
	b, err := json.MarshalIndent(c, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// ---- 取值入口：只放大不压低 ----

// Timeout 某端点类的响应头超时，下限 floorS（FR-4.4）。未知端点走 global 兜底，
// 不许悄悄套用 chat 的 60s —— 出图/长任务被本地掐断是最难复现的一类故障。
func (c Config) Timeout(ep string, floorS int) time.Duration {
	v, ok := c.Timeouts.Header[ep]
	if !ok {
		v = c.Timeouts.Header["global"]
	}
	if v == 0 {
		v = 120
	}
	return time.Duration(atLeast(v, floorS)) * time.Second
}

// ConnectTimeout 下限 5s。
func (c Config) ConnectTimeout() time.Duration {
	return time.Duration(atLeast(c.Timeouts.ConnectS, 5)) * time.Second
}

// StreamIdle 下限 60s。
func (c Config) StreamIdle() time.Duration {
	return time.Duration(atLeast(c.Timeouts.StreamIdleS, 60)) * time.Second
}

// MaxBody 请求体上限字节，下限 8MB（FR-4.8）。
func (c Config) MaxBody() int64 {
	return int64(atLeast(c.MaxBodyMB, 8)) * 1024 * 1024
}

// CooldownCfg 转成 pool 用的时长（下限防误配成 0 造成抖动）。
// CreateRest 例外：显式 0 = 关闭（合法配置，不设下限），负数与超上限夹到 [0, 300s]。
func (c Config) CooldownCfg() (soft, hard, model time.Duration, threshold int) {
	return time.Duration(atLeast(c.Cooldown.SoftS, 15)) * time.Second,
		time.Duration(atLeast(c.Cooldown.HardS, 60)) * time.Second,
		time.Duration(atLeast(c.Cooldown.ModelS, 15)) * time.Second,
		atLeast(c.Cooldown.ErrThreshold, 1)
}

// CreateRestCfg 建单歇息时长（FR-3.18）。缺省（未配置）= 30s；显式 0 = 关闭；
// 夹在 [0, 300s]。
func (c Config) CreateRestCfg() time.Duration {
	v := c.Cooldown.CreateRestS
	if v < 0 {
		v = 0
	}
	if v > 300 {
		v = 300
	}
	// omitempty 的缺省值为 0，但老配置没有这个键、语义应是默认 30s——
	// 用指针语义做不到（int 零值歧义），约定：没写过 config 的运行实例
	// 第一次保存时会显式写入。这里 0 视为用户显式关闭，30 由 Default() 兜底。
	return time.Duration(v) * time.Second
}

// FirstPollCfg 建单到首查的最小间隔（FR-4.12 修订 v1.63）。缺省 = 30s；
// 显式 0 = 关闭（旧行为：随机相位后立即查）；夹在 [0, 600s]。
func (c Config) FirstPollCfg() time.Duration {
	v := c.Poll.FirstPollS
	if v < 0 {
		v = 0
	}
	if v > 600 {
		v = 600
	}
	return time.Duration(v) * time.Second
}

func atLeast(v, floor int) int {
	if v < floor {
		return floor
	}
	return v
}
