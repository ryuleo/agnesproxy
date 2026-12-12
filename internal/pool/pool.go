// Package pool 是 key 的健康状态机与选池逻辑。
//
// 两条硬约束直接来自 SRS：
//   - C-7：**所有选 key 入口必须过同一个健康判据**（参考实现曾因粘性路由直调
//     AuthByUID 绕过 healthy()，导致失效账号被永久粘住、每请求白打一次必 401 的上游）；
//   - C-8：**单 key 池不施加任何账号级惩罚**（无可轮换对象，惩罚只会把自己锁死），
//     改为透传上游状态码 + Retry-After（FR-3.3）。
package pool

import (
	"agnesproxy/internal/classify"
	"strings"
	"sync"
	"time"
)

// State 是 key 的状态。dead 与 disabled 语义不同，不可合并（SRS §2 术语、FR-6.1
// 「手动禁用」与「自动标死」分列 unavailable_reason）。
type State string

const (
	StateOK       State = "ok"
	StateCooldown State = "cooldown"
	StateDead     State = "dead"     // 自动：401 等，需探活恢复（FR-6.6）
	StateDisabled State = "disabled" // 手动：面板禁用，只能手动解禁
)

// Endpoint 是端点类（FR-3.11 的冷却维度之一）。
type Endpoint string

const (
	EPChat        Endpoint = "chat"
	EPImages      Endpoint = "images"
	EPVideoCreate Endpoint = "video_create"
	EPVideoPoll   Endpoint = "video_poll"
	EPOther       Endpoint = "other"
)

// Config 是冷却参数。默认值来自 SRS FR-3.11 / FR-4.12 / 设计方案 §11。
type Config struct {
	Soft      time.Duration // 429 → (key,endpoint)，默认 60s
	Hard      time.Duration // 402 → key，默认 5h（对齐 Agent Plan 5 小时窗口，D-14）
	Model     time.Duration // 403/尺寸 500 → (key,model)，默认 60s
	Threshold int           // 连续同类错误升档阈值，默认 3
	// CreateRest 是视频建单成功后的端点级歇息时长（FR-3.18，默认 30s）。
	// 0 = 关闭（不歇）。动机：连发场景同一把号 10s 内连建 4 单，第 5 单撞
	// 上游 RPM（rate limited (RPM)）或队列满（video_queue_full）——成功建单
	// 本身就该占用这把号「短时间不再建下一单」的窗口，下一个建单请求顺位
	// 到下一把号（负载均衡 FR-4.14 的静态版，不依赖在跑计数）。
	CreateRest time.Duration
	// Event 是池事件日志出口（FR-12.4）：惩罚/恢复写一行进运行日志。nil = 不记。
	Event func(format string, args ...any)
	// BusyOf 报告一把 key 当前有多少视频任务在跑（FR-4.14）。nil = 不做负载均衡。
	BusyOf func(id string) int
	// StationModels 回答「这个模型在 key 所在站的上游清单里吗」（FR-15.8）。
	// known=false ⇒ 该站还没有清单（没取过/取失败）⇒ 必须放行，不能因为
	// 面板没点刷新就把全池判死。allowed=false 且 known=true ⇒ 该站确实没有
	// 这个模型，选号时跳过这把 key（配置事实，不是故障：不冷却、不写 Reason）。
	StationModels func(host, model string) (allowed, known bool)
}

// eventLog 是池事件出口（FR-12.4）：冷却/恢复写一行进运行日志，排障不再靠考古。
func (p *Pool) eventLog(format string, args ...any) {
	if p.cfg.Event != nil {
		p.cfg.Event(format, args...)
	}
}

// DefaultConfig 返回 SRS 口径的默认参数。
func DefaultConfig() Config {
	return Config{Soft: 60 * time.Second, Hard: 5 * time.Hour, Model: 60 * time.Second, Threshold: 3,
		CreateRest: 30 * time.Second}
}

// Key 是一把参与调度的 key（明文由 keys.Pool 提供，这里只放 ID 与状态）。
type Key struct {
	ID   string
	Host string
	Paid bool

	State     State
	Until     time.Time // StateCooldown 的到期时刻
	Reason    string
	DeadAt    time.Time // 首次标死时刻，探活锚点（FR-6.6：不用「最后使用时间」，否则冷却永不过）
	ErrCount  int
	LastError string
	LastUsed  time.Time

	// 探活退避（FR-6.6）：窗口从 DeadAt 起算，每探一次失败翻一倍，封顶 max。
	ProbeCount int
	LastProbe  time.Time

	EndpointCooling map[Endpoint]time.Time // 到期时刻
	ModelCooling    map[string]time.Time   // (key,model) 维度，403 / 尺寸 500

	// Filter 是这把 key 的调用过滤（FR-3.16）。挂在 Key 上而不是 Pool 上：
	// 判据在 healthyLocked，随 Key 走锁序最短。键 = k.ID（见 filter.go）。
	// nil = 没配置（绝大多数 key 的常态，选号零开销）。
	Filter map[string]Filter
	// Schedule 是这把 key 的时段禁用（FR-3.17）。与 Filter 同款：挂在 Key 上、
	// 键 = k.ID（见 schedule.go）、nil = 没配置。判据是现算的时间窗，
	// 窗口外零开销（inWindow 首行就返回 false）。
	Schedule map[string]Schedule
}

// setFilter / clearFilter（调用方持锁）：过滤条目只挂在 Filter[k.ID] 一处。
func (k *Key) setFilter(f Filter) {
	if k.Filter == nil {
		k.Filter = map[string]Filter{}
	}
	k.Filter[k.ID] = f
}

func (k *Key) clearFilter() {
	k.Filter = nil
}

func (k *Key) after(now time.Time) bool {
	return now.Before(k.Until)
}

