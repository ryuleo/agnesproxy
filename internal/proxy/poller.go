package proxy

import (
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/facade"
	"agnesproxy/internal/feedback"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
)

var pollReqID int64

// ---- 后台代轮询（FR-14.3，v0.2.35）----
//
// 职责：对每个在册视频任务，按代理自己的节奏（每任务基础间隔 + 抖动、429 指数
// 退避、全局并发上限）向上游查询，把最近一次真实响应缓存起来；/agnesapi 的轮询
// 改为缓存应答——客户端想多密地轮都不碰上游，RPM 风暴从根上消失。
//
// 存活保证（FR-14.3 验收）：
//   1. 循环只随 stopped 退出，任何单次错误记日志继续；
//   2. 每次扫描与单任务处理都包 recover——单任务 panic 跳过，循环不带伤；
//   3. 循环内零无限阻塞：上游调用走 transport 超时矩阵，缓存临界区只做复制；
//   4. 启动重接管：newApp 扫门面任务表，在册任务全部重新 Track；
//   5. 心跳可观测：lastSweep 原子时间戳进 /status。
//
// 并发模型：写只有扫描循环（串行）；读是并发 HTTP handler——全局 RWMutex，
// 读拿副本；跨组件（stats/facade）绝不嵌套锁：先在缓存锁内取快照，释放后再调。

// TaskState 是一个在跑任务的缓存状态。
type TaskState struct {
	TaskID    string    `json:"task_id"`
	Status    string    `json:"status"`
	URL       string    `json:"url,omitempty"`
	Seconds   int       `json:"seconds,omitempty"`
	Progress  int       `json:"progress,omitempty"`
	Err       string    `json:"error,omitempty"`
	Body      []byte    `json:"-"` // 最近一次上游原始响应（缓存应答直接回放）
	UpdatedAt time.Time `json:"updated_at"`
	Terminal  bool      `json:"terminal"`
}

// pollTask 是轮询器的单任务账目。键 = facade pid（重建换上游 id 后 pid 不变）。
type pollTask struct {
	pid       string
	upstream  string // 当前应查的上游 task_id（重建后更新）
	keyID     string
	model     string
	createdAt time.Time
	lastPoll  time.Time
	nextPoll  time.Time
	backoff   time.Duration
	interval  time.Duration
	wake      chan struct{}
	state     TaskState
	skipLog   bool // 建单号暂不可用只报一次（FR-12.7），key 恢复可用后复位
	// rl* 是 429 限流态账目（0.2.41 反共振）：连续 429 次数驱动退避递增，
	// rlLogged 支撑「限流/恢复」状态翻转日志——期间不重复刷屏（FR-12.7 同款）。
	rlCount  int
	rlLogged bool
}

// poller 是后台代轮询器。
type poller struct {
	mu      sync.RWMutex
	tasks   map[string]*pollTask // pid → track
	last    int64                // 最近一次扫描 unix nano（/status 心跳）
	stopped <-chan struct{}
	now     func() time.Time
	logf    func(string, ...any)
	// pollOneFn 由 handler 注入：对单个 pid 执行「查上游→分类→记账→缓存更新→终态分支」
	// 全套处理（复用 doAttempt/选号/重建/结算）。nil = 轮询器空转。
	pollOneFn func(pid string)
	maxWait   time.Duration
	sweepGap  time.Duration
	interval  time.Duration // 每任务基础查询间隔（来自 cfg.Poll.IntervalMS）
	inflight  int           // 全局并发上限（同时查的任务数）
	// firstPoll 是建单到首查的最小间隔（FR-4.12 修订 v1.63，cfg.Poll.FirstPollS）。
	// 上游对「刚建的单」有查询冷却期：实测建单后 5s 首查必撞 429（单任务独号
	// 也中）。首查延后到冷却期外，一次过。0 = 旧行为（只随机相位）。
	firstPoll time.Duration
	// deleteFn 由 handler 注入：终态宽限期结束后的清理（删门面记录 + 弃 pending）。
	deleteFn func(pid, upstreamID string)
}

func newPoller(stopped <-chan struct{}, now func() time.Time, logf func(string, ...any),
	pollOne func(pid string), maxWait, sweepGap, interval time.Duration) *poller {
	return &poller{tasks: map[string]*pollTask{}, stopped: stopped, now: now,
		logf: logf, pollOneFn: pollOne, maxWait: maxWait, sweepGap: sweepGap,
		interval: interval, inflight: 8}
}

