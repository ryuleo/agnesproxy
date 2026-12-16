// Package stats 是记账引擎（FR-8）。
//
// 三个必须先知道的坑，它们决定了代码形状：
//
//  1. 统计归位（FR-3.9）：一次请求换过 key 时，失败 key 只进它自己的失败桶，
//     客户端那一行记最终状态。若「按最终状态记全表」，A 号 429 永远看不出来；
//     若「按首次结果记」，成功请求会被记成失败。
//  2. 「不知道」≠「零」（FR-8.5）：上游没返 seconds/usage 时不写 0，而是不入账，
//     面板渲染「—」。把未知当零会让人以为今天没花钱。
//  3. 秒数是两阶段结算（FR-8.6）：建任务只有请求秒，返回秒要等轮询进终态。
//     官方示例请求 "5" 响应 "4" —— 二者可以不等，所以金额一律以返回口径为准；
//     取不到返回秒时保留请求口径并标 estimated，不得记 0。
package stats

import (
	"encoding/json"
	"math"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"agnesproxy/internal/classify"
)

// EndpointClass 是超时矩阵、冷却维度与统计共用的端点分类（FR-4.4/FR-3.11/FR-8.2）。
type EndpointClass string

const (
	ECChat        EndpointClass = "chat"
	ECImages      EndpointClass = "images"
	ECVideoCreate EndpointClass = "video_create"
	ECVideoPoll   EndpointClass = "video_poll"
	ECOther       EndpointClass = "other"
)

// Row 是一次「客户端请求」的记账输入，由 proxy 在请求结束时构造一次（FR-3.9）。
type Row struct {
	ReqID    string
	KeyID    string // 最终服务的 key（成功或最终失败的那把）
	Endpoint string // 实际请求路径
	Class    EndpointClass
	Model    string
	Status   int
	Kind     classify.Kind
	Ms       int64
	Attempts int // 本次请求实际打出去的上游调用次数（含最终这次）
	// RotationFrom 是本次请求里先试过但被换掉的 key：只进各自失败桶，不进总数。
	RotationFrom []string

	// 产出量（FR-8.6/8.7）。零值 = 未取到，不入账。
	TaskID       string // 视频任务 id（video_id），轮询结算要用它配对
	ReqSeconds   int
	RetSeconds   int
	InputSeconds int
	InputImages  int
	SizeTier     string
	Images       int
	// SecEstimated：返回秒取不到、按请求秒估算时由 proxy 置真。
	SecEstimated bool
	// Note 是清洗后的上游原因（FR-8.4）：进失败日志，帮面板回答「为什么挂」。
	// proxy 侧负责先过 SanitizeReason，这里不做二次假设。
	Note string

	TS time.Time
}

// Accum 是秒数/张数/金额的累计器。金额用微元（1e-6 CNY）整数存，
// 避免浮点在长期累加下漂。
type Accum struct {
	Count int `json:"count"`
	// Polls 是视频轮询（GET /agnesapi?video_id=）的次数，**刻意与 Count 分开**
	// （FR-8.16，用户 m07791「轮询就别算次数了吧，没啥价值」）：轮询既不出图也不
	// 建单，一次只有几十毫秒，但它一次生成要被打上百遍 —— 实测今日 1358 次里
	// 988 次是轮询（73%），全算进「调用次数」就把大盘数字撑爆、把均耗时拉平。
	Polls int `json:"polls"`
	// Success/Fail 是**客户端请求**的成败（FR-8.16 口径：轮询单列在 Polls，不进这里）。
	// v1.24 之前这两个字段只写在 DayStat 上，而 DayStat 的 count/success/fail 与内嵌
	// Accum 的 count 构成 JSON 影子（外层赢），于是「按天行」和「活账」各记一摊 ——
	// 实测按天行 count=1491（含轮询、旧口径）、同日活账 959（新口径），面板两个数。
	// 现在账本字段统一在 Accum 里，DayStat 只剩 Date + Accum 一份数。
	Success      int            `json:"success"`
	Fail         int            `json:"fail"`
	ReqSeconds   int            `json:"req_seconds"`
	RetSeconds   int            `json:"ret_seconds"`
	InputSeconds int            `json:"input_seconds"`
	Estimated    int            `json:"estimated_rows"`
	CostCNYMicro int64          `json:"cost_cny_micro"`
	ImagesByTier map[string]int `json:"images_by_tier,omitempty"`
	VideosByTier map[string]int `json:"videos_by_tier,omitempty"`
	// Images 是出图总张数，**派生量**：权威永远是上面的 ImagesByTier —— 计费时顺手加一次，
	// 加载时一律用 Σ ImagesByTier 覆写（reconcileLedgerLocked）。单列是因为面板三处都要这个数
	// （今日产出格 / 趋势图 / 逐号合计），各自 map 求和就出现「分档 map 合计 251 张、
	// 卡片显示 0 张」（FR-8.18，用户 m08015「今日产出为什么和上面对不上」）。
	Images int `json:"images,omitempty"`
	// ByClass 是按端点分类的调用次数（FR-8.11，用户 m06034：面板要分得清
	// 「文本几次 / 图片几张 / 视频几秒」）。键取 EndpointClass 原值，
	// 视频创建与轮询分开存，展示时再并成「视频」一类。
	ByClass map[string]int `json:"by_class,omitempty"`
}

func (a *Accum) init() {
	if a.ImagesByTier == nil {
		a.ImagesByTier = map[string]int{}
	}
	if a.VideosByTier == nil {
		a.VideosByTier = map[string]int{}
	}
	if a.ByClass == nil {
		a.ByClass = map[string]int{}
	}
}

// ClassCount 取某一类的调用次数（nil 安全：旧 state.json 没有 by_class 字段）。
func (a Accum) ClassCount(c EndpointClass) int { return a.ByClass[string(c)] }

// VideoSeconds 是视频产出秒数：优先返回秒（实际结算口径），取不到退回请求秒。
// estimated 为真 ⇒ 秒数是按请求估的，面板要标「估」。
func (a Accum) VideoSeconds() (seconds int, estimated bool) {
	return a.RetSeconds, a.Estimated > 0 && a.RetSeconds == 0
}

// KeyCount 是单 key 计数（FR-8.1）。Today 跨日清零，Total 永久。
type KeyCount struct {
	Total int `json:"total"`
	// Polls / TodayPolls 与 Accum.Polls 同口径（FR-8.16）：轮询不进 Total/Today，
	// 单开一份，面板要能说明「这把号今天被查了多少遍」。TodayPolls 跨日清零。
	Polls      int            `json:"polls"`
	TodayPolls int            `json:"today_polls"`
	Success    int            `json:"success"`
	Fail       int            `json:"fail"`
	Today      int            `json:"today"`
	TodayOK    int            `json:"today_success"`
	MsTotal    int64          `json:"ms_total"`
	ByKind     map[string]int `json:"by_kind,omitempty"`
	ByClass    map[string]int `json:"by_class,omitempty"`
	// Out / TodayOut 是这把号的产出量（FR-8.14，用户 m06649：统计页要看得见
	// 「这把号今天出了几张图、几秒视频」）。Out 永久累计，TodayOut 跨日清零。
	Out      Output `json:"out"`
	TodayOut Output `json:"today_out"`
	// TodayByClass 是今日按类别的调用次数。lifetime 的同类计数已有 ByClass，
	// 这里单开一份只因为它要跨日清零（面板按 key 看「今天各跑了啥」）。
	TodayByClass map[string]int `json:"today_by_class,omitempty"`
	// ClassOK / TodayClassOK 是按类别的**成功**数（FR-8.23）：ByClass 是
	// 「这把号最终服务的调用」含成功与失败，用户要看「建单 N 次、成功几次」
	// 就得两个数相减——不如直接记成功数。与 ByClass 同一判定点写入。
	ClassOK      map[string]int `json:"class_ok,omitempty"`
	TodayClassOK map[string]int `json:"today_class_ok,omitempty"`
}