// Pool 是并发安全的 key 池。所有读改写都在 mu 内，计数竞态由 go test -race 兜（NFR-3.1）。
type Pool struct {
	mu   sync.RWMutex
	cfg  Config
	keys map[string]*Key
	// order 是 key.txt 里的先后顺序，也是每套列表的初始顺序（FR-3.12/3.13）：
	// 从前往后扫，第一个健康的就用；它被限流/冷却了才轮到下一个。
	// （旧口径是「付费优先 + 最久未用」的自动排序，改由用户自己排。）
	order []string
	// orders 是用户按调用类型各排的一套顺序（FR-3.13）。
	// 缺席（或空）时该类直接跟随 order —— 没排过的类行为与旧版完全一致。
	orders map[Class][]string
	// scope 是 key.txt 里**全部** key 的 id（含停用的）。
	// 停用只是「暂时别用」，位置不能丢：复用时回到原来那一位。
	scope []string
	// single 标记池内只有一把 key ⇒ C-8 免罚
	single bool
	// now 便于测试注入
	now func() time.Time
}

// New 建池。ids 顺序 = 优先级（来自 key.txt 的行序），不再二次排序。
func New(cfg Config, ids []string, hostOf func(string) string, paidOf func(string) bool) *Pool {
	p := &Pool{cfg: cfg, keys: make(map[string]*Key, len(ids)),
		orders: make(map[Class][]string, len(Classes())), now: time.Now}
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if seen[id] {
			continue
		}
		seen[id] = true
		p.order = append(p.order, id)
		p.keys[id] = &Key{
			ID: id, Host: hostOf(id), Paid: paidOf(id),
			State:           StateOK,
			EndpointCooling: map[Endpoint]time.Time{},
			ModelCooling:    map[string]time.Time{},
		}
	}
	p.single = len(p.order) <= 1
	return p
}

// SetClock 注入时钟（仅测试用）。
func (p *Pool) SetClock(f func() time.Time) { p.mu.Lock(); p.now = f; p.mu.Unlock() }

// SetStateForTest 直改状态机位置（仅测试用）：模拟「标死后被用户停用」这类
// 组合态，探活测试用它验证 disabled 不归探活管（FR-6.1）。
func (p *Pool) SetStateForTest(id string, s State) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := p.keys[id]; k != nil {
		k.State = s
	}
}

// Cfg 返回当前冷却参数（面板展示用）。
func (p *Pool) Cfg() Config { p.mu.RLock(); defer p.mu.RUnlock(); return p.cfg }

// Size 返回池大小。
func (p *Pool) Size() int { p.mu.RLock(); defer p.mu.RUnlock(); return len(p.keys) }

// HasKey 回答「这把 id 在不在池里」：管理端 404 与 200 的分界。
// 只读，不走健康判据（C-7 管的是「能不能用」，不是「存不存在」）。
func (p *Pool) HasKey(id string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	_, ok := p.keys[id]
	return ok
}

// StateOf 返回当前状态；id 不存在给空串。
func (p *Pool) StateOf(id string) State {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if k, ok := p.keys[id]; ok {
		return k.State
	}
	return State("")
}

// Single 报告「池内是否只有一把 key」（C-8）。
func (p *Pool) Single() bool { p.mu.RLock(); defer p.mu.RUnlock(); return p.single }

// healthyLocked 是**唯一**健康判据（C-7）。调用方必须持锁。
// 判据包含：手动禁用、标死、整 key 冷却到期时刻、端点类冷却、模型级冷却、
// **调用过滤**（FR-3.16，第四维度：类别开关 + 模型黑名单，配置意图非故障）、
// **站点模型清单**（FR-15.8，第五维度：这把 key 所在的站没有这个模型 ⇒ 不路由过去）、
// **时段禁用**（FR-3.17，第六维度：现算时间窗 + 类别开关，窗口外零开销）。
// 任何选择路径（Pick / PickExcluding / PickByID / 亲和命中复核）都不得绕过它另写一套。
// 需要「不过滤」的合法豁免（已建单任务的轮询 / /v1/models / 探活）走 healthyIgnoringFilter。
func (p *Pool) healthyLocked(k *Key, now time.Time, ep Endpoint, model string) bool {
	if !healthyIgnoringFilter(k, now, ep, model) {
		return false
	}
	if f, ok := filterOfLocked(k); ok && f.blocks(ClassOf(ep), model) {
		return false
	}
	// FR-15.8：两站清单互不相通，模型不在本站清单里就不许打过去。
	// 清单未知（known=false）时放行——拿不到数据时不替上游做判断。
	if p.stationRejectsLocked(k, ep, model) {
		return false
	}
	// FR-3.17 时段禁用：与过滤同维度（类级、配置意图），但按 now 现算窗口。
	// 轮询旁路豁免走的是 healthyIgnoringFilter，天然不含这一判据——
	// 窗口开始前已建单的视频任务照样能查回结果（钱已花）。
	if s, ok := scheduleOfLocked(k); ok && s.blocks(now, ClassOf(ep)) {
		return false
	}
	return true
}

// stationRejectsLocked 是 FR-15.8 的判据本体（调用方持锁）。轮询旁路走
// healthyIgnoringFilter，天然不含它——已建单任务的查询必须能查回结果。
func (p *Pool) stationRejectsLocked(k *Key, ep Endpoint, model string) bool {
	if k == nil || model == "" || p.cfg.StationModels == nil {
		return false
	}
	if ep == EPVideoPoll {
		return false // 既成调用豁免（FR-3.16/15.8 同一口径）
	}
	allowed, known := p.cfg.StationModels(k.Host, model)
	return known && !allowed
}