// Track 登记一个在跑任务（建单成功 / 启动重接管）。已存在则补全建单号与 pid。
func newPollID() string {
	n := atomic.AddInt64(&pollReqID, 1)
	return "bg-" + strconv.FormatInt(n, 10)
}

func (p *poller) Track(pid, upstreamID, keyID, model string, createdAt time.Time) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tasks[pid]; ok {
		if upstreamID != "" {
			t.upstream = upstreamID
		}
		if keyID != "" {
			t.keyID = keyID
		}
		return
	}
	if createdAt.IsZero() {
		createdAt = p.now()
	}
	// 反共振（0.2.41）：同批登记的任务不再把 nextPoll 全对齐在 now——
	// 加每任务随机相位 [0, 4×interval)，多单同时建单时天然错开首查时刻，
	// 不然大家同一秒挤一个号，429 后退避又同步，共振循环。
	phase := time.Duration(rand.Int63n(int64(4 * p.interval)))
	// FR-4.12 修订（v1.63）：首查不早于 cfg.Poll.FirstPollS。上游对刚建的
	// 单有查询冷却期（实测建单后 5s 首查必 429，单任务独号也中），首查
	// 延后到冷却期外一次过，省掉一轮 30-40s 的 429 退避。随机相位在延迟
	// 之上叠加（[firstPoll, firstPoll+4×interval)），多任务同批建单仍错开。
	if p.firstPoll > 0 {
		phase += p.firstPoll
	}
	p.tasks[pid] = &pollTask{
		pid: pid, upstream: upstreamID, keyID: keyID, model: model,
		createdAt: createdAt, nextPoll: p.now().Add(phase),
		interval: p.interval, wake: make(chan struct{}),
	}
}

// Stop 停止追踪（终态/放弃/超时清理后调用）。
func (p *poller) Stop(pid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	delete(p.tasks, pid)
}

// markSkip 建单号暂不可用时置位；首次置位返回 true（只记一次日志）。
func (p *poller) markSkip(pid string) (first bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tasks[pid]
	if !ok {
		return false
	}
	first = !t.skipLog
	t.skipLog = true
	return first
}

// clearSkip 建单号恢复可用，复位「只报一次」。
func (p *poller) clearSkip(pid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tasks[pid]; ok {
		t.skipLog = false
	}
}

// markRateLimited 进入 429 限流态：累计连击数、按下式算退避
// （30s 基础 + 每连击 5s，上限 60s，再加 [0,10s) 抖动把共振摊开），
// 返回 (退避时长, 是否首次进入——首次才记日志)。
func (p *poller) markRateLimited(pid string) (d time.Duration, first bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tasks[pid]
	if !ok {
		return 0, false
	}
	t.rlCount++
	base := 30*time.Second + time.Duration(t.rlCount-1)*5*time.Second
	if base > 60*time.Second {
		base = 60 * time.Second
	}
	jit := time.Duration(rand.Int63n(int64(10 * time.Second)))
	d = base + jit
	first = !t.rlLogged
	t.rlLogged = true
	t.backoff = d
	t.nextPoll = p.now().Add(d)
	return d, first
}

// clearRateLimited 查询不再 429（无论成败到没到终态）：复位限流账目；
// 返回是否刚从限流态恢复（是则记一行「恢复查询」，与限流行配对）。
func (p *poller) clearRateLimited(pid string) (wasLimited bool) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tasks[pid]
	if !ok {
		return false
	}
	wasLimited = t.rlLogged
	t.rlCount = 0
	t.rlLogged = false
	t.backoff = 0
	return wasLimited
}

// notePoll 记本次实际查询时刻（轮询器写路径串行，锁内单字段赋值）。
func (p *poller) notePoll(pid string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tasks[pid]; ok {
		t.lastPoll = p.now()
	}
}

// PollMeta 读单任务的轮询账目（面板「在跑视频」明细用）。
// taskID 是上游任务号。lastPollAgo 为 -1 表示还没查过。
func (p *poller) PollMeta(taskID string) (polls, rateLimited, lastPollAgo int, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, t := range p.tasks {
		if t.upstream != taskID {
			continue
		}
		if t.lastPoll.IsZero() {
			return t.rlCount, t.rlCount, -1, true
		}
		ago := int(time.Since(t.lastPoll).Seconds())
		if ago < 0 {
			ago = 0
		}
		// 已执行查询次数 ≈ 总耗时/间隔，不精确记账：limitCount 单调即可
		polls = int(time.Since(t.createdAt)/t.interval) - t.rlCount
		if polls < 1 {
			polls = 1
		}
		return polls, t.rlCount, ago, true
	}
	return 0, 0, 0, false
}