// Output 是按 key 的产出量。字段口径与 Accum 的同名字段一致，刻意不带
// Count/ByClass/金额：调用次数 KeyCount 自己已经有了，金额只入全局日账本
// —— 一次请求换过 key 时把金额摊到各把号上会算出谁都不对的数。
type Output struct {
	ReqSeconds   int            `json:"req_seconds,omitempty"`
	RetSeconds   int            `json:"ret_seconds,omitempty"`
	InputSeconds int            `json:"input_seconds,omitempty"`
	Estimated    int            `json:"estimated_rows,omitempty"`
	ImagesByTier map[string]int `json:"images_by_tier,omitempty"`
	VideosByTier map[string]int `json:"videos_by_tier,omitempty"`
	// Images 是出图总张数（派生量，口径同 Accum.Images：加载时按 Σ ImagesByTier 覆写，
	// 计费时顺手加 —— 两头都写才不会「加载后对了，跑一会儿又漂」。
	Images int `json:"images,omitempty"`
}

func (o *Output) init() {
	if o.ImagesByTier == nil {
		o.ImagesByTier = map[string]int{}
	}
	if o.VideosByTier == nil {
		o.VideosByTier = map[string]int{}
	}
}

func cloneOutput(o Output) Output {
	cp := o
	if o.ImagesByTier != nil {
		cp.ImagesByTier = make(map[string]int, len(o.ImagesByTier))
		for s, n := range o.ImagesByTier {
			cp.ImagesByTier[s] = n
		}
	}
	if o.VideosByTier != nil {
		cp.VideosByTier = make(map[string]int, len(o.VideosByTier))
		for s, n := range o.VideosByTier {
			cp.VideosByTier[s] = n
		}
	}
	return cp
}

// Dim 是端点/模型维度的计数与平均耗时（FR-8.2）。
type Dim struct {
	Count int   `json:"count"`
	AvgMs int64 `json:"avg_ms"`
}

// FailEntry 是失败日志环形缓冲的一行（FR-8.4）。
type FailEntry struct {
	TS       time.Time `json:"ts"`
	KeyID    string    `json:"key_id"`
	Endpoint string    `json:"endpoint"`
	Status   int       `json:"status"`
	Kind     string    `json:"kind"`
	Reason   string    `json:"reason"`
	Ms       int64     `json:"ms"`
}

// MinutePoint 是每分钟请求数（FR-8.3，内存 60 点，不落盘）。
type MinutePoint struct {
	Minute int64 `json:"minute"`
	Count  int   `json:"count"`
}

// PricingTable 是官方单价表的可查询形态（config.Pricing 的运行时投影）。
// 每条都必须带 Source，面板要显示「单价来源」（判据分层：【官方文档】/【实测】/【猜测】）。
type PricingTable struct {
	VideoPerSec map[string]float64 `json:"video_per_second_cny"` // 按档位
	FlashPerSec float64            `json:"video_flash_720p_cny"` // agnes-video-2.5-flash 现价 ¥0
	ImagePer1k  map[string]float64 `json:"image_per_1k_cny"`     // 每千张
	Src         string             // 价格表来源，透出到 /stats.pricing_source
	Free        bool               // 当前官方限时免费：挂牌价照算，只影响面板措辞（不改变记账）
}

// VideoPerSecond 返回每秒单价。flash 模型走单独价（限时免费 = 0）。
func (p *PricingTable) VideoPerSecond(model, tier string) (float64, bool) {
	if p == nil {
		return 0, false
	}
	if strings.Contains(strings.ToLower(model), "flash") {
		return p.FlashPerSec, true
	}
	if tier == "" {
		return 0, false
	}
	v, ok := p.VideoPerSec[strings.ToUpper(tier)]
	return v, ok
}

// ImagePerThousand 返回每千张单价（FR-8.7 按档计费）。
func (p *PricingTable) ImagePerThousand(tier string) (float64, bool) {
	if p == nil || tier == "" {
		return 0, false
	}
	v, ok := p.ImagePer1k[strings.ToUpper(tier)]
	return v, ok
}

// Source 是判据来源标注。
func (p *PricingTable) Source() string {
	if p == nil {
		return ""
	}
	return p.Src
}

// Engine 是并发安全的记账中心。
type Engine struct {
	mu sync.Mutex

	pricing *PricingTable
	now     func() time.Time

	perKey     map[string]*KeyCount
	byEndpoint map[string]dimRaw
	byModel    map[string]dimRaw

	today string              // "2006-01-02"
	day   Accum               // 今日（跨日清零）
	total Accum               // 累计（落盘）
	days  map[string]*DayStat // 按天账本，最多 HistDays 天（FR-8.9）
	hours [24]HourStat        // 今天按小时（FR-8.10），跨日清零

	pending     map[string]*pendingVideo // taskID → 待结算视频（返回秒未到）
	settledDone map[string]bool          // 已结算视频任务（FR-8.6 修订：结算幂等，重复轮询不重复计秒）
	ring        [60]MinutePoint
	failLog     []FailEntry
	failCap     int

	// rev 是账本版本号：凡是会进 state.json 的变更都 +1（调用方持锁）。
	// 落盘循环靠它判断「这一拍有没有东西要写」——原来无条件每 30s 写一次，
	// 空闲一天白写 2880 次。
	rev uint64

	// 轮询账目回调（0.2.41 可观测性，SetPollObservers 注入；nil = 面板缺列）。
	pollMeta   func(taskID string) (polls, rateLimited, lastPollAgo int, ok bool)
	keyCooling func(keyID string) bool
}

type dimRaw struct {
	count int
	ms    int64
}

// PendingTaskView 是在跑任务的对外形态（FR-8.24）。
type PendingTaskView struct {
	TaskID     string `json:"task_id"`
	KeyID      string `json:"key_id"`
	Model      string `json:"model,omitempty"`
	ReqSeconds int    `json:"req_seconds,omitempty"`
	At         string `json:"at"`
	// 0.2.41 可观测性：代轮询账目（数据源是 poller，经 Deps.PollMeta 注入）。
	// Polls 已执行查询次数；RateLimited 累计 429 次数；LastPollAgoS 距上次查询
	// 秒数（-1 = 还没查过——首查被相位/退避推迟时面板要能看出来）；
	// KeyCooling 建单号当前 video_poll 冷却中（顺延重查的原因）。
	Polls        int  `json:"polls,omitempty"`
	RateLimited  int  `json:"rate_limited,omitempty"`
	LastPollAgoS int  `json:"last_poll_ago_s,omitempty"` // omitempty 会吞 0，前端用 >=0 判
	KeyCooling   bool `json:"key_cooling,omitempty"`
}

type pendingVideo struct {
	KeyID        string
	Model        string
	ReqSeconds   int
	InputSeconds int
	Tier         string
	At           time.Time
}

// pendingStale 是恢复时的过期判据：上游视频几分钟就完，超过 6 小时还没回查
// 一律当成客户端已经弃单（或任务失败），不得永远挂在「在跑视频」上。
const pendingStale = 6 * time.Hour