// healthyIgnoringFilter 是健康判据里**不含过滤**的部分（FR-3.16 旁路豁免）。
// 三个合法调用方：① 已建单任务的视频轮询（钱已花，挡查询只会丢结果）；
// ② GET /v1/models 清单（账户级调用，也是面板黑名单的数据源）；③ 探活
// （预留语义，探活循环接线时必须走这里）。其余路径一律走 healthyLocked。
// 导出形态是 HealthyBypassFilter（含锁），本函数供 FilteredOutOf 复用（已在锁内）。
func healthyIgnoringFilter(k *Key, now time.Time, ep Endpoint, model string) bool {
	if k == nil {
		return false
	}
	switch k.State {
	case StateDisabled, StateDead:
		return false
	case StateCooldown:
		if now.Before(k.Until) {
			return false
		}
	}
	if until, ok := k.EndpointCooling[ep]; ok && now.Before(until) {
		return false
	}
	if model != "" {
		if until, ok := k.ModelCooling[model]; ok && now.Before(until) {
			return false
		}
	}
	return true
}

// HealthyBypassFilter 是旁路豁免的导出入口（FR-3.16）：语义 = healthyLocked
// 减去过滤维度。只许上面三类调用方用——多一个使用者，「严格排除」就漏一个洞。
func (p *Pool) HealthyBypassFilter(id string, ep Endpoint, model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return healthyIgnoringFilter(p.keys[id], p.now(), ep, model)
}

// PickByIDBypassFilter / PickExcludingBypassFilter 是旁路豁免的选号形态
// （FR-3.16）：只用于已建单任务的视频轮询（钱已花，挡查询只会丢结果）。
// 逻辑与 pick/PickByID 完全同构，唯一差别是判据换成 healthyIgnoringFilter——
// 特意复制而非参数化：两个入口的注释各自钉死「给谁用」，参数化会让豁免
// 变成一个可以随手传 true 的开关，C-7 的纪律就松了。
func (p *Pool) PickByIDBypassFilter(id string, ep Endpoint, model string) (*Key, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil || !healthyIgnoringFilter(k, p.now(), ep, model) {
		return nil, false
	}
	k.LastUsed = p.now()
	cp := *k
	return &cp, true
}

func (p *Pool) PickExcludingBypassFilter(ep Endpoint, model string, tried map[string]bool) *Key {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var cands []*Key
	for _, id := range p.orderForLocked(ClassOf(ep)) {
		k := p.keys[id]
		if k == nil {
			continue
		}
		if tried != nil && tried[k.ID] {
			continue
		}
		if !healthyIgnoringFilter(k, now, ep, model) {
			continue
		}
		cands = append(cands, k)
	}
	if len(cands) == 0 {
		return nil
	}
	cands[0].LastUsed = now
	cp := *cands[0]
	return &cp
}

// Healthy 是健康判据的导出入口（供 proxy 复核亲和命中的 key，FR-5.5）。
func (p *Pool) Healthy(id string, ep Endpoint, model string) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return p.healthyLocked(p.keys[id], p.now(), ep, model)
}

// Pick 选一把健康 key：付费优先（母本口径），组内最久未用优先（把冷却中的机会摊开）。
// 返回 nil 表示池空或全不可用（FR-3.8 由调用方透传上游原文/自产 502）。
func (p *Pool) Pick(ep Endpoint, model string) *Key { return p.pick(ep, model, nil) }

// PickExcluding 在轮换里排除已试过的 key（FR-3.7 上限=池大小由此保证收敛）。
func (p *Pool) PickExcluding(ep Endpoint, model string, tried map[string]bool) *Key {
	return p.pick(ep, model, tried)
}

// FilteredOutOf 统计某类别里「健康但被自己的过滤挡掉」的 key 数（FR-3.16）。
func (p *Pool) FilteredOutOf(c Class, model string) int {
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	now := p.now()
	for _, id := range p.orderForLocked(c) {
		k := p.keys[id]
		if k == nil || !healthyIgnoringFilter(k, now, EPChat, "") {
			continue // 不健康（冷却/标死/停用）的不算过滤账
		}
		if f, ok := filterOfLocked(k); ok && f.blocks(c, model) {
			n++
			continue
		}
		// FR-3.17：健康、未被过滤、但正落在自己的时段禁用窗口里 ⇒ 单独计账。
		// 502 文案把「永远禁」（过滤）与「这个时段禁」（时段）分列，用户一眼
		// 分得清哪笔账是配置意图、哪笔是时间窗口。
		if s, ok := scheduleOfLocked(k); ok && s.blocks(now, c) {
			n++
		}
	}
	return n
}

// StationRejectedOf 统计「健康、没被用户过滤/时段挡住，但那把 key 所在站的
// 模型清单里没有这个模型」的 key 数（FR-15.8）。与 FilteredOutOf 互斥：
// 两边都先跳过不健康与已计入过滤/时段的 key，加起来不会重复记账。
func (p *Pool) StationRejectedOf(c Class, model string) int {
	if model == "" || p.cfg.StationModels == nil {
		return 0
	}
	p.mu.RLock()
	defer p.mu.RUnlock()
	n := 0
	now := p.now()
	for _, id := range p.orderForLocked(c) {
		k := p.keys[id]
		if k == nil || !healthyIgnoringFilter(k, now, EPChat, "") {
			continue
		}
		if f, ok := filterOfLocked(k); ok && f.blocks(c, model) {
			continue
		}
		if s, ok := scheduleOfLocked(k); ok && s.blocks(now, c) {
			continue
		}
		if allowed, known := p.cfg.StationModels(k.Host, model); known && !allowed {
			n++
		}
	}
	return n
}