// State 读某任务的缓存状态快照。
func (p *poller) State(pid string) (TaskState, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if t, ok := p.tasks[pid]; ok {
		return t.state, true
	}
	return TaskState{}, false
}

// LastSweep 最近一次扫描的 unix nano（/status 心跳字段）。
func (p *poller) LastSweep() int64 { return atomic.LoadInt64(&p.last) }

// run 是轮询主循环：只随 stopped 退出；每次扫描包 recover（任务级隔离）。
func (p *poller) run() {
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case <-p.stopped:
			return
		case <-tick.C:
			p.sweep()
		}
	}
}

// sweep 扫一遍任务表：到期的任务各查一次上游（全局并发上限内，超出顺延）。
func (p *poller) sweep() {
	defer func() {
		if r := recover(); r != nil {
			p.logf("[代轮询] 扫描 panic 已隔离（循环继续）: %v", r)
		}
	}()
	now := p.now()
	atomic.StoreInt64(&p.last, now.UnixNano())

	p.mu.Lock()
	var due []*pollTask
	for _, t := range p.tasks {
		// 终态任务不再查询：缓存保留 5 分钟宽限供迟到者读取，之后清理
		if t.state.Terminal {
			if now.Sub(t.state.UpdatedAt) > 5*time.Minute {
				// 任务表按 pid 作键：404 重建过的任务 pid ≠ upstream，
				// 用 upstream 删会漏删（僵尸条目常驻内存），0.2.39 修正。
				delete(p.tasks, t.pid)
				if p.deleteFn != nil {
					p.deleteFn(t.pid, t.upstream)
				}
			}
			continue
		}
		if !now.After(t.nextPoll) {
			continue
		}
		due = append(due, t)
		t.nextPoll = now.Add(t.interval) // 基础节奏先推进，退避在 pollOne 后改写
	}
	p.mu.Unlock()

	for i, t := range due {
		if i >= p.inflight {
			p.mu.Lock()
			t.nextPoll = now.Add(p.sweepGap)
			p.mu.Unlock()
			continue
		}
		p.pollOneFn(t.pid)
	}
}

// setAfter 更新单任务状态并唤醒等待者（长轮询）。轮询器串行调用，无竞争。
func (p *poller) setAfter(pid string, st TaskState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tasks[pid]; ok {
		st.TaskID = t.upstream
		st.UpdatedAt = p.now()
		t.state = st
	}
}

// Meta 读单任务的当前路由信息（后台查询合成请求用）。
func (p *poller) Meta(pid string) (upstreamID, keyID, model string, createdAt time.Time, ok bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	t, ok := p.tasks[pid]
	if !ok {
		return "", "", "", time.Time{}, false
	}
	return t.upstream, t.keyID, t.model, t.createdAt, true
}

// CreatedAt 读建单时刻（超龄判定）。
func (p *poller) CreatedAt(pid string) (time.Time, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	t, ok := p.tasks[pid]
	if !ok {
		return time.Time{}, false
	}
	return t.createdAt, true
}

// setState 写缓存状态并唤醒等待者（长轮询）。
func (p *poller) setState(pid string, st TaskState) {
	p.mu.Lock()
	defer p.mu.Unlock()
	t, ok := p.tasks[pid]
	if !ok {
		return
	}
	st.TaskID = t.upstream
	st.UpdatedAt = p.now()
	t.state = st
	if st.Terminal {
		close(t.wake) // 广播唤醒所有长轮询等待者
		t.wake = make(chan struct{})
	}
}

// WakeCh 读任务的通知 channel（长轮询等待用；终态时会被 close 广播）。
func (p *poller) WakeCh(pid string) <-chan struct{} {
	p.mu.RLock()
	defer p.mu.RUnlock()
	if t, ok := p.tasks[pid]; ok {
		return t.wake
	}
	return nil
}

// Backoff 把某任务的下次查询推后（429 退避，指数至 sweepGap 上限由调用方夹）。
func (p *poller) Backoff(pid string, d time.Duration) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if t, ok := p.tasks[pid]; ok {
		t.backoff = d
		t.nextPoll = p.now().Add(d)
	}
}

// ---- 以下为 handler 侧的后台处理逻辑（FR-14.3）----