// SetPollObservers 注入代轮询账目回调（0.2.41 可观测性，装配在 newApp）：
// pollMeta 按上游任务号读「已查次数/429 次数/距上次查询秒数」；
// keyCooling 读建单号当前是否 video_poll 冷却中。nil = 面板缺列（诚实降级）。
func (e *Engine) SetPollObservers(
	pollMeta func(taskID string) (polls, rateLimited, lastPollAgo int, ok bool),
	keyCooling func(keyID string) bool,
) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.pollMeta, e.keyCooling = pollMeta, keyCooling
}

// New 构造引擎。failCap<=0 用 100（FR-8.4）。
func New(p *PricingTable, failCap int) *Engine {
	if failCap <= 0 {
		failCap = 100
	}
	e := &Engine{
		pricing:     p,
		now:         time.Now,
		perKey:      map[string]*KeyCount{},
		byEndpoint:  map[string]dimRaw{},
		byModel:     map[string]dimRaw{},
		pending:     map[string]*pendingVideo{},
		settledDone: map[string]bool{},
		failCap:     failCap,
		days:        map[string]*DayStat{},
	}
	// day/total 一上来就把 map 建好：ByClass 这类后加字段如果留 nil，
	// 写入就 panic（New 之后没走 Restore 的引擎最容易踩）。
	e.day.init()
	e.total.init()
	return e
}

// SetClock 注入时钟（NFR-3.2 可测性）。
func (e *Engine) SetClock(f func() time.Time) {
	e.mu.Lock()
	e.now = f
	e.mu.Unlock()
}

// Pricing 暴露单价表给面板（显示来源与「限时免费」注记）。
func (e *Engine) Pricing() *PricingTable { return e.pricing }

func (e *Engine) keyLocked(id string) *KeyCount {
	k, ok := e.perKey[id]
	if !ok {
		k = &KeyCount{ByKind: map[string]int{}, ByClass: map[string]int{}}
		e.perKey[id] = k
	}
	if k.ByKind == nil {
		k.ByKind = map[string]int{}
	}
	if k.ByClass == nil {
		k.ByClass = map[string]int{}
	}
	if k.TodayByClass == nil {
		k.TodayByClass = map[string]int{}
	}
	if k.ClassOK == nil {
		k.ClassOK = map[string]int{}
	}
	if k.TodayClassOK == nil {
		k.TodayClassOK = map[string]int{}
	}
	return k
}

// dayStatLocked 取某天的账本行，顺带裁掉过期的天（FR-8.9）。
func (e *Engine) dayStatLocked(date string) *DayStat {
	if e.days == nil {
		e.days = map[string]*DayStat{}
	}
	d, ok := e.days[date]
	if !ok {
		d = &DayStat{Date: date}
		d.Accum.init()
		e.days[date] = d
		e.pruneDaysLocked(date)
	}
	return d
}

// pruneDaysLocked 只保留最近 HistDays 天（含 date 当天）。
// 按字符串比较日期即可：格式固定是 YYYY-MM-DD，字典序就是时间序。
func (e *Engine) pruneDaysLocked(date string) {
	t, err := time.Parse("2006-01-02", date)
	if err != nil {
		return
	}
	cut := t.AddDate(0, 0, -(HistDays - 1)).Format("2006-01-02")
	for d := range e.days {
		if d < cut {
			delete(e.days, d)
		}
	}
}

// rollDayLocked 跨日把「今日」口径归零，累计口径不动（FR-8.1 双口径）。
func (e *Engine) rollDayLocked(today string) {
	if e.today == today {
		return
	}
	// 把要结束的那一天固化下来。计费（秒数/金额/张数）是在跨日之前累进
	// e.day 的，所以这里是唯一能拿到「完整一天产出量」的时刻。
	if e.today != "" {
		if d, ok := e.days[e.today]; ok {
			d.Accum = cloneAcc(e.day)
		}
	}
	e.today = today
	for _, k := range e.perKey {
		k.Today, k.TodayOK, k.TodayPolls = 0, 0, 0
		k.TodayOut = Output{}
		k.TodayByClass = map[string]int{}
		k.TodayClassOK = map[string]int{}
	}
	e.day = Accum{}
	e.day.init()
	e.ring = [60]MinutePoint{}
	e.hours = [24]HourStat{}
	e.rev++
}

// Apply 记一次客户端请求。必须只在请求结束时调用一次（FR-3.9）。
func (e *Engine) Apply(r Row) {
	e.mu.Lock()
	defer e.mu.Unlock()

	if r.Note != "" {
		// 清洗放在入口而不是出口：任何生产者（proxy、冒烟脚本、以后的 v2 门面）
		// 忘了 SanitizeReason 都不会把 key 写进日志/状态文件。
		r.Note = SanitizeReason(r.Note)
	}
	ts := r.TS
	if ts.IsZero() {
		ts = e.now()
	}
	day := ts.Format("2006-01-02")
	e.rollDayLocked(day)
	ok := r.Status >= 200 && r.Status < 300 && r.Kind == classify.ErrNone

	// FR-8.16：轮询是一次「查询」不是一次「调用」，走完全独立的一条计数分支。
	isPoll := r.Class == ECVideoPoll

	// 按天账本：只数客户端请求（换掉的 key 不算，与 ① 同口径）
	ds := e.dayStatLocked(day)
	hs := &e.hours[ts.Hour()]
	hs.Hour = ts.Hour()
	if isPoll {
		// 小时账本与每分钟环形缓冲**不记轮询**：那两条曲线是看「真实工作量」的，
		// 混进每秒都在发的查询就变成轮询节奏图了。
		ds.Polls++
		e.day.Polls++
		e.total.Polls++
	} else {
		ds.Count++
		hs.Count++
		e.day.Count++
		e.total.Count++
		if ok {
			ds.Success++
			hs.Success++
			e.day.Success++
			e.total.Success++
		} else {
			ds.Fail++
			hs.Fail++
			e.day.Fail++
			e.total.Fail++
		}
	}

	// ① 最终服务的那把 key：计总数
	k := e.keyLocked(r.KeyID)
	if isPoll {
		k.Polls++
		if day == e.today {
			k.TodayPolls++
		}
	} else {
		k.Total++
		if day == e.today {
			k.Today++
		}
		k.MsTotal += r.Ms
		if ok {
			k.Success++
			k.TodayOK++
		} else {
			k.Fail++
			k.ByKind[bucket(r)]++
		}
	}
	if r.Class != "" {
		k.ByClass[string(r.Class)]++
		k.TodayByClass[string(r.Class)]++
		// FR-8.23：按类别的成功数。注意 ② 里被换掉的号只记 Fail 不进这里——
		// 「建单 N 次 · 成功 M」说的是这把号自己最终服务的调用。
		if ok {
			k.ClassOK[string(r.Class)]++
			if day == e.today {
				k.TodayClassOK[string(r.Class)]++
			}
		}
	}

	// ② 中途被换掉的 key：只进失败桶，不进总数
	//（否则一次换 key 的请求会被算成 N 次调用，面板「今日请求数」会虚高）
	for _, id := range r.RotationFrom {
		if id == "" || id == r.KeyID {
			continue
		}
		fk := e.keyLocked(id)
		fk.Fail++
		fk.ByKind[bucket(r)]++
	}

	// ③ 端点 / 模型维度（FR-8.2）。ByClass 是后来加的，旧 state.json 载入的
	// day/total 没有这个字段（init 只在 rollDay/Restore 时跑），这里兜底建图。
	if r.Class != "" {
		e.day.init()
		e.total.init()
		e.day.ByClass[string(r.Class)]++
		e.total.ByClass[string(r.Class)]++
	}
	if r.Endpoint != "" {
		d := e.byEndpoint[r.Endpoint]
		d.count++
		d.ms += r.Ms
		e.byEndpoint[r.Endpoint] = d
	}
	if r.Model != "" {
		d := e.byModel[r.Model]
		d.count++
		d.ms += r.Ms
		e.byModel[r.Model] = d
	}

	// ④ 每分钟环形缓冲（FR-8.3）：轮询不计（见 FR-8.16）
	if !isPoll {
		e.noteMinuteLocked(ts)
	}

	// ⑤ 失败日志（FR-8.4）
	if !ok {
		e.failLog = append([]FailEntry{{
			TS: ts, KeyID: r.KeyID, Endpoint: r.Endpoint, Status: r.Status,
			Kind: r.Kind.String(), Reason: reasonOf(r), Ms: r.Ms,
		}}, e.failLog...)
		if len(e.failLog) > e.failCap {
			e.failLog = e.failLog[:e.failCap]
		}
	}

	// ⑥ 产出量
	// 小时粒度靠「⑥ 前后的差值」归集：计费分散在建任务/出图/结算三处，
	// 逐个改动点去同步容易漏，取差值则天然覆盖全部路径。
	cost0, ret0, req0 := e.day.CostCNYMicro, e.day.RetSeconds, e.day.ReqSeconds
	img0 := accumImages(&e.day)
	if r.Images > 0 {
		e.chargeImagesLocked(&e.day, &e.total, k, r)
	}
	if r.Class == ECVideoCreate {
		e.addVideoRequestLocked(&e.day, &e.total, k, r)
		if ok && r.TaskID != "" {
			if _, dup := e.pending[r.TaskID]; !dup {
				e.pending[r.TaskID] = &pendingVideo{
					KeyID: r.KeyID, Model: r.Model, ReqSeconds: r.ReqSeconds,
					InputSeconds: r.InputSeconds, Tier: r.SizeTier, At: ts,
				}
				e.trimPendingLocked()
			}
		}
	}
	if r.Class == ECVideoPoll && ok && r.RetSeconds > 0 {
		tid := r.TaskID
		if tid == "" {
			tid = r.ReqID
		}
		e.settleVideoLocked(tid, r.RetSeconds, r.SizeTier, r.SecEstimated, k)
	}
	hs.CostCNYMicro += e.day.CostCNYMicro - cost0
	hs.RetSeconds += e.day.RetSeconds - ret0
	hs.ReqSeconds += e.day.ReqSeconds - req0
	hs.Images += accumImages(&e.day) - img0
	e.rev++
}