func (p *Pool) pick(ep Endpoint, model string, tried map[string]bool) *Key {
	p.mu.Lock()
	defer p.mu.Unlock()
	now := p.now()
	var cands []*Key
	for _, id := range p.orderForLocked(ClassOf(ep)) {
		k := p.keys[id]
		if k == nil {
			continue
		}
		if tried != nil && tried[k.ID] {
			continue
		}
		if !p.healthyLocked(k, now, ep, model) {
			continue
		}
		cands = append(cands, k)
	}
	if len(cands) == 0 {
		return nil
	}
	// FR-4.14（v0.2.27）：视频建单按「在跑最少」选号——一个号已有单在跑就先用
	// 下一个，全员等载后按配置顺序轮回（用户：轮回一圈之后才再请求他）。
	// 其余端点维持 FR-3.12：顺序即优先级，代用户决定反而不可预测。
	if ep == EPVideoCreate && p.cfg.BusyOf != nil && len(cands) > 1 {
		best, bestBusy := 0, p.cfg.BusyOf(cands[0].ID)
		for i := 1; i < len(cands); i++ {
			if b := p.cfg.BusyOf(cands[i].ID); b < bestBusy {
				best, bestBusy = i, b
			}
		}
		cands[best].LastUsed = now
		return cands[best]
	}
	// 按 key 行序取第一个健康的：上面的先用，限流才往下走（FR-3.12）。
	// 不再比较 paid/LastUsed —— 顺序是用户自己排的，代它决定反而不可预测。
	cands[0].LastUsed = now
	cp := *cands[0]
	return &cp
}

// PickByID 按 id 取（亲和路径唯一入口，FR-5.5）。**仍然过 healthyLocked** ——
// 这正是参考实现踩过的那颗雷。
func (p *Pool) PickByID(id string, ep Endpoint, model string) (*Key, bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return nil, false
	}
	if !p.healthyLocked(k, p.now(), ep, model) {
		return nil, false
	}
	k.LastUsed = p.now()
	cp := *k
	return &cp, true
}

// Penalize 施加惩罚。dim 由 classify.Kind.CooldownDim() 决定，调用方不要自己猜。
func (p *Pool) Penalize(id string, dim classify.Dim, d time.Duration, state State, reason string) {
	if p.noPenalty() { // C-8
		p.mu.Lock()
		if k := p.keys[id]; k != nil {
			k.LastError, k.Reason = reason, "单 key 池：不施加惩罚，仅透传"
		}
		p.mu.Unlock()
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	now := p.now()
	p.eventLog("惩罚 %s dim=%d 时长=%s state=%s 原因=%s", id, int(dim), d, string(state), reason)
	switch dim {
	case classify.DimNone:
		return
	case classify.DimKey:
		if state == StateDead {
			k.State = StateDead
			if k.DeadAt.IsZero() { // 锚点=首次标死时刻，重复标死不刷新（FR-6.2）
				k.DeadAt = now
			}
			k.Until = time.Time{}
		} else {
			k.State = StateCooldown
			k.Until = now.Add(d)
		}
	case classify.DimKeyEndpoint:
		if k.EndpointCooling == nil {
			k.EndpointCooling = map[Endpoint]time.Time{}
		}
		u := now.Add(d)
		if cur, ok := k.EndpointCooling[epOf(reason)]; !ok || cur.Before(u) {
			k.EndpointCooling[epOf(reason)] = u
		}
	case classify.DimKeyModel:
		if k.ModelCooling == nil {
			k.ModelCooling = map[string]time.Time{}
		}
		for _, m := range modelsOf(reason) {
			k.ModelCooling[m] = now.Add(d)
		}
	}
	k.Reason = reason
	// LastError **不由这里覆写**：它是 NoteError 用来判「同类错误连续计数」的键，
	// 必须保持 kindName。这里若写成 reason（带 "ep=images ..." 的长串），
	// 则 ApplyResult 里「先 Penalize 再 NoteError」的顺序会让 ErrCount 每次被重置成 1
	// ⇒ 阈值升档（FR-3.6）永远不生效，5xx 顺位冷却也一直停在软冷却档。
}

// NoteError 累计同类错误，达阈值升档（FR-3.6：单次 401 即标死；429 需 ErrThreshold 次转硬）。
// 返回是否触发升档。
func (p *Pool) NoteError(id string, kindName string, hard bool) bool {
	if p.noPenalty() {
		return false
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return false
	}
	if k.LastError != kindName {
		k.LastError, k.ErrCount = kindName, 1
	} else {
		k.ErrCount++
	}
	if hard {
		k.State, k.DeadAt = StateDead, orNow(k.DeadAt, p.now())
		k.Until = time.Time{}
		k.Reason = kindName
		return true
	}
	return k.ErrCount >= p.cfg.Threshold
}

// NoteSuccess 清零错误计数（FR-3.6），并把陈旧的原因一起抹掉。
//
// Reason 是「面板上那行红字」的唯一来源，可它以前**只写不清**：一次 images 的
// 429 之后，key 早就能用了，卡片上还挂着「rate limited (RPM)」，用户看到的是
// 「这把号还在错」—— 而真实信息在失败日志里（FR-9.5），不在这里。
// 只在「该 key 当前完全可用」时清：chat 成功不该把还没到期的 images 冷却说明抹掉。
func (p *Pool) NoteSuccess(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	k.ErrCount, k.LastError = 0, ""
	// 单 key 池的 Reason 是「不施加惩罚，仅透传」这句配置说明（C-8 留痕），不是错误，别清。
	if k.State == StateOK && !p.single && unavailableLocked(k, p.now()) == "" {
		k.Reason = ""
	}
}

// RestVideoCreate 视频建单成功后给该号 video_create 端点打一段歇息
// （FR-3.18）。与惩罚不同源：成功是好消息，不进 ErrCount、不写 Reason、
// 不进失败日志——只是「这个号刚建完一单，下一单先找别的号」。冷却语义
// 完全复用 EndpointCooling（healthyLocked 第三判据），到期自动恢复。
// cfg.CreateRest <= 0（含单 key 池 C-8）= 不歇。
func (p *Pool) RestVideoCreate(id string) {
	d := p.cfg.CreateRest
	if d <= 0 || p.single {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	if k.EndpointCooling == nil {
		k.EndpointCooling = map[Endpoint]time.Time{}
	}
	until := p.now().Add(d)
	// 重复歇息取「更晚」时刻：从歇息起点顺延而不是缩短（40s 场景：
	// 10s 再建一单 ⇒ 歇到 40s 而不是 30s）。
	if k.EndpointCooling[EPVideoCreate].Before(until) {
		k.EndpointCooling[EPVideoCreate] = until
		p.eventLog("建单歇息 %s dim=2 时长=%s（成功建单后让下一单顺位别的号，FR-3.18）", id, d)
	}
}

// ClearPenalty 解除整 key 维度冷却/标死（探活成功、手动解禁、单 key 池启动自愈）。
func (p *Pool) ClearPenalty(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return
	}
	if k.State == StateDisabled { // 手动禁用只能手动解（FR-6.1）
		return
	}
	// Reason 也清：解除惩罚之后还留着上次的原因，面板就又开始「报错」了（FR-9.15）。
	k.State, k.Until, k.ErrCount, k.LastError, k.DeadAt, k.Reason = StateOK, time.Time{}, 0, "", time.Time{}, ""
	k.ProbeCount, k.LastProbe = 0, time.Time{}
	k.EndpointCooling, k.ModelCooling = map[Endpoint]time.Time{}, map[string]time.Time{}
	p.eventLog("恢复 %s（手动/探活）", id)
}

// ClearPenaltyAll 自愈全部自动惩罚（保留手动禁用）：key.txt 重载后用（FR-2.7）。
func (p *Pool) ClearPenaltyAll() {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, k := range p.keys {
		if k.State == StateDisabled {
			continue
		}
		k.State, k.Until, k.ErrCount, k.LastError, k.DeadAt, k.Reason = StateOK, time.Time{}, 0, "", time.Time{}, ""
		k.ProbeCount, k.LastProbe = 0, time.Time{}
		k.EndpointCooling, k.ModelCooling = map[Endpoint]time.Time{}, map[string]time.Time{}
	}
}

// ClearEndpointCooling 只清端点类冷却（轮询 429 退避后用，FR-4.12）。
func (p *Pool) ClearEndpointCooling(id string, ep Endpoint) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := p.keys[id]; k != nil {
		delete(k.EndpointCooling, ep)
	}
}