// backgroundPollOne 对单个在册任务执行一次后台代查：合成轮询请求 → 上游 →
// 分类/惩罚/记账/缓存更新 → 终态分支（结算删记录 / 404 重建 / 429 退避）。
// 由 NewHandler 注入 pollOneFn，在扫描循环 goroutine 里串行执行。
func (h *Handler) backgroundPollOne(pid string) {
	upID, keyID, model, createdAt, ok := h.pl.Meta(pid)
	if !ok {
		return
	}
	// 60min 寿命（FR-4.12 转正）：超龄不再查，清 pending/记录，客户端下次轮询收到上游 404 即终态。
	if h.d.PollMaxWait > 0 && h.d.Now().Sub(createdAt) > h.d.PollMaxWait {
		h.d.Facade.Delete(pid)
		h.d.Stats.DiscardPending(upID)
		h.pl.Stop(pid)
		if h.d.Log != nil {
			h.d.Log("任务 " + upID + " 超龄放弃（" + h.d.PollMaxWait.String() + "）")
		}
		return
	}
	// 旁路豁免（FR-3.16）：已建单任务的代查是「既成调用」，不看每 key 过滤——
	// 给某把号禁了 video 类也不能把在跑任务的结果挡丢。建单（EPVideoCreate）
	// 照常过滤。
	k, kok := h.d.Pool.PickByIDBypassFilter(keyID, pool.EPVideoPoll, model)
	if !kok {
		// 建单号不可用（冷却/标死）：顺延到下一跳再试。500ms 一跳，日志只报
		// 第一次（FR-12.7），否则冷却 30s 就是 60 行噪声。
		if h.pl.markSkip(pid) && h.d.Log != nil {
			h.d.Log("[代轮询] 任务 " + upID + " 建单号暂不可用（冷却/标死），顺延重查")
		}
		return
	}
	h.pl.clearSkip(pid)
	req := &http.Request{Method: http.MethodGet, URL: &url.URL{
		Path:     "/agnesapi",
		RawQuery: url.Values{"video_id": []string{upID}, "model_name": []string{model}}.Encode(),
	}}
	reqID := newPollID()
	h.pl.notePoll(pid) // 记账：本次实际查询时刻（面板「上次查询 Ns 前」）
	up, err := h.doAttempt(req, k, pool.EPVideoPoll, nil, reqID)
	if err != nil {
		return // 传输层失败：不罚（FR-3.6），退避靠 nextPoll 推进
	}
	up.closeLater()
	res := classify.Classify(up.status, up.header, up.body)
	er := ExtractResult(up.body)
	h.d.Pool.ApplyResult(k.ID, res, pool.EPVideoPoll, model)
	h.record(stats.Row{ReqID: reqID, KeyID: k.ID, Endpoint: "/agnesapi",
		Class: StatsClass(pool.EPVideoPoll), Model: model, Status: up.status,
		Kind: res.Kind, Ms: up.ms, Attempts: 1, TaskID: upID,
		RetSeconds: er.RetSeconds, SizeTier: er.SizeTier, TS: h.d.Now()})
	st := TaskState{TaskID: upID, Status: er.Status, Body: append([]byte(nil), up.body...),
		URL: er.URL, Seconds: er.RetSeconds, Terminal: isTerminal(er.Status, er.HasURL)}
	if up.status >= 400 {
		st.Err = res.Kind.String()
		st.Status = "http_" + strconv.Itoa(up.status)
	}
	// 上一态先取：setAfter 之后缓存里就是终态了，翻转判断必须在写入前。
	prev, _ := h.pl.State(pid)
	if up.status == 429 {
		// 查询限流（FR-4.12 基础 30s）：0.2.41 反共振——退避按连击递增（上限 60s）
		// 并加 [0,10s) 抖动；多任务挤一个号时各自醒来时刻被摊开，不再同步共振。
		// 日志改状态翻转制：进限流态记一行，恢复时记一行，期间不刷（FR-12.7）。
		if d, first := h.pl.markRateLimited(pid); first && h.d.Log != nil {
			h.d.Log("[代轮询] 任务 " + upID + " 查询限流，退避 " + d.Truncate(time.Millisecond).String())
		}
	} else if wasLimited := h.pl.clearRateLimited(pid); wasLimited && h.d.Log != nil {
		h.d.Log("[代轮询] 任务 " + upID + " 恢复查询")
	}
	h.pl.setAfter(pid, st)
	// 生命周期行（FR-12.7）：只在「非终态 → 终态」翻转时记一行——直调/重放
	// 也不重复；平时 500ms 的查询不打日志，不然日志就成了轮询节奏图。
	if st.Terminal && !prev.Terminal && h.d.Log != nil {
		note := "[代轮询] 任务 " + upID + " 终态 " + er.Status
		if er.RetSeconds > 0 {
			note += fmt.Sprintf(" 秒=%d", er.RetSeconds)
		}
		if er.SizeTier != "" {
			note += " tier=" + er.SizeTier
		}
		if er.Status != "completed" && res.Kind != classify.ErrNone {
			note += " kind=" + res.Kind.String()
		}
		h.d.Log(note)
	}
	// 终态后保留缓存 5 分钟（宽限），sweep 里统一清理——客户端随时来读都拿得到
}