// addVideoRequestLocked 记请求口径秒数（此时还没金额，等结算）。
func (e *Engine) addVideoRequestLocked(day, total *Accum, k *KeyCount, r Row) {
	if r.ReqSeconds <= 0 {
		return
	}
	day.init()
	total.init()
	day.ReqSeconds += r.ReqSeconds
	total.ReqSeconds += r.ReqSeconds
	if r.InputSeconds > 0 {
		day.InputSeconds += r.InputSeconds
		total.InputSeconds += r.InputSeconds
	}
	if r.SecEstimated {
		day.Estimated++
		total.Estimated++
	}
	if r.SizeTier != "" {
		day.VideosByTier[r.SizeTier]++
		total.VideosByTier[r.SizeTier]++
	}
	if k != nil {
		k.Out.init()
		k.TodayOut.init()
		k.Out.ReqSeconds += r.ReqSeconds
		k.TodayOut.ReqSeconds += r.ReqSeconds
		if r.InputSeconds > 0 {
			k.Out.InputSeconds += r.InputSeconds
			k.TodayOut.InputSeconds += r.InputSeconds
		}
		if r.SecEstimated {
			k.Out.Estimated++
			k.TodayOut.Estimated++
		}
		if r.SizeTier != "" {
			k.Out.VideosByTier[r.SizeTier]++
			k.TodayOut.VideosByTier[r.SizeTier]++
		}
	}
}

// chargeImagesLocked 出图张数按档计（FR-8.7），并即时算钱（图片是同步接口，
// 不像视频要等两阶段）。
func (e *Engine) chargeImagesLocked(day, total *Accum, k *KeyCount, r Row) {
	day.init()
	total.init()
	tier := r.SizeTier
	if tier != "" {
		day.ImagesByTier[tier] += r.Images
		total.ImagesByTier[tier] += r.Images
	}
	// 标量与分档 map 同时写：面板三处（今日产出格 / 趋势图 / 逐号合计）读的是标量。
	day.Images += r.Images
	total.Images += r.Images
	if cny, ok := e.pricing.ImagePerThousand(tier); ok {
		micro := int64(math.Round(float64(r.Images) * cny / 1000 * 1e6))
		day.CostCNYMicro += micro
		total.CostCNYMicro += micro
	} else if tier != "" {
		// 单价表缺档：标估算，不许默默算出 ¥0（FR-8.5）
		day.Estimated++
		total.Estimated++
	}
	if r.InputImages > 0 {
		// 官方：第 4/6 张起有超额单价，先只记张数，单价未进配置表 ⇒ 标估算
		day.Estimated++
	}
	if k != nil {
		k.Out.init()
		k.TodayOut.init()
		if tier != "" {
			k.Out.ImagesByTier[tier] += r.Images
			k.TodayOut.ImagesByTier[tier] += r.Images
		}
		k.Out.Images += r.Images
		k.TodayOut.Images += r.Images
	}
}

// SettleVideo 在轮询到终态（status=="completed" 且顶层 url）时记返回秒并结算金额。
// taskID 未知（重启后、或从未建任务）时按「外来的已完成任务」入账，不丢数据。
func (e *Engine) SettleVideo(taskID string, retSeconds int, tier string) {
	e.mu.Lock()
	defer e.mu.Unlock()
	e.settleVideoLocked(taskID, retSeconds, tier, false, nil)
}

func (e *Engine) settleVideoLocked(taskID string, retSeconds int, tier string, estimated bool, k *KeyCount) {
	if retSeconds <= 0 {
		return
	}
	// FR-8.6 修订（v0.2.38）：结算幂等——同一任务的重复轮询（后台代查/缓存外直查）
	// 不得重复累加秒数。0.2.37 实测：后台代查每 500ms 一次，在跑任务的回显秒数
	// 被反复入账，704s 里绝大多数是同一单重复计算（用户实报「0.5 秒涨一次」）。
	if e.settledDone[taskID] {
		return
	}
	e.settledDone[taskID] = true
	p := e.pending[taskID]
	e.day.init()
	e.total.init()
	e.day.RetSeconds += retSeconds
	e.total.RetSeconds += retSeconds
	if estimated {
		e.day.Estimated++
		e.total.Estimated++
	}
	if p != nil {
		delete(e.pending, taskID)
		if p.Tier == "" && tier != "" {
			p.Tier = tier
		}
	}
	var model string
	var inputSec int
	if p != nil {
		model, inputSec = p.Model, p.InputSeconds
	}
	// 秒数归哪把号：任务是谁建的就归谁（p.KeyID）。轮询那次可能是别的号
	//（换号重试/重启后手滑查的），按轮询的 key 记会把产出量记错地方。
	ko := k
	if p != nil {
		if kk := e.perKey[p.KeyID]; kk != nil {
			ko = kk
		}
	}
	if ko != nil {
		ko.Out.init()
		ko.TodayOut.init()
		ko.Out.RetSeconds += retSeconds
		ko.TodayOut.RetSeconds += retSeconds
		if estimated {
			ko.Out.Estimated++
			ko.TodayOut.Estimated++
		}
	}
	per, ok := e.pricing.VideoPerSecond(model, tier)
	if !ok && p != nil {
		per, ok = e.pricing.VideoPerSecond(model, p.Tier)
	}
	if ok {
		// 官方计费公式：输出秒 × 档位单价 + 输入视频秒 × 同档单价
		micro := int64(math.Round((float64(retSeconds) + float64(max(inputSec, 0))) * per * 1e6))
		e.day.CostCNYMicro += micro
		e.total.CostCNYMicro += micro
	} else {
		e.day.Estimated++
		e.total.Estimated++
	}
	e.rev++
}