// SetDisabled 手动禁用/解禁（FR-6.1）。
func (p *Pool) SetDisabled(id string, off bool, reason string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	k := p.keys[id]
	if k == nil {
		return false
	}
	if off {
		k.State, k.Until, k.Reason = StateDisabled, time.Time{}, reason
	} else if k.State == StateDisabled {
		k.State, k.ErrCount, k.DeadAt, k.LastError = StateOK, 0, time.Time{}, ""
		k.EndpointCooling, k.ModelCooling = map[Endpoint]time.Time{}, map[string]time.Time{}
	}
	return true
}

// NextFree 给出这把 key 在 c 类调用上「什么时候恢复」（用户 m06014：面板只写
// 「冷却中」不给时间，没法判断是等一分钟还是等五小时）。
//
// 口径：
//   - key 级冷却（402 额度、内容封禁）算进所有类别 —— 这把号全类都不能用；
//   - 端点类冷却只算与 c 同类的端点（视频冷却不该污染文本的恢复时间）；
//   - 模型级冷却不参与：它只冻某一个模型，这把号换个回答还能用，
//     给个「恢复时间」反而会误导成「整把号在冷却」。
//
// 返回 ok=false 表示当前没有生效中的冷却（含 dead：dead 的重试时刻由探活
// 退避决定，不在这里编一个假时间）。
func (p *Pool) NextFree(id string, c Class) (until time.Time, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	k := p.keys[id]
	if k == nil {
		return time.Time{}, false
	}
	now := p.now()
	if k.State == StateCooldown && now.Before(k.Until) {
		until = k.Until
	}
	for ep, u := range k.EndpointCooling {
		if ClassOf(ep) != c || !now.Before(u) {
			continue
		}
		if u.After(until) {
			until = u
		}
	}
	if until.IsZero() {
		return time.Time{}, false
	}
	return until, true
}

// CoolingOn 直接答「这把 key 的某端点类此刻是否冷却中」（0.2.41 可观测性：
// 面板「在跑视频」每单标注「建单号冷却中」，解释为什么它迟迟没被查询）。
func (p *Pool) CoolingOn(id string, ep Endpoint) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	k := p.keys[id]
	if k == nil {
		return false
	}
	now := p.now()
	if k.State == StateCooldown && now.Before(k.Until) {
		return true
	}
	if u, ok := k.EndpointCooling[ep]; ok && now.Before(u) {
		return true
	}
	return false
}

// recordOnly 是「不罚，只留痕」：面板要能回答「这把号为什么没被选中 / 上次错在哪」，
// 但惩罚表里不罚的 kind 绝不能顺手改状态。
func (p *Pool) recordOnly(id, reason, kindName string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if kk := p.keys[id]; kk != nil {
		kk.Reason, kk.LastError = reason, kindName
	}
}

// ProbeDue 判断 dead key 是否到探活窗口（FR-6.6）。
// **锚点是 DeadAt（首次标死时刻）**，不是「最后使用时间」—— 后者会让冷却永不过期
// （每次失败都把它推后）。窗口 = base 按 ProbeCount 指数放大，封顶 max。
func (p *Pool) ProbeDue(id string, base, max time.Duration) bool {
	p.mu.RLock()
	defer p.mu.RUnlock()
	k := p.keys[id]
	if k == nil || k.State != StateDead || k.DeadAt.IsZero() {
		return false
	}
	return !p.now().Before(probeDueLocked(k, base, max))
}