// isTerminal 终态判据（与 /help 口径一致）：completed 且顶层有 url；
// failed 也是终态（任务在上游已失败，轮询无意义）。
func isTerminal(status string, hasURL bool) bool {
	return status == "failed" || (status == "completed" && hasURL)
}

// TrackInflight 供 main 装配层调用：把门面表里未终态的任务重新交给代轮询器
// （FR-14.3 启动重接管）。返回接管数量。
func (h *Handler) TrackInflight(records []facade.Record) int {
	n := 0
	for _, r := range records {
		h.pl.Track(r.ProxyID, r.UpstreamID, r.KeyID, r.Model, r.CreatedAt)
		n++
	}
	return n
}

// PollerLastSweep 供 /status 心跳字段读取（最近一次扫描 unix nano）。
func (h *Handler) PollerLastSweep() int64 { return h.pl.LastSweep() }

// SetPollFirstPoll 热更新首查延迟（FR-4.12 修订 v1.63：面板改配置不等重启）。
// 已登记任务不受影响（它们的 nextPoll 已定），只作用于之后新建单的任务。
func (h *Handler) SetPollFirstPoll(d time.Duration) {
	if h == nil || h.pl == nil {
		return
	}
	h.pl.mu.Lock()
	h.pl.firstPoll = d
	h.pl.mu.Unlock()
}

// handleFeedbackSubmit 数据面反馈提交（FR-16）：免鉴权（与 /v1/* 同信任档），
// 按 IP 限频 10/min、正文 4KB 上限；自动附 in_flight 与最近一次失败摘要。
// 任何拒绝都不影响转发主路径。
func (h *Handler) handleFeedbackSubmit(w http.ResponseWriter, r *http.Request) {
	if h.d.Feedback == nil {
		writeProxyError(w, http.StatusNotImplemented, "proxy_feedback_disabled", "反馈通道未启用", true)
		return
	}
	body, tooBig := h.readBody(w, r)
	if tooBig {
		return // readBody 已回复 413
	}
	var parsed struct {
		Note string `json:"note"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		writeProxyError(w, http.StatusBadRequest, "proxy_bad_request", "需要 JSON {note}", true)
		return
	}
	ip := r.RemoteAddr
	if i := strings.LastIndex(ip, ":"); i > 0 {
		ip = ip[:i]
	}
	lastFail := ""
	if fl := h.d.Stats.Snapshot().FailLog; len(fl) > 0 {
		last := fl[len(fl)-1]
		lastFail = last.Endpoint + " " + last.Kind + " HTTP " + strconv.Itoa(last.Status)
	}
	id, ferr := h.d.Feedback.Add(parsed.Note, ip, func(e *feedback.Entry) {
		e.InFlight = h.InFlight()
		e.Version = h.d.Version
		e.LastFail = lastFail
	})
	if ferr != nil {
		code := http.StatusInternalServerError
		switch {
		case errors.Is(ferr, feedback.ErrRateLimited):
			code = http.StatusTooManyRequests
		case errors.Is(ferr, feedback.ErrEmpty), errors.Is(ferr, feedback.ErrTooLong):
			code = http.StatusBadRequest
		}
		writeProxyError(w, code, "proxy_feedback_rejected", ferr.Error(), true)
		return
	}
	// FR-12.7：提交成功也留一行，面板没看到卡时日志是第二条确认路径。
	if h.d.Log != nil {
		h.d.Log("反馈 " + id + " 收到 " + strconv.Itoa(len(parsed.Note)) + " 字（ip=" + ip + "）")
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusAccepted)
	_, _ = w.Write([]byte(`{"ok":true,"id":"` + id + `"}`))
}

// SetInterval 供测试调整任务级查询间隔。
func (p *poller) SetInterval(d time.Duration) {
	p.mu.Lock()
	p.interval = d
	p.mu.Unlock()
}