// PendingOf 报告一把 key 当前在跑的视频单数（FR-4.14 给 pool 选号用）。
func (e *Engine) PendingOf(id string) int {
	e.mu.Lock()
	defer e.mu.Unlock()
	n := 0
	for _, p := range e.pending {
		if p.KeyID == id {
			n++
		}
	}
	return n
}

// RollIfNewDay 墙钟驱动的日切（FR-8.25）：没有流量时也要翻页，否则昨天的账
// 被继续当今天展示。幂等。给 persistLoop 的 30s tick 用。
// 返回是否真的跨了日：调用方据此决定要不要立刻落盘（没跨日且没别的变更就不写）。
func (e *Engine) RollIfNewDay() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if t := e.now().Format("2006-01-02"); t != e.today {
		e.rollDayLocked(t)
		return true
	}
	return false
}

// DiscardPending 手动放弃一个在跑任务（FR-8.24）：从待结算表删除，**不记产出**——
// 结果已经取不回来（轮询路径断了），按估算秒数记账等于编造。返回是否真的删了。
func (e *Engine) DiscardPending(taskID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	if _, ok := e.pending[taskID]; !ok {
		return false
	}
	delete(e.pending, taskID)
	e.rev++
	return true
}

// trimPendingLocked 防 pending 无界增长（进程常驻数周）。上限 1000，
// 淘汰最旧的并标 estimated —— 宁可金额标估算，不可静默丢账。
func (e *Engine) trimPendingLocked() {
	if len(e.pending) <= 1000 {
		return
	}
	type kv struct {
		at time.Time
		id string
	}
	all := make([]kv, 0, len(e.pending))
	for id, p := range e.pending {
		all = append(all, kv{p.At, id})
	}
	sort.Slice(all, func(i, j int) bool { return all[i].at.Before(all[j].at) })
	for _, x := range all[:len(all)-1000] {
		delete(e.pending, x.id)
		e.day.Estimated++
		e.total.Estimated++
	}
}

func (e *Engine) noteMinuteLocked(ts time.Time) {
	m := ts.Unix() / 60
	// 环形槽位：按分钟取模，槽内 Minute 不等于当前分钟就重置（挤掉 61 分钟前的点）
	idx := int(m % 60)
	if e.ring[idx].Minute != m {
		e.ring[idx] = MinutePoint{Minute: m, Count: 1}
		return
	}
	e.ring[idx].Count++
}

// bucket 把失败归进 FR-8.1 的桶。用 Kind 而非状态码：402/403/401 是不同处置，
// 混成「4xx」就看不出该充值还是该换 key。
func bucket(r Row) string {
	if r.Kind != classify.ErrNone {
		return r.Kind.String()
	}
	if r.Status >= 500 {
		return "upstream_5xx"
	}
	if r.Status >= 400 {
		return "http_" + strconv.Itoa(r.Status)
	}
	return "other"
}

func reasonOf(r Row) string {
	out := ""
	if r.Kind != classify.ErrNone {
		out = r.Kind.String() + " http=" + strconv.Itoa(r.Status)
	} else {
		out = "http=" + strconv.Itoa(r.Status)
	}
	if r.Note != "" {
		out += " " + r.Note
	}
	return out
}

// secretRun 匹配可能出现的 key 形态（sk-/cpk- 开头连到空白为止），
// 防上游错误信息把 Authorization 回显进日志/面板。
var reSecretRun = regexp.MustCompile(`(?i)(sk|cpk)-[A-Za-z0-9_-]+`)

// reasonNoteCap 是失败原因的长度上限：面板一行能读完，状态文件不被刷爆。
const reasonNoteCap = 160

// SanitizeReason 清洗上游给的错误文本：去 key、压空白、截断。
// 错误原因里最有价值的是「size must be 720P」这类原话，所以这里截断而不改写。
func SanitizeReason(s string) string {
	s = reSecretRun.ReplaceAllString(s, "***/")
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > reasonNoteCap {
		r = r[:reasonNoteCap]
	}
	return string(r)
}

// ---- 读出 ----

// View 是面板/tooltip 读的快照（不含 key 明文，只有 id）。
type View struct {
	Today        string              `json:"today"`
	Day          Accum               `json:"day"`
	Total        Accum               `json:"total"`
	PerKey       map[string]KeyCount `json:"per_key"`
	ByEndpoint   map[string]Dim      `json:"by_endpoint"`
	ByModel      map[string]Dim      `json:"by_model"`
	PerMinute    []MinutePoint       `json:"per_minute"`
	FailLog      []FailEntry         `json:"fail_log"`
	PendingVideo int                 `json:"pending_video"`
	// PendingTasks 是在跑任务的明细（FR-8.24）：面板「在跑视频」卡列出每单
	// （id/建单号/请求秒数/建单时刻），并支持手动放弃。
	PendingTasks []PendingTaskView `json:"pending_tasks,omitempty"`
	// PendingByKey 把在跑视频按建单号拆开（FR-8.22）：面板「各 key 用量」行给
	// 正在跑视频的 key 一个醒目标记。与 PendingVideo 同源（同一个 e.pending，
	// 按 pendingVideo.KeyID 计数），各号之和恒等于总数，不另开口径。
	PendingByKey map[string]int `json:"pending_by_key,omitempty"`
	PricingSrc   string         `json:"pricing_source"`
	// PricingFree 为真 ⇒ 面板把「花费」说成「已白嫖」（挂牌价 × 官方现价 ¥0）
	PricingFree bool `json:"pricing_free"`
	// Daily 是按天账本，升序（老 → 新），最多 HistDays 天（FR-8.9）。
	Daily []DayStat `json:"daily"`
	// TodayHours 是今天按小时的账本（只含有数据的小时，FR-8.10）。
	TodayHours []HourStat `json:"today_hours"`
}

// backfillLegacyCountsLocked 补齐 v1.13 之前写下的 state.json。
//
// 背景：`Accum.count` 是 v1.13（0.2.2）才加的字段，更早的版本只在每个 key 上记
// `today` / `total`。于是升级后会出现「key 卡片说今天 32 次、趋势图说今天 2 次」——
// 同一个事实两个数，用户一眼就看出来（m05107）。
//
// 口径：**以每 key 计数之和为准**（它是老版本唯一的真相），差额补进今日/累计，
// 并挂到「加载时所在的小时」，让今天的曲线与卡片对得上。补过一次后
// `gap == 0`，重复加载不会二次累加。
func (e *Engine) backfillLegacyCountsLocked(perKey map[string]*KeyCount) {
	var todaySum, totalSum int
	for _, k := range perKey {
		if k == nil {
			continue
		}
		todaySum += k.Today
		totalSum += k.Total
	}
	if todaySum > e.day.Count {
		e.day.Count = todaySum
	}
	if totalSum > e.total.Count {
		e.total.Count = totalSum
	}
	// 不变式：今天的 Σ today_hours == day.count（趋势图与卡片必须是同一个数）。
	// 差额挂到加载时所在的小时 —— 精确时刻已经无从得知，只能记成「这一刻我们看到了它」。
	var hourSum int
	for i := range e.hours {
		hourSum += e.hours[i].Count
	}
	if gap := e.day.Count - hourSum; gap > 0 {
		now := e.now()
		h := &e.hours[now.Hour()]
		h.Hour = now.Hour()
		h.Count += gap
	}
}