func probeDueLocked(k *Key, base, max time.Duration) time.Time {
	d := base
	for i := 0; i < k.ProbeCount && d < max; i++ {
		d *= 2
	}
	if d > max {
		d = max
	}
	return k.DeadAt.Add(d)
}

// MarkProbe 记一次探活尝试（无论成败都推后下次窗口，避免探活本身打爆 RPM）。
// 探活成功应调 ClearPenalty，它会一并归零 ProbeCount。
func (p *Pool) MarkProbe(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if k := p.keys[id]; k != nil {
		k.ProbeCount++
		k.LastProbe = p.now()
	}
}

// Snapshot 导出状态（/status 与 state.json 用；不含明文 key）。
type Snapshot struct {
	ID                string            `json:"id"`
	Host              string            `json:"host"`
	Paid              bool              `json:"paid"`
	State             State             `json:"state"`
	Until             time.Time         `json:"until,omitempty"`
	DeadAt            time.Time         `json:"dead_at,omitempty"`
	Reason            string            `json:"reason,omitempty"`
	ErrCount          int               `json:"err_count"`
	EndpointCooling   map[string]string `json:"endpoint_cooling,omitempty"`
	ModelCooling      map[string]string `json:"model_cooling,omitempty"`
	UnavailableReason string            `json:"unavailable_reason,omitempty"`

	// v1 之后新增字段（C-10：schema 只增不减，老文件缺字段=零值即「无探活信息」）
	ProbeCount int       `json:"probe_count,omitempty"`
	LastProbe  time.Time `json:"last_probe,omitempty"`
}

// List 返回全部 key 状态（按 id 稳定序）。
// SnapshotOf 取单把 key 的快照（面板 /keys 用）。找不到返回 false ——
// 调用方不该把「找不到」当成「健康」。
func (p *Pool) SnapshotOf(id string) (Snapshot, bool) {
	for _, s := range p.List() {
		if s.ID == id {
			return s, true
		}
	}
	return Snapshot{}, false
}

func (p *Pool) List() []Snapshot {
	p.mu.RLock()
	order := append([]string(nil), p.order...)
	p.mu.RUnlock()
	return p.listInOrder(order)
}

// listInOrder 按给定顺序输出快照（内部会自动加锁，不在持锁上下文中调用）。
func (p *Pool) listInOrder(order []string) []Snapshot {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Snapshot, 0, len(p.keys))
	for _, id := range order {
		k := p.keys[id]
		if k == nil {
			continue
		}
		s := Snapshot{ID: k.ID, Host: k.Host, Paid: k.Paid, State: k.State,
			Until: k.Until, DeadAt: k.DeadAt, Reason: k.Reason, ErrCount: k.ErrCount,
			ProbeCount: k.ProbeCount, LastProbe: k.LastProbe}
		// 一律计算，包括 State==OK 但某个端点类还在冷却的情况（FR-9.15）。
		s.UnavailableReason = unavailableLocked(k, p.now())
		if s.UnavailableReason == "" && !p.single {
			// 当前完全可用 ⇒ 不往外吐上次的原因，那行红字已经没有意义了（FR-9.15）。
			// 单 key 池例外：它那行「不施加惩罚，仅透传」是**配置说明**不是错误，
			// 只要池还是单 key 就一直成立（C-8 免罚不等于不留痕）。
			s.Reason = ""
		}
		if len(k.EndpointCooling) > 0 {
			s.EndpointCooling = map[string]string{}
			for e, t := range k.EndpointCooling {
				s.EndpointCooling[string(e)] = t.Format(time.RFC3339)
			}
		}
		if len(k.ModelCooling) > 0 {
			s.ModelCooling = map[string]string{}
			for m, t := range k.ModelCooling {
				s.ModelCooling[m] = t.Format(time.RFC3339)
			}
		}
		out = append(out, s)
	}
	// 不再按 ID 排序：列表顺序 = 优先级，面板照这个画上下移按钮。
	return out
}

// Load 从持久化状态回填（进程重启后恢复冷却，FR-6.5）。
// **只恢复 cooldown/dead**：disabled 由 key.txt + 面板标记决定，见 RestoreDisabled。
func (p *Pool) Load(snaps []Snapshot) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, s := range snaps {
		k := p.keys[s.ID]
		if k == nil {
			continue // key 列表里已删除 ⇒ 丢弃（FR-2.6：状态文件不是真源）
		}
		k.State, k.Reason, k.ErrCount = s.State, s.Reason, s.ErrCount
		k.Until, k.DeadAt = s.Until, s.DeadAt
		k.ProbeCount, k.LastProbe = s.ProbeCount, s.LastProbe
		if s.EndpointCooling != nil {
			k.EndpointCooling = map[Endpoint]time.Time{}
			for e, v := range s.EndpointCooling {
				if t, err := time.Parse(time.RFC3339, v); err == nil {
					k.EndpointCooling[Endpoint(e)] = t
				}
			}
		}
		if s.ModelCooling != nil {
			k.ModelCooling = map[string]time.Time{}
			for m, v := range s.ModelCooling {
				if t, err := time.Parse(time.RFC3339, v); err == nil {
					k.ModelCooling[m] = t
				}
			}
		}
	}
}