// hoursLocked 输出今天按小时的账本（只含有数据的小时，升序）。
func (e *Engine) hoursLocked() []HourStat {
	out := make([]HourStat, 0, 24)
	for i := range e.hours {
		if e.hours[i].Count == 0 {
			continue
		}
		h := e.hours[i]
		h.Hour = i
		out = append(out, h)
	}
	return out
}

// dailyLocked 输出按天账本的深拷贝，日期升序。
//
// 今天那一行是「活的」：它的 Accum 还在被计费改写，而历史行的 Accum 只在
// 跨日时固化（见 rollDayLocked），所以这里要用 e.day 覆盖今天的产出量。
func (e *Engine) dailyLocked() []DayStat {
	dates := make([]string, 0, len(e.days))
	for d := range e.days {
		dates = append(dates, d)
	}
	sort.Strings(dates)
	out := make([]DayStat, 0, len(dates))
	for _, d := range dates {
		s := *e.days[d]
		s.Accum = cloneAcc(e.days[d].Accum)
		if d == e.today {
			// 今天这行一律以活账为准：按天行是逐次 Apply 累加的，而 e.day 会被对账
			// （backfillLegacyCountsLocked / reconcileLedgerLocked）改写，两者会分叉。
			s.Accum = cloneAcc(e.day)
		}
		out = append(out, s)
	}
	return out
}

// Snapshot 是只读视图（深拷贝，调用方可以慢慢序列化）。
// PerKey 是每把 key 的计数（面板 /keys 用）。
func (e *Engine) PerKey() map[string]KeyCount { return e.Snapshot().PerKey }

func (e *Engine) Snapshot() View {
	e.mu.Lock()
	defer e.mu.Unlock()
	// FR-8.25：墙钟驱动的日切。此前日切只挂在 Apply 上——零点后没有新请求，
	// 面板就一直把昨天的账当「今天」展示（用户 11-01 实报「过了一天页面没刷新」）。
	// 幂等：日期没变就是空操作；这不是 FR-8.18 禁的对账，是墙钟翻页。
	if t := e.now().Format("2006-01-02"); t != e.today {
		e.rollDayLocked(t)
	}
	v := View{
		Today: e.today, Day: cloneAcc(e.day), Total: cloneAcc(e.total),
		PerKey: map[string]KeyCount{}, ByEndpoint: map[string]Dim{}, ByModel: map[string]Dim{},
		FailLog:      append([]FailEntry(nil), e.failLog...),
		PendingVideo: len(e.pending),
		PricingSrc:   e.pricing.Source(),
		PricingFree:  e.pricing.Free,
		Daily:        e.dailyLocked(),
		TodayHours:   e.hoursLocked(),
	}
	// FR-8.22：在跑视频按建单号拆分。KeyID 为空的行（历史数据）不进 map，
	// 所以 Σ PendingByKey 可能小于 PendingVideo——这是诚实缺角，不是丢数。
	// 0.2.41：每单并入 poller 的轮询账目（查了几次/限流几次/上次查询多久前）
	// 与建单号 video_poll 冷却态——「程序在干嘛」在面板上直接可读，不用翻日志。
	if len(e.pending) > 0 {
		v.PendingByKey = make(map[string]int, 4)
		v.PendingTasks = make([]PendingTaskView, 0, len(e.pending))
		for tid, p := range e.pending {
			if p.KeyID != "" {
				v.PendingByKey[p.KeyID]++
			}
			pt := PendingTaskView{
				TaskID: tid, KeyID: p.KeyID, Model: p.Model, ReqSeconds: p.ReqSeconds,
				At: p.At.Format(time.RFC3339),
			}
			if e.pollMeta != nil {
				if polls, rl, ago, ok := e.pollMeta(tid); ok {
					pt.Polls, pt.RateLimited, pt.LastPollAgoS = polls, rl, ago
				}
			}
			if e.keyCooling != nil && p.KeyID != "" {
				pt.KeyCooling = e.keyCooling(p.KeyID)
			}
			v.PendingTasks = append(v.PendingTasks, pt)
		}
	}
	for name, d := range e.byEndpoint {
		v.ByEndpoint[name] = d.dim()
	}
	for name, d := range e.byModel {
		v.ByModel[name] = d.dim()
	}
	for i, p := range e.ring {
		if p.Count > 0 {
			v.PerMinute = append(v.PerMinute, e.ring[i])
		}
	}
	sort.Slice(v.PerMinute, func(a, b int) bool { return v.PerMinute[a].Minute < v.PerMinute[b].Minute })
	for id, k := range e.perKey {
		cp := *k
		cp.ByKind = map[string]int{}
		for s, n := range k.ByKind {
			cp.ByKind[s] = n
		}
		cp.ByClass = map[string]int{}
		for s, n := range k.ByClass {
			cp.ByClass[s] = n
		}
		cp.TodayByClass = map[string]int{}
		for s, n := range k.TodayByClass {
			cp.TodayByClass[s] = n
		}
		if len(k.ClassOK) > 0 {
			cp.ClassOK = map[string]int{}
			for s, n := range k.ClassOK {
				cp.ClassOK[s] = n
			}
		}
		if len(k.TodayClassOK) > 0 {
			cp.TodayClassOK = map[string]int{}
			for s, n := range k.TodayClassOK {
				cp.TodayClassOK[s] = n
			}
		}
		cp.Out = cloneOutput(k.Out)
		cp.TodayOut = cloneOutput(k.TodayOut)
		v.PerKey[id] = cp
	}
	return v
}

func (d dimRaw) dim() Dim {
	if d.count == 0 {
		return Dim{}
	}
	return Dim{Count: d.count, AvgMs: d.ms / int64(d.count)}
}

// HourStat 是「今天按小时」的账本行（FR-8.10）。
//
// 只留今天：小时粒度的用途是「今天什么时候忙」，跨日就归零；
// 昨日及更早看 DayStat 的日粒度就够了（用户 m04826：昨天不需要）。
type HourStat struct {
	Hour         int   `json:"hour"`
	Count        int   `json:"count"`
	Success      int   `json:"success"`
	Fail         int   `json:"fail"`
	ReqSeconds   int   `json:"req_seconds,omitempty"`
	RetSeconds   int   `json:"ret_seconds,omitempty"`
	Images       int   `json:"images,omitempty"` // FR-8.17：该小时出图张数（趋势图要用）
	CostCNYMicro int64 `json:"cost_cny_micro,omitempty"`
}

// accumImages 数一个账本里出图总张数（分档 map 求和）。只给小时差值用。
func accumImages(a *Accum) int {
	if a == nil {
		return 0
	}
	n := 0
	for _, v := range a.ImagesByTier {
		n += v
	}
	return n
}

// HistDays 是按天账本保留的天数（FR-8.9）。30 天够看趋势；再多只会让
// state.json 无限长大，而面板最多也只给 30 天。
const HistDays = 30

// DayStat 是「按天」账本的一行（FR-8.9）。
//
// 写入点分两类：Count/Success/Fail/Polls 在 Apply 里实时加（ds.X++ 经字段提升落到内嵌
// Accum，就是同一个字段，不再是两份）；秒数/张数/金额在跨日那一刻由 rollDayLocked 从
// `day` 整体固化 —— 计费发生在 chargeImagesLocked / addVideoRequestLocked /
// settleVideoLocked 三个地方，在每个计费点都同步一遍按天账本既啰嗦又容易漏。
//
// v1.24 之前这里另写了一份 Count/Success/Fail，与内嵌 Accum 的 count 构成 JSON 影子
// （外层赢）⇒ 两本账各长各的，跨日固化只覆盖 Accum，那份影子字段永远停在旧口径。
// 现在只有 Accum 一份数，跨日固化 = 整行覆盖，面板与 state.json 同源。
type DayStat struct {
	Date  string `json:"date"`
	Accum        // 扁平展开：count / success / fail / polls / req_seconds / images …
}

func cloneAcc(a Accum) Accum {
	out := a
	out.ImagesByTier = map[string]int{}
	out.VideosByTier = map[string]int{}
	out.ByClass = map[string]int{}
	for t, n := range a.ByClass {
		out.ByClass[t] = n
	}
	for t, n := range a.ImagesByTier {
		out.ImagesByTier[t] = n
	}
	for t, n := range a.VideosByTier {
		out.VideosByTier[t] = n
	}
	return out
}

// TodayCost 给托盘 tooltip 与概览用（「今日 X 秒 · 估算 ¥Y」，FR-8.6⑤）。
func (e *Engine) TodayCost() (seconds int, cnyMicro int64, estimated bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	// 「估算」有两种来源：① 只有请求秒没有返回秒；② 单价缺档被标 estimated。
	// 两者都必须传给面板 —— 显示成精确值会误导（FR-8.5）。
	sec := e.day.RetSeconds
	if sec == 0 {
		sec = e.day.ReqSeconds
	}
	return sec, e.day.CostCNYMicro, e.day.RetSeconds == 0 || e.day.Estimated > 0
}

// HealthyToday 等面板要「今日 X 次」时用它，避免前端自己算重复口径。
// TodayPolls/TodayCount 的「从 per_key 累加」是 FR-8.18 修掉的错口径：实测日账本记了
// 887 次轮询而 Σ 逐号只有 602 —— 轮询打在被注释停用的 key 上时，日账本照加，逐号那份
// 因为号不在池里就没记。**唯一权威只能是日账本**（= 本代理实际转发过多少次），逐号是
// 分解项，天生可能小于总数；拿分解项之和冒充总数，等于让同屏两个格子互相打脸。
func (e *Engine) TodayPolls() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.day.Polls
}

// migratePollLedgerLocked 是一次性口径校正（FR-8.16）。旧版本把轮询计进了
// Count/Total/Today，而 ByClass 从 0.2.10 起就单独记了 video_poll ⇒ 能把那部分
// 挪出来。**判据是 Polls==0**，所以天然幂等（第二次跑不动）。
// 挪不掉的（0.2.10 之前的历史）如实认了：成功率分母里仍混着少量轮询，
// SRS FR-8.16 的「旧数据说明」写死了这条，不假装数字是纯净的。
func (e *Engine) migratePollLedgerLocked() {
	shift := func(a *Accum) {
		a.init()
		n := a.ByClass[string(ECVideoPoll)]
		if n <= 0 || a.Polls > 0 {
			return
		}
		a.Polls = n
		if a.Count >= n {
			a.Count -= n
		} else {
			a.Count = 0
		}
	}
	shift(&e.day)
	shift(&e.total)
	for _, d := range e.days {
		if d == nil {
			continue
		}
		// v1.24 拆掉影子字段后 d.Count 就是 d.Accum.Count，写哪个都一样。
		d.Accum.init()
		n := d.Accum.ByClass[string(ECVideoPoll)]
		if n <= 0 || d.Accum.Polls > 0 {
			continue
		}
		d.Accum.Polls = n
		if d.Count >= n {
			d.Count -= n
		} else {
			d.Count = 0
		}
	}
	for _, k := range e.perKey {
		if k.ByClass == nil {
			k.ByClass = map[string]int{}
		}
		n := k.ByClass[string(ECVideoPoll)]
		if n <= 0 || k.Polls > 0 {
			continue
		}
		k.Polls = n
		if k.Total >= n {
			k.Total -= n
		} else {
			k.Total = 0
		}
		tn := k.TodayByClass[string(ECVideoPoll)]
		if tn > 0 {
			k.TodayPolls = tn
			if k.Today >= tn {
				k.Today -= tn
			} else {
				k.Today = 0
			}
		}
	}
}

func (e *Engine) TodayCount() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.day.Count
}

// Revision 返回账本版本号（见 Engine.rev）。落盘循环比对它决定要不要写盘。
func (e *Engine) Revision() uint64 {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.rev
}

// reconcileLedgerLocked 是加载后的**账本对账**（FR-8.18）。放在 migratePollLedgerLocked
// 与 backfillLegacyCountsLocked 之后跑 —— 前两个是「旧口径搬到新口径」的一次性迁移，
// 对账是「搬完之后互相矛盾的数按不变式拉平」，顺序反了就会拿迁移前的脏数去拉平。
//
// 三条不变式，都是实测踩出来的（state.json 里同时存在过这四组矛盾）：
//
//	① 派生张数 = Σ 分档 map。曾经 day.images 缺席而 images_by_tier 合计 251 ⇒
//	   卡片显示「今日 0 张」，而同屏逐号合计 251 张。
//	② 累计 ≥ 今日。实测 total.count=824 < day.count=956 —— 累计比今日还小。
//	③ 逐号 today ≤ total、today_success ≤ success、today_polls ≤ polls、
//	   TodayOut ≤ Out（含分档 map 逐键）。实测 7e74c5fb today=328 > total=73。
//
// 拉平方向一律是「抬小的一方」，绝不削大的一方：数字变小意味着「我们知道了它错」，
// 而这里没有证据判断哪个对 —— 今日数来自活账，比累计数新，所以更可信。
// 全部拉平动作计数并返回，调用方写一行日志：账本被动过必须留下痕迹，
// 不能悄悄改数（同 FR-9.4「脱敏串即未改动」那条纪律的精神）。
func (e *Engine) reconcileLedgerLocked() int {
	fix := 0
	bump := func(a *Accum) {
		if n := accumImages(a); n != a.Images {
			a.Images = n
			fix++
		}
	}
	// ① 张数是派生量，一律按分档 map 覆写（含旧 state.json 里根本没这个键的情形）
	bump(&e.day)
	bump(&e.total)
	for _, d := range e.days {
		if d != nil {
			bump(&d.Accum)
		}
	}
	// ② 累计 ≥ 今日
	fix += clampGe(&e.total, &e.day)
	// ③ 逐号：今日 ≤ 累计，产出 ≤ 累计产出
	for _, k := range e.perKey {
		if k == nil {
			continue
		}
		if k.Today > k.Total {
			k.Total = k.Today
			fix++
		}
		if k.TodayOK > k.Success {
			k.Success = k.TodayOK
			fix++
		}
		if k.TodayPolls > k.Polls {
			k.Polls = k.TodayPolls
			fix++
		}
		fix += clampOutGe(&k.Out, &k.TodayOut)
		if o := outImages(&k.Out); o != k.Out.Images {
			k.Out.Images = o
			fix++
		}
		if o := outImages(&k.TodayOut); o != k.TodayOut.Images {
			k.TodayOut.Images = o
			fix++
		}
	}
	return fix
}