// Reload 按新的 id 集合重建池，并把仍然存在的 key 的状态搬过去。
//
// 为什么不是「新建池再让上层换指针」：proxy 与 admin 都长期持有 *Pool，
// 换指针要两处同步（FR-9.8 重载）；原地重建则调用方持有的指针始终有效。
// id = sha256(secret)[:16]，key 内容没改就 id 不变 ⇒ 冷却/标死/停用/探活进度都该续上
// （FR-6.3：id 不变则统计与状态不串号）。被删掉的 key 直接消失；新加的从 ok 起步。
func (p *Pool) Reload(ids []string, hostOf func(string) string, paidOf func(string) bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := make(map[string]*Key, len(ids))
	for _, id := range ids {
		if old := p.keys[id]; old != nil {
			// 拷贝状态，但 host/paid 用最新解析结果（用户可能改了网关）
			k := *old
			k.Host, k.Paid = hostOf(id), paidOf(id)
			if k.EndpointCooling == nil {
				k.EndpointCooling = map[Endpoint]time.Time{}
			}
			if k.ModelCooling == nil {
				k.ModelCooling = map[string]time.Time{}
			}
			if k.Filter != nil {
				// 过滤随 key 存活（FR-3.16）：旧 map 的键是旧 k.ID，换 id 时重挂。
				f := k.Filter[old.ID]
				k.Filter = nil
				if !f.empty() {
					k.setFilter(f)
				}
			}
			if k.Schedule != nil {
				// 时段随 key 存活（FR-3.17）：与过滤同款，换 id 时重挂。
				s := k.Schedule[old.ID]
				k.Schedule = nil
				if !s.empty() {
					k.setSchedule(s)
				}
			}
			next[id] = &k
			continue
		}
		next[id] = &Key{
			ID: id, Host: hostOf(id), Paid: paidOf(id),
			State:           StateOK,
			EndpointCooling: map[Endpoint]time.Time{},
			ModelCooling:    map[string]time.Time{},
		}
	}
	p.keys = next
	// 顺序：以传入的 ids 顺序为准 —— 那是 key.txt 的**行序**，也就是选号优先级（FR-3.12）。
	//
	// 这里一度写成「保留旧顺序、新增的接末尾」，想的是「用户排好的顺序不能因一次 reload 被打乱」。
	// 但顺序的唯一事实来源就是 key.txt：手改文件换顺序后 /reload 不生效，而面板（读文件）
	// 与实际选号（读内存）还会互相矛盾 —— 用户看到的和实际用的不是一回事，这比「顺序被打乱」糟得多。
	// 既然文件说了算，这里就该让文件说了算。重复 id 只算一次。
	var order []string
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		if _, ok := next[id]; ok && !seen[id] {
			seen[id] = true
			order = append(order, id)
		}
	}
	p.order = order
	p.single = len(order) <= 1
	// 三套自定义顺序也要跟着对账：留在池里的保持用户排的相对先后，
	// 新加的接在末尾（跟 key.txt 行序一致），删掉的直接消失（FR-3.13）。
	for c, list := range p.orders {
		p.orders[c] = reconcileOrder(list, p.baseLocked())
	}
}

// reconcileOrder 把 stored 里的存活 id 按原相对顺序留下，再将 base 里缺席的 id 接在末尾。
func reconcileOrder(stored, base []string) []string {
	live := make(map[string]bool, len(base))
	for _, id := range base {
		live[id] = true
	}
	seen := make(map[string]bool, len(base))
	out := make([]string, 0, len(base))
	for _, id := range stored {
		if live[id] && !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	for _, id := range base {
		if !seen[id] {
			seen[id] = true
			out = append(out, id)
		}
	}
	return out
}

// baseLocked 是「顺序的基准集合」：有全量 scope 就用它（含停用 key），
// 否则退回当前池的顺序（启动早期还没拿到全量时）。
func (p *Pool) baseLocked() []string {
	if len(p.scope) > 0 {
		return p.scope
	}
	return p.order
}

// SetScope 告知池「key.txt 里一共有哪些 id」（含停用、含当前不在池里的）。
// 目的是保住停用 key 的位置：停用 → 启用之间顺序不该被重排。
func (p *Pool) SetScope(ids []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	scope := make([]string, 0, len(p.order)+len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range p.order {
		if !seen[id] {
			seen[id] = true
			scope = append(scope, id)
		}
	}
	for _, id := range ids {
		if !seen[id] {
			seen[id] = true
			scope = append(scope, id)
		}
	}
	p.scope = scope
	for c, list := range p.orders {
		p.orders[c] = reconcileOrder(list, scope)
	}
}

// orderForLocked 返回某个类当前生效的顺序（调用方必须已持锁）。
func (p *Pool) orderForLocked(c Class) []string {
	if list := p.orders[c]; len(list) > 0 {
		return list
	}
	return p.order
}

// Order 返回某个类当前生效的完整 id 顺序（含不可用的 key）。
func (p *Pool) Order(c Class) []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	return append([]string(nil), p.orderForLocked(c)...)
}

// Orders 返回三套顺序的快照，供持久化与面板展示。
func (p *Pool) Orders() map[Class][]string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make(map[Class][]string, len(p.orders))
	for _, c := range Classes() {
		out[c] = append([]string(nil), p.orderForLocked(c)...)
	}
	return out
}

// SetOrders 整体替换三套顺序（启动时从 priority.json 读回、或面板排序后写入）。
// 未知 id 丢弃、重复 id 只算一次、缺席的 id 接末尾 —— 调用方不必自己净化。
func (p *Pool) SetOrders(m map[Class][]string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	next := make(map[Class][]string, len(Classes()))
	for _, c := range Classes() {
		if list, ok := m[c]; ok && len(list) > 0 {
			if r := reconcileOrder(list, p.baseLocked()); len(r) > 0 {
				next[c] = r
			}
		}
	}
	p.orders = next
}

// ListByClass 与 List 相同，但按某个类的优先级顺序输出（面板三个标签各读一套）。
func (p *Pool) ListByClass(c Class) []Snapshot {
	p.mu.RLock()
	order := append([]string(nil), p.orderForLocked(c)...)
	p.mu.RUnlock()
	return p.listInOrder(order)
}

func (p *Pool) noPenalty() bool { p.mu.RLock(); defer p.mu.RUnlock(); return p.single }