// clampGe 把「累计」抬到不小于「今日」的每个标量字段。
func clampGe(total, day *Accum) int {
	fix := 0
	cl := func(name string, dstd *int, v int) {
		if *dstd < v {
			*dstd = v
			fix++
		}
		_ = name
	}
	cl("count", &total.Count, day.Count)
	cl("success", &total.Success, day.Success)
	cl("fail", &total.Fail, day.Fail)
	cl("polls", &total.Polls, day.Polls)
	cl("req_seconds", &total.ReqSeconds, day.ReqSeconds)
	cl("ret_seconds", &total.RetSeconds, day.RetSeconds)
	cl("input_seconds", &total.InputSeconds, day.InputSeconds)
	cl("estimated", &total.Estimated, day.Estimated)
	cl("images", &total.Images, day.Images)
	if total.CostCNYMicro < day.CostCNYMicro {
		total.CostCNYMicro = day.CostCNYMicro
		fix++
	}
	// 分档 map 逐键抬（不整体覆盖：历史里有些档位只有累计有值）
	fix += clampMap(&total.ImagesByTier, day.ImagesByTier)
	fix += clampMap(&total.VideosByTier, day.VideosByTier)
	fix += clampClass(&total.ByClass, day.ByClass)
	return fix
}

// clampOutGe 是 clampGe 的产出量版（按 key 用）。
func clampOutGe(out, today *Output) int {
	fix := 0
	cl := func(dstd *int, v int) {
		if *dstd < v {
			*dstd = v
			fix++
		}
	}
	cl(&out.ReqSeconds, today.ReqSeconds)
	cl(&out.RetSeconds, today.RetSeconds)
	cl(&out.InputSeconds, today.InputSeconds)
	cl(&out.Estimated, today.Estimated)
	cl(&out.Images, today.Images)
	fix += clampMap(&out.ImagesByTier, today.ImagesByTier)
	fix += clampMap(&out.VideosByTier, today.VideosByTier)
	return fix
}

func clampMap(dst *map[string]int, src map[string]int) int {
	fix := 0
	for t, v := range src {
		if v <= 0 {
			continue
		}
		if *dst == nil {
			*dst = map[string]int{}
		}
		if (*dst)[t] < v {
			(*dst)[t] = v
			fix++
		}
	}
	return fix
}

// clampClass 同 clampMap，但 by_class 的轮询键不参与 —— 轮询在 0.2.16 前后是两套
// 口径（旧口径混在 count 里），拿它去抬累计会把刚扣掉的轮询又加回来。
func clampClass(dst *map[string]int, src map[string]int) int {
	fix := 0
	for t, v := range src {
		if t == string(ECVideoPoll) {
			continue
		}
		if v <= 0 {
			continue
		}
		if *dst == nil {
			*dst = map[string]int{}
		}
		if (*dst)[t] < v {
			(*dst)[t] = v
			fix++
		}
	}
	return fix
}

// outImages 是 Output 的分档张数之和（与 accumImages 同作用，对象不同）。
func outImages(o *Output) int {
	if o == nil {
		return 0
	}
	n := 0
	for _, v := range o.ImagesByTier {
		n += v
	}
	return n
}

// ---- 落盘（FR-8.6/8.7 要求秒数与张数进 state.json；schema 只增，C-10）----

type persisted struct {
	PerKey  map[string]*KeyCount  `json:"per_key"`
	Day     Accum                 `json:"day"`
	Total   Accum                 `json:"total"`
	Today   string                `json:"today"`
	ByEp    map[string]dimPersist `json:"by_endpoint"`
	ByModel map[string]dimPersist `json:"by_model"`
	Fails   []FailEntry           `json:"fail_log"`
	Days    map[string]*DayStat   `json:"days,omitempty"`
	Hours   []HourStat            `json:"today_hours,omitempty"`
	// Pending 是待结算视频（FR-8.15）：不落盘的话重启后「在跑视频」归零，面板就谎报了
	// —— 而本项目现在天天用「重启服务」换版本。旧 state.json 没这个键 ⇒ 视为零值（C-10）。
	Pending map[string]*pendingVideo `json:"pending,omitempty"`
}

type dimPersist struct {
	Count int   `json:"count"`
	Ms    int64 `json:"ms"`
}

// Marshal 导出账本（不含 key 明文）。
func (e *Engine) Marshal() ([]byte, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	p := persisted{
		PerKey: map[string]*KeyCount{}, Day: e.day, Total: e.total,
		Today: e.today, Fails: e.failLog, Days: e.days, Hours: e.hoursLocked(),
		ByEp: map[string]dimPersist{}, ByModel: map[string]dimPersist{},
		Pending: map[string]*pendingVideo{},
	}
	for id, k := range e.perKey {
		p.PerKey[id] = k
	}
	// taskID → 待结算项。只带算秒数需要的字段，不拓 key 明文。
	for tid, pv := range e.pending {
		if pv != nil {
			p.Pending[tid] = pv
		}
	}
	for name, d := range e.byEndpoint {
		p.ByEp[name] = dimPersist{d.count, d.ms}
	}
	for name, d := range e.byModel {
		p.ByModel[name] = dimPersist{d.count, d.ms}
	}
	return json.Marshal(p)
}

// Unmarshal 回填账本。缺字段（旧版 state.json）视为零值，不得报错（C-10）。
func (e *Engine) Unmarshal(b []byte) error {
	if len(b) == 0 {
		return nil
	}
	var p persisted
	if err := json.Unmarshal(b, &p); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	now := e.now()
	for id, k := range p.PerKey {
		if k.ByKind == nil {
			k.ByKind = map[string]int{}
		}
		if k.ByClass == nil {
			k.ByClass = map[string]int{}
		}
		e.perKey[id] = k
	}
	e.day, e.total = p.Day, p.Total
	e.day.init()
	e.total.init()
	if p.Today != "" {
		e.today = p.Today
	}
	if e.days == nil {
		e.days = map[string]*DayStat{}
	}
	for d, st := range p.Days {
		if st == nil {
			continue
		}
		st.Accum.init()
		e.days[d] = st
	}
	for _, h := range p.Hours {
		if h.Hour < 0 || h.Hour > 23 {
			continue
		}
		e.hours[h.Hour] = h
	}
	for name, d := range p.ByEp {
		e.byEndpoint[name] = dimRaw{d.Count, d.Ms}
	}
	for name, d := range p.ByModel {
		e.byModel[name] = dimRaw{d.Count, d.Ms}
	}
	if e.pending == nil {
		e.pending = map[string]*pendingVideo{}
	}
	for tid, pv := range p.Pending {
		if pv == nil || tid == "" {
			continue
		}
		if !pv.At.IsZero() && now.Sub(pv.At) > pendingStale {
			continue
		}
		e.pending[tid] = pv
	}
	if p.Fails != nil {
		e.failLog = p.Fails
	}
	// 先做轮询口径校正（FR-8.16），再做 legacy 对账 —— 对账读的是 per_key 的
	// Today/Total，校正先把轮询从里面挪走，否则会把轮询又当调用补回小时账本。
	e.migratePollLedgerLocked()
	// 必须放在最后：对账要往小时账本里补差额，而小时账本上面刚从 p.Hours 恢复完。
	e.backfillLegacyCountsLocked(p.PerKey)
	e.reconcileLedgerLocked()
	e.rev++ // 载入后的对账可能改过数：让落盘循环把拉平后的账本写回一次
	return nil
}