func unavailableLocked(k *Key, now time.Time) string {
	switch k.State {
	case StateDisabled:
		return "手动禁用"
	case StateDead:
		return "已标死（" + k.Reason + "，dead_at " + k.DeadAt.Format(time.RFC3339) + "）"
	case StateCooldown:
		if now.Before(k.Until) {
			return "冷却中，剩余 " + k.Until.Sub(now).Round(time.Second).String()
		}
	}
	for e, t := range k.EndpointCooling {
		if now.Before(t) {
			return "端点类 " + string(e) + " 冷却中"
		}
	}
	for m, t := range k.ModelCooling {
		if now.Before(t) {
			return "模型 " + m + " 冷却中"
		}
	}
	return ""
}

func orNow(z time.Time, now time.Time) time.Time {
	if z.IsZero() {
		return now
	}
	return z
}

// reason 里携带端点类/模型的小约定：Penalize(DimKeyEndpoint) 的 reason 允许带 "ep=<类>"，
// DimKeyModel 带 "model=<名>"。避免为一次惩罚再开一个参数位。
// EncodeReason 把冷却的维度上下文编进 reason 串（key_endpoint 用 "ep=<类>"、
// key_model 用 "model=<名>"）。Penalize 从串里反解（epOf/modelsOf），
// 所以调用方不该自己拼串 —— 拼错了不会报错，只会静默冻错维度。
func EncodeReason(reason string, ep Endpoint, models ...string) string {
	if ep != "" && ep != EPOther {
		reason += " ep=" + string(ep)
	}
	for _, m := range models {
		if m != "" {
			reason += " model=" + m
		}
	}
	return reason
}

// ValidEndpoint 校验端点名。冒烟接口最怕把 "image" 写成 "images" 还返回 200：
// 冻的是另一格，测试结论就假绿了。
func ValidEndpoint(s string) bool {
	switch Endpoint(s) {
	case EPChat, EPImages, EPVideoCreate, EPVideoPoll, EPOther:
		return true
	}
	return false
}

func epOf(reason string) Endpoint {
	if i := strings.Index(reason, "ep="); i >= 0 {
		v := reason[i+3:]
		if j := strings.Index(v, " "); j >= 0 {
			v = v[:j]
		}
		return Endpoint(v)
	}
	return EPOther
}

func modelsOf(reason string) []string {
	var out []string
	for _, f := range strings.Fields(reason) {
		if v, ok := strings.CutPrefix(f, "model="); ok && v != "" {
			out = append(out, v)
		}
	}
	if len(out) == 0 {
		out = append(out, "unknown")
	}
	return out
}

// ApplyResult 是 §4.4 惩罚映射表的唯一实现处 —— proxy 不得自己散着判。
// ep 用于 DimKeyEndpoint 落到哪个端点类；model 用于 DimKeyModel。
func (p *Pool) ApplyResult(id string, r classify.Result, ep Endpoint, model string) {
	k := r.Kind
	d := r.Duration
	if !r.HasDur {
		switch k {
		case classify.ErrRateLimit:
			d = p.cfg.Soft
		case classify.ErrQuota, classify.ErrContentBlocked:
			d = p.cfg.Hard
		case classify.ErrAuthScope, classify.ErrParam500:
			d = p.cfg.Model
		}
	}
	// 端点类通过 reason 携带（见 epOf），这里补上调用方传入的 ep
	reason := r.Reason
	switch k {
	case classify.ErrAuthInvalid:
		p.Penalize(id, classify.DimKey, 0, StateDead, reason)
	case classify.ErrQuota, classify.ErrContentBlocked:
		p.Penalize(id, classify.DimKey, d, StateCooldown, reason)
	case classify.ErrRateLimit:
		p.Penalize(id, classify.DimKeyEndpoint, d, StateCooldown, "ep="+string(ep)+" "+reason)
	case classify.ErrAuthScope, classify.ErrParam500:
		if model == "" {
			model = "unknown"
		}
		p.Penalize(id, classify.DimKeyModel, d, StateCooldown, "model="+model+" "+reason)
	case classify.ErrUpstream5xx:
		// 5xx **不重放当前请求**（Rotatable=false，FR-3.2：一波 5xx 常常整池皆 5xx，
		// 换号把 1 次失败放大成 N 次；产出型端点还可能重复扣费/撞 409）。
		// 但产出型端点（视频建单、出图）的 5xx 里有相当一部分是**这把号的通道拥堵**
		// —— 实测有一把号连续 54 次 503，而惩罚表里 5xx「一律不罚」，于是它在
		// video 顺序里永远是第一顺位，下一个任务继续撞它（用户 m06082 问的就是这个）。
		// 折中：给该端点类打软冷却，让**下一个**请求顺位到下一把号
		// （同一请求内的换号由 proxy.rotatable 决定，FR-3.15，两处不冲突：
		//  冷却后的号在 PickExcluding 里也不会被选中）。
		// 文本侧 5xx 多为瞬时抖动，冻号纯属误伤，保持不罚。
		// 轮询不参与：任务是谁建的就只能问谁（FR-5 亲和），冻轮询等于把已完成的
		// 视频结果也查不回来，比拥堵更糟。
		if ep == EPVideoCreate || ep == EPImages {
			d := p.cfg.Soft
			if p.NoteError(id, k.String(), false) { // 连续 Threshold 次 ⇒ 升档
				d = p.cfg.Model
			}
			p.Penalize(id, classify.DimKeyEndpoint, d, StateCooldown, "ep="+string(ep)+" "+reason)
			return
		}
		p.recordOnly(id, reason, k.String())
	default:
		// ErrBadRequest / ErrConflict / ErrClientGone / ErrRouteConfig / ErrNetwork
		// 一律不罚（FR-3.2 附表），只记 reason 供面板显示。
		p.recordOnly(id, reason, k.String())
	}
	if k.Rotatable() {
		p.NoteError(id, k.String(), k == classify.ErrAuthInvalid)
	}
}
