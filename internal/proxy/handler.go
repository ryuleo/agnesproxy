package proxy

import (
	"bytes"
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/facade"
	"agnesproxy/internal/feedback"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
	"agnesproxy/internal/transport"
)

// Deps 是转发面的全部依赖。由 main 装配；proxy 不 import admin/config
// （设计方案 §3 依赖方向），取值口径在这里由调用方换算好注入。
type Deps struct {
	Keys     *keys.Pool
	Pool     *pool.Pool
	Stats    *stats.Engine
	Clients  *transport.Clients
	Affinity *Affinity

	MaxBody        int64
	GlobalConc     int
	QueueWait      time.Duration
	PollIntervalMS int
	RetryNonIdem   bool
	// Facade 是代理任务标识门面（FR-14.0）：视频建单改写 task_id、轮询翻译与重建。nil = 关闭。
	Facade *facade.Facade
	// Feedback 是反馈通道存储（FR-16）：/feedback 数据面提交入口。nil = 关闭。
	Feedback *feedback.Store
	// PollMaxWait 是代理任务的轮询寿命上限（FR-4.12 转正）：超龄直接打回终态。
	PollMaxWait time.Duration
	// Stopped 关闭即后台代轮询器退出（进程停机）。nil = 不启动后台轮询。
	Stopped <-chan struct{}
	// PollInterval 是每任务代查基础间隔（FR-14.3，来自 cfg.Poll.IntervalMS）。
	PollInterval time.Duration
	// PollFirstPoll 是建单到首查的最小间隔（FR-4.12 修订 v1.63，来自
	// cfg.Poll.FirstPollS）。0 = 旧行为（只随机相位后立即查）。
	PollFirstPoll time.Duration
	// PollerSweepEvery 是代轮询扫描节拍（默认 500ms；测试可调小）。
	PollerSweepEvery time.Duration
	// Version 是当前程序版本（反馈通道自动上下文用）。
	Version string
	// Log 是事件日志出口（FR-12.4）：失败请求/换号写一行进运行日志。nil = 不记。
	Log func(string)
	Now func() time.Time

	// OnStateChange 在池状态可能变化后调用（惩罚/探活/标死），main 用它触发落盘。
	// 为什么不在 proxy 里直接写文件：proxy 不认识数据目录，也不该在请求路径上做 IO；
	// 由 main 做合并（去抖）落盘，既满足「状态变更立即落盘」（FR-6.2）又不放大写盘次数。
	OnStateChange func()
}

// Handler 是 catch-all 转发器（FR-2/3/4）。
type Handler struct {
	d          Deps
	sem        chan struct{}
	pl         *poller // 后台代轮询器（FR-14.3）
	mu         sync.RWMutex
	inFlight   int // = active + queued（执行中 + 排队中），旧面板字段的口径
	active     int // 持有闸门令牌、真在打上游的
	queued     int // 已计入并发但还没拿到令牌的
	peak       int // 本次运行见过的最大 inFlight（面板显示「峰值」）
	peakActive int // 本次运行见过的最大 active —— 回答「离闸门上限多远」
}

func NewHandler(d Deps) *Handler {
	if d.Now == nil {
		d.Now = time.Now
	}
	sweepEvery := d.PollerSweepEvery
	if sweepEvery <= 0 {
		sweepEvery = 500 * time.Millisecond
	}
	if d.GlobalConc <= 0 {
		d.GlobalConc = 64
	}
	if d.MaxBody <= 0 {
		d.MaxBody = 32 << 20
	}
	if d.QueueWait <= 0 {
		d.QueueWait = 60 * time.Second
	}
	pl := &poller{tasks: map[string]*pollTask{}, stopped: d.Stopped, now: d.Now,
		logf: func(f string, a ...any) {
			if d.Log != nil {
				d.Log("[代轮询] " + fmt.Sprintf(f, a...))
			}
		},
		pollOneFn: nil, maxWait: d.PollMaxWait, sweepGap: 2 * time.Second,
		interval: d.PollInterval, inflight: 8, firstPoll: d.PollFirstPoll}
	h := &Handler{d: d, sem: make(chan struct{}, d.GlobalConc), pl: pl}
	// 终态宽限期结束后的清理回调（删门面记录 + 弃 pending）
	pl.deleteFn = func(pid, upID string) {
		h.d.Facade.Delete(pid)
		h.d.Stats.DiscardPending(upID)
	}
	if d.Stopped != nil {
		// 后台代轮询（FR-14.3）：只随 Stopped 退出；迭代 recover 保证循环不带伤。
		pl.pollOneFn = func(pid string) { h.backgroundPollOne(pid) }
		go pl.run()
	}
	return h
}

// InFlight 是当前在跑的请求数（面板 + 托盘 tooltip）。
// **口径是「执行中 + 排队中」**（FR-7.5）：排队等闸门的请求也算进来了，
// 所以它可以大于并发上限。面板必须把两者拆开显示，否则「64 / 64」会让人
// 以为闸门挤爆，而其实只有 4 个真在打上游。
func (h *Handler) InFlight() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.inFlight
}

// Active 是持有闸门令牌、正在打上游的请求数。
func (h *Handler) Active() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.active
}

// Queued 是排队等闸门令牌的请求数（InFlight − Active）。
func (h *Handler) Queued() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.queued
}

// PollMetaOf 按上游任务号读代轮询账目（0.2.41 可观测性：面板「在跑视频」
// 每单显示已查次数/429 次数/距上次查询秒数）。stats.Snapshot 经此回调合并。
// handler 不存在时（测试裸 poller）返回 ok=false，面板诚实缺列。
func (h *Handler) PollMetaOf(taskID string) (polls, rateLimited, lastPollAgo int, ok bool) {
	if h == nil || h.pl == nil {
		return 0, 0, 0, false
	}
	return h.pl.PollMeta(taskID)
}

// Peak 是本次运行以来的最大并发（含排队）。瞬时值一闪而过，看不出压力，
// 所以要记住历史最大值，且在并发结束后不回退。
func (h *Handler) Peak() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.peak
}

// PeakActive 是本次运行以来的最大「执行中」数 —— 面板用它回答
// 「我离 64 的闸门上限最近到过多少」。
func (h *Handler) PeakActive() int {
	h.mu.RLock()
	defer h.mu.RUnlock()
	return h.peakActive
}

// Limit 是全局并发闸门的上限（FR-7.2）。
func (h *Handler) Limit() int { return cap(h.sem) }

// notifyStateChange 报告池状态可能已变化（FR-6.2：状态变更要尽快原子落盘）。
func (h *Handler) notifyStateChange() {
	if h.d.OnStateChange != nil {
		h.d.OnStateChange()
	}
}

// acquire 计数 + 闸门。排队而非直接拒绝（FR-7.2）：突发 10 个请求不该 9 个立刻失败。
// 返回 false 时**已经**把计数减回去（并且从未持有令牌），调用方直接 return。
// 计数与令牌必须解耦：以前 release 只在成功拿到令牌时才减计数，一旦排队失败
// 去抢了别人的令牌，那个请求结束时就会漏计数（单测直接抓到了）。
func (h *Handler) acquire(r *http.Request) bool {
	h.mu.Lock()
	h.inFlight++
	if h.inFlight > h.peak {
		h.peak = h.inFlight
	}
	immediate := false
	select {
	case h.sem <- struct{}{}:
		h.active++
		if h.active > h.peakActive {
			h.peakActive = h.active
		}
		immediate = true
	default:
		h.queued++
	}
	h.mu.Unlock()
	if immediate {
		return true
	}
	t := time.NewTimer(h.d.QueueWait)
	defer t.Stop()
	select {
	case h.sem <- struct{}{}:
		h.mu.Lock()
		h.queued--
		h.active++
		if h.active > h.peakActive {
			h.peakActive = h.active
		}
		h.mu.Unlock()
		return true
	case <-t.C:
		h.giveUp()
		return false
	case <-r.Context().Done():
		h.giveUp()
		return false
	}
}

// giveUp 是「排队失败/客户端走了」的退出口：只减 queued 与 inFlight，
// 绝不能碰 active —— 它从未拿到令牌。
func (h *Handler) giveUp() {
	h.mu.Lock()
	h.inFlight--
	h.queued--
	h.mu.Unlock()
}

// finish 与 acquire 严格成对：归还闸门令牌 + 减并发计数。
// 两件分开做（而不是所「只在拿到令牌时减计数」），否则排队失败时会挖掉别人的令牌。
// 只有拿到令牌的请求会走到这里（acquire 返回 true），所以减 active 是对的。
func (h *Handler) finish() {
	select {
	case <-h.sem:
	default:
	}
	h.mu.Lock()
	h.inFlight--
	h.active--
	h.mu.Unlock()
}

// upstream 是一次上游调用的结果。body 与 respBody 二选一：
// 非流式全缓冲（保住换 key 能力），流式只 peek 首块后直灌。
type upstream struct {
	status int
	header http.Header
	body   []byte
	resp   *http.Response // 流式时非 nil，由调用方负责关闭
	keyID  string
	ms     int64
	kind   classify.Kind
	stream bool
	netErr error
}

func (u *upstream) close() {
	if u != nil && u.resp != nil {
		_ = u.resp.Body.Close()
	}
}

// ServeHTTP 是转发主循环（设计方案 §5）。
func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// reqID 先于并发门生成：拒绝也要能对上客户端的 X-Request-Id（FR-12.7）。
	reqID := r.Header.Get("X-Request-Id")
	if reqID == "" {
		reqID = newReqID()
	}
	if !h.acquire(r) {
		if h.d.Log != nil {
			h.d.Log(fmt.Sprintf("拒绝 %s 并发已满（排队 %s 未排到）req=%s",
				r.URL.Path, h.d.QueueWait, reqID))
		}
		writeProxyError(w, http.StatusServiceUnavailable, "proxy_queue_timeout",
			"本地并发已达上限 "+strconv.Itoa(h.d.GlobalConc)+"，排队 "+h.d.QueueWait.String()+" 仍未排到", true)
		return
	}
	defer h.finish()

	// 反馈通道（FR-16）：数据面免鉴权提交入口，先于一切转发处理。
	if r.Method == http.MethodPost && r.URL.Path == "/feedback/submit" {
		h.handleFeedbackSubmit(w, r)
		return
	}

	w.Header().Set("X-Request-Id", reqID)

	body, tooBig := h.readBody(w, r)
	if tooBig {
		return
	}

	q := queryMap(r)
	ep := KindOf(r.Method, r.URL.Path, q)
	out := ExtractOutput(body)
	model := out.Model
	if model == "" {
		model = q["model_name"]
	}

	// 长轮询端点（FR-14.3）：GET /proxy/task/{id}?wait=N——挂起等待终态或超时，
	// 让脚本从「写轮询循环」变成「一个请求等结果」。未知 id 直接 404（代理原生端点）。
	if strings.HasPrefix(r.URL.Path, "/proxy/task/") {
		h.handleTaskLongPoll(w, r)
		return
	}

	// 门面翻译 + 代轮询缓存应答（FR-14.0/14.3）：轮询带在册 task_id 时——
	// ① 超龄（PollMaxWait）⇒ 410 终态直接打回，不转发上游；
	// ② 缓存命中（后台代轮询已查到最新状态）⇒ 回放缓存响应，不碰上游；
	// ③ 缓存未热 ⇒ 走一次直查（当前行为），后台轮询器随后接管节奏。
	// 查表用 ByUpstream（调用方轮询的是 Agnes 原始 id，重建后映射指向新 id）。
	var sticky string
	var stickyTask string
	var proxyPID string
	if ep == pool.EPVideoPoll && h.d.Facade != nil {
		tid0 := q["video_id"]
		if tid0 == "" {
			tid0 = taskIDFromPath(r.URL.Path)
		}
		if rec, ok := h.d.Facade.ByUpstream(tid0); ok {
			proxyPID = rec.ProxyID
			if h.d.PollMaxWait > 0 && h.d.Now().Sub(rec.CreatedAt) > h.d.PollMaxWait {
				h.d.Facade.Delete(rec.ProxyID)
				h.d.Stats.DiscardPending(rec.UpstreamID)
				h.pl.Stop(rec.ProxyID)
				writeProxyError(w, http.StatusGone, "proxy_task_expired",
					"任务超过 "+h.d.PollMaxWait.String()+" 未完成，已放弃并停止追踪（重建 "+strconv.Itoa(rec.Rebuilds)+" 次后仍未出结果）", true)
				return
			}
			if h.pl != nil {
				if st, hit := h.pl.State(rec.ProxyID); hit && len(st.Body) > 0 {
					w.Header().Set("X-Proxy-Cache", "hit")
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write(st.Body)
					return
				}
			}
			q["video_id"] = rec.UpstreamID
			uv := url.Values{}
			for k2, v2 := range q {
				uv.Set(k2, v2)
			}
			r.URL.RawQuery = uv.Encode()
			if model == "" {
				model = rec.Model
			}
			if rec.KeyID != "" {
				sticky = rec.KeyID
				stickyTask = rec.UpstreamID
			}
		}
	}

	// 亲和：视频查询粘回创建它的 key（FR-5.1）。命中也必须过健康判据（C-7）。
	if ep == pool.EPVideoPoll && h.d.Affinity != nil {
		tid := q["video_id"]
		if tid == "" {
			tid = taskIDFromPath(r.URL.Path)
		}
		if tid != "" {
			if kid, affModel, ok := h.d.Affinity.Lookup(tid); ok {
				sticky, stickyTask = kid, tid
				if model == "" {
					model = affModel
				}
				// FR-5.4：官方查询 URL 必须带 model_name，纯 video_id 只对 mode=text 有效。
				// 客户端漏传时由代理补齐，并用响应头告知做了这件事（不改 body，只补 query）。
				if affModel != "" && q["model_name"] == "" {
					r = withQueryParam(r, "model_name", affModel)
					w.Header().Set("X-Proxy-Notice", "model_name 由代理按亲和表补齐（FR-5.4）")
				}
			}
		}
	}

	limit := h.d.Pool.Size() // 换 key 上限 = 池大小（FR-3.7，不另设 MaxRotate）
	tried := map[string]bool{}
	var rotations []string
	var last *upstream

	for attempt := 0; attempt < limit; attempt++ {
		k := h.pickKey(ep, model, sticky, stickyTask, tried)
		if k == nil {
			break
		}
		sticky = "" // 粘性只在第一轮生效
		tried[k.ID] = true

		up, err := h.doAttempt(r, k, ep, body, reqID)
		if err != nil {
			// 传输层失败：不罚 key（不罚抖动），只按幂等性决定是否换一把
			last = &upstream{kind: classify.FromTransport(err).Kind, status: 0, keyID: k.ID, netErr: err}
			if attempt+1 < limit && (isIdempotent(r.Method) || h.d.RetryNonIdem) {
				rotations = append(rotations, k.ID)
				if h.d.Log != nil {
					h.d.Log("换号(传输层) " + r.URL.Path + " " + k.ID + " → 下一把")
				}
				continue
			}
			break
		}
		up.closeLater()

		res := classify.Classify(up.status, up.header, up.body)
		up.kind = res.Kind
		ok2xx := up.status >= 200 && up.status < 300 && res.Kind == classify.ErrNone

		if ok2xx {
			// FR-14.0（v0.2.33 修订，用户：不需要 p-id，默认用 Agnes 返回的 id）：
			// 建单成功 ⇒ 登记 task_id → 自身 的映射并存创建体（重建原料）。
			// 响应体**不改写**（ADR-D-23 撤销，C-9 恢复完整）；重建后映射才指向新 id。
			if ep == pool.EPVideoCreate && h.d.Facade != nil {
				if upTask := ExtractResult(up.body).TaskID; upTask != "" {
					if pid, cerr := h.d.Facade.Create(upTask, k.ID, model, body); cerr == nil {
						h.pl.Track(pid, upTask, k.ID, model, time.Time{})
						if h.d.Log != nil {
							h.d.Log("建单 " + r.URL.Path + " 已登记任务 " + upTask + "（代轮询接管）")
						}
					}
				}
			}
			h.onSuccess(k, ep, up, model, stickyTask, r)
			if err := h.pump(w, up); err != nil {
				h.recordFail(up, r, ep, model, reqID, attempt+1, rotations, out, stickyTask, classify.ErrClientGone)
				return
			}
			h.recordOK(up, r, ep, model, reqID, attempt+1, rotations, out, stickyTask)
			return
		}

		// 失败：惩罚映射只在这一处（pool.ApplyResult），proxy 不散着判
		h.d.Pool.ApplyResult(k.ID, res, ep, model)
		h.notifyStateChange()
		last = up
		if !h.rotatable(res.Kind, ep, up.body) {
			break // 透传上游原文，不包装（C-9）
		}
		rotations = append(rotations, k.ID)
		if h.d.Log != nil {
			h.d.Log("换号 " + r.URL.Path + " " + k.ID + " → 下一把（" + res.Kind.String() + " HTTP " + strconv.Itoa(up.status) + "）")
		}
	}

	// FR-14.0 重建器：代理任务轮询撞上「任务不存在」（上游把任务弄丢了）时，
	// 用存的创建参数重打一单（选号走 FR-4.14 在跑最少），更新映射后立即首查新任务，
	// 把真实状态回给调用方——同一个 p-id 贯穿全程。上限 facade.MaxRebuilds 次；
	// 耗尽后透传最后一次 404 = 终态（调用方应停止轮询）。
	if proxyPID != "" && last != nil && last.status == 404 && h.d.Facade != nil {
		if rec, ok := h.d.Facade.Lookup(proxyPID); ok {
			if rec.Rebuilds >= facade.MaxRebuilds {
				h.d.Facade.Delete(proxyPID) // 三振：终态透传给调用方，任务记录与文件一并清掉
			} else if rec.Rebuilds < facade.MaxRebuilds && len(rec.Body) > 0 {
				if nk := h.d.Pool.Pick(pool.EPVideoCreate, rec.Model); nk != nil {
					nup, nerr := h.doAttempt(r, nk, pool.EPVideoCreate, rec.Body, reqID)
					if nerr == nil {
						nup.closeLater()
						if nTask := ExtractResult(nup.body).TaskID; nTask != "" && nup.status >= 200 && nup.status < 300 {
							h.d.Facade.UpdateUpstream(proxyPID, nTask, nk.ID)
							h.record(stats.Row{ReqID: reqID, KeyID: nk.ID, Endpoint: r.URL.Path,
								Class: StatsClass(pool.EPVideoCreate), Model: rec.Model, Status: nup.status,
								Attempts: 1, TaskID: nTask, ReqSeconds: ExtractOutput(rec.Body).ReqSeconds, TS: h.d.Now()})
							if h.d.Log != nil {
								h.d.Log("重建 " + proxyPID + " → 新任务 " + nTask + "（第 " + strconv.Itoa(rec.Rebuilds+1) + " 次）")
							}
							nr := *r
							nrq := nr.URL.Query()
							nrq.Set("video_id", nTask)
							nr.URL.RawQuery = nrq.Encode()
							pup, perr := h.doAttempt(&nr, nk, pool.EPVideoPoll, nil, reqID)
							if perr == nil {
								pup.closeLater()
								w.Header().Set("X-Proxy-Rebuilt", strconv.Itoa(rec.Rebuilds+1)+"/"+strconv.Itoa(facade.MaxRebuilds))
								h.record(stats.Row{ReqID: reqID, KeyID: nk.ID, Endpoint: nr.URL.Path,
									Class: StatsClass(pool.EPVideoPoll), Model: rec.Model, Status: pup.status,
									Attempts: 1, TaskID: nTask, TS: h.d.Now()})
								_ = h.pump(w, pup)
								return
							}
						}
					}
				}
			}
		}
	}

	// 耗尽 / 不可换：有上游原文就原样透传（FR-3.8）
	if last != nil && last.status != 0 {
		_ = h.pump(w, last)
		h.recordFail(last, r, ep, model, reqID, len(tried), rotations, out, stickyTask, last.kind)
		return
	}

	// 一把都没有：本地错误，必须带原因（FR-2.6：静默失败最难排）
	kind := classify.ErrNetwork
	if last != nil {
		kind = last.kind
	}
	h.record(stats.Row{
		ReqID: reqID, Endpoint: r.URL.Path, Class: StatsClass(ep), Model: model,
		Status: http.StatusBadGateway, Kind: kind, Attempts: len(tried),
		RotationFrom: rotations, TS: h.d.Now(),
	})
	if h.d.Pool.Size() == 0 {
		writeProxyError(w, http.StatusBadGateway, "proxy_no_keys",
			"key 列表为空或全部被过滤，请检查配置", true)
		return
	}
	// FR-3.16/FR-15.8 严格排除的可解释性：全不可用要分清「坏了几把」「被你自己的
	// 过滤/时段排除了几把」「模型不在那把 key 所在站的清单里几把」——否则用户看到
	// 502 会以为是代理坏了，而不是昨天的配置在起作用。绝不偷偷动用被排除的号。
	// FilteredOutOf 与 StationRejectedOf 互斥（都先跳过已计入对方账的 key）。
	filtered := h.d.Pool.FilteredOutOf(pool.ClassOf(ep), model)
	mismatched := h.d.Pool.StationRejectedOf(pool.ClassOf(ep), model)
	if filtered > 0 || mismatched > 0 {
		base := h.d.Pool.Size() - filtered - mismatched
		if base < 0 {
			base = 0
		}
		msg := "池内 " + strconv.Itoa(h.d.Pool.Size()) + " 把 key 全部不可用：冷却/标死/禁用 " +
			strconv.Itoa(base) + " 把"
		if filtered > 0 {
			msg += " + 被你的过滤/时段禁用排除 " + strconv.Itoa(filtered) + " 把（面板 key 卡片可改）"
		}
		if mismatched > 0 {
			msg += " + 模型 " + model + " 不在其所在站的清单里 " + strconv.Itoa(mismatched) +
				" 把（两站清单互不相通，面板「模型清单」可核对）"
		}
		writeProxyError(w, http.StatusBadGateway, "proxy_no_available_key", msg, true)
		return
	}
	writeProxyError(w, http.StatusBadGateway, "proxy_no_available_key",
		"池内 "+strconv.Itoa(h.d.Pool.Size())+" 把 key 全部不可用（冷却/标死/禁用），面板可 revive 或等冷却到期", true)
}

// pickKey 是唯一选号入口（C-7）：粘性命中也必须走 PickByID 的健康判据。
// 这条规则来自参考实现的一次事故 —— 粘性路由绕过健康检查，导致标死 key 被永久粘住，
// 每个请求都白打一次必 401 的探测。
//
// FR-3.16 豁免：ep == EPVideoPoll 时走不过滤的旁路判据——已建单任务的查询
// 是「既成调用」，钱已花，挡查询只会把结果弄丢（建单本身照常过滤）。
func (h *Handler) pickKey(ep pool.Endpoint, model, sticky, stickyTask string, tried map[string]bool) *pool.Key {
	if ep == pool.EPVideoPoll {
		if sticky != "" && !tried[sticky] {
			if k, ok := h.d.Pool.PickByIDBypassFilter(sticky, ep, model); ok {
				return k
			}
			// 粘到的 key 已不可用：解绑，别再让后续请求重复撞
			if h.d.Affinity != nil && stickyTask != "" {
				h.d.Affinity.Release(stickyTask)
			}
		}
		return h.d.Pool.PickExcludingBypassFilter(ep, model, tried)
	}
	if sticky != "" && !tried[sticky] {
		if k, ok := h.d.Pool.PickByID(sticky, ep, model); ok {
			return k
		}
		// 粘到的 key 已不可用：解绑，别再让后续请求重复撞
		if h.d.Affinity != nil && stickyTask != "" {
			h.d.Affinity.Release(stickyTask)
		}
	}
	return h.d.Pool.PickExcluding(ep, model, tried)
}

// 亲和命中但 key 已不可用时，调用方用 stickyTask 解绑（见 pickKey）。

// rotatable 回答「这次失败能不能在**当前这个请求里**换一把号重打」。
//
// 类型化判据在 classify（FR-3.2 附表），这里只加一条端点维度的例外：
// 产出型端点（出图、视频建单）收到 5xx 时直接换下一把（用户 m06387「直接换吧，
// 除非全部号都冷却」）—— 一波 5xx 里相当一部分是**这把号的通道拥堵**，实测有
// 一把号连吃 54 次 503，而文本侧 5xx 多为上游整体抖动，换号只会放大失败
// （参考实现实测：一次 5xx 换号被打成 9 次），所以文本维持不换。
//
// 唯一的刹车：**响应体里已经拿到 task_id 就不换**。那一刻任务多半已经建了，
// 重打等于多建一单、多扣一次（FR-3.6 非幂等保护的原点）；这种结果交给轮询去问。
//
// 全部号都撞完仍然失败 ⇒ 透传最后一把的上游原文（FR-3.8），
// 也就是「除非全部拥堵，外部不会知道某一把号出过错」（用户 m06409）。
func (h *Handler) rotatable(k classify.Kind, ep pool.Endpoint, body []byte) bool {
	if k.Rotatable() {
		return true
	}
	// FR-4.13：轮询 404 =「这把号上查不到这个任务」——跨 key 不可查（OQ-1 实测），
	// 而轮询是幂等 GET，换号既安全又便宜。亲和表丢失（重启）后的孤儿轮询靠它自愈：
	// 一个轮询请求会沿顺序试到建单号为止，而不是把 404 原样砸回客户端让它死循环。
	if ep == pool.EPVideoPoll && k == classify.ErrRouteConfig {
		return true
	}
	if k == classify.ErrUpstream5xx && ep.Output() {
		return ExtractResult(body).TaskID == ""
	}
	return false
}

// doAttempt 打一次上游。返回的 error 只表示「没打通」；打通了但状态码是错误
// 不算 error（要交给 classify 决定换不换）。
func (h *Handler) doAttempt(r *http.Request, k *pool.Key, ep pool.Endpoint, body []byte, reqID string) (*upstream, error) {
	secret, ok := h.d.Keys.Secret(k.ID)
	if !ok {
		return nil, &ConfigError{Msg: "key 不在池里: " + k.ID}
	}
	target, err := buildURL(k.Host, r)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(r.Context(), r.Method, target, bodyReader(body))
	if err != nil {
		return nil, err
	}
	req.Header = transport.CloneHeaders(r.Header)
	req.Header.Set("Authorization", "Bearer "+secret)
	req.Header.Set("X-Request-Id", reqID)
	req.ContentLength = int64(len(body))
	if len(body) == 0 && (r.Method == http.MethodGet || r.Method == http.MethodDelete) {
		req.ContentLength = 0
		req.Body = nil
	}

	t0 := h.d.Now()
	resp, err := h.d.Clients.Do(r.Context(), TransportClass(ep), req)
	if err != nil {
		return nil, err
	}
	up := &upstream{status: resp.StatusCode, header: resp.Header.Clone(), keyID: k.ID, resp: resp}

	isStream := strings.Contains(resp.Header.Get("Content-Type"), "text/event-stream")
	ok2xx := resp.StatusCode >= 200 && resp.StatusCode < 300
	if isStream && ok2xx {
		// 流式：peek 首块确认上游真在吐字，之后直灌（不设总超时，FR-4.4）
		var head bytes.Buffer
		if _, err := readAtLeast(resp.Body, &head, 1); err != nil && err != io.EOF {
			up.body = head.Bytes()
			up.ms = h.d.Now().Sub(t0).Milliseconds()
			_ = resp.Body.Close()
			up.resp = nil
			up.netErr = err
			up.body = nil
			return up, err
		}
		up.stream = true
		up.body = head.Bytes()
		up.ms = h.d.Now().Sub(t0).Milliseconds()
		return up, nil
	}
	// 非流式全缓冲：错误体必须在决定「换不换」之前拿到
	lr := io.LimitReader(resp.Body, h.d.MaxBody)
	b, _ := io.ReadAll(lr)
	_ = resp.Body.Close()
	up.resp = nil
	up.body = b
	up.ms = h.d.Now().Sub(t0).Milliseconds()
	return up, nil
}

// pump 把上游响应写客户端。首字节一旦出去就再不能换 key（FR-3.10）。
func (h *Handler) pump(w http.ResponseWriter, up *upstream) error {
	dst := w.Header()
	for k, vv := range up.header {
		if isHop(k) {
			continue
		}
		for _, v := range vv {
			dst.Add(k, v)
		}
	}
	if up.stream {
		dst.Set("Cache-Control", "no-cache")
		dst.Set("X-Accel-Buffering", "no")
	}
	w.WriteHeader(up.status)
	if up.stream {
		if len(up.body) > 0 {
			if _, err := w.Write(up.body); err != nil {
				return err
			}
		}
		w.(http.Flusher).Flush()
		if up.resp != nil {
			_, err := io.Copy(&flushWriter{w}, up.resp.Body)
			_ = up.resp.Body.Close()
			up.resp = nil
			return err
		}
		return nil
	}
	if len(up.body) > 0 {
		_, err := w.Write(up.body)
		return err
	}
	return nil
}

// onSuccess 记成功侧的池状态与亲和绑定。
func (h *Handler) onSuccess(k *pool.Key, ep pool.Endpoint, up *upstream, model, stickyTask string, r *http.Request) {
	h.d.Pool.NoteSuccess(k.ID)
	if ep == pool.EPVideoCreate && h.d.Affinity != nil && up.body != nil {
		res := ExtractResult(up.body)
		if res.TaskID != "" {
			h.d.Affinity.Bind(res.TaskID, k.ID, model)
		}
		// FR-3.18：建单成功 ⇒ 该号 video_create 端点歇一小段（默认 30s），
		// 下一个建单请求顺位别的号——连发场景同号 10 秒 4 单必撞上游 RPM/
		// 队列满（今天实测 12 次 rate limited (RPM) 全部紧跟连发）。轮询
		// 不受影响（EndpointCooling 按 ep 分维度，EPVideoPoll 无恙）。
		h.d.Pool.RestVideoCreate(k.ID)
	}
	if ep == pool.EPVideoPoll && stickyTask != "" {
		res := ExtractResult(up.body)
		if res.Completed() {
			h.d.Affinity.Release(stickyTask) // FR-5.6 进终态即释放
		}
	}
}

// ---- 记账（FR-8）----

func (h *Handler) recordOK(up *upstream, r *http.Request, ep pool.Endpoint, model, reqID string, attempts int, rotations []string, out Output, taskID string) {
	row := stats.Row{
		ReqID: reqID, KeyID: up.keyID, Endpoint: r.URL.Path, Class: StatsClass(ep), Model: model,
		Status: up.status, Kind: classify.ErrNone, Ms: up.ms, Attempts: attempts,
		RotationFrom: rotations, TaskID: taskID, TS: h.d.Now(),
		ReqSeconds: out.ReqSeconds, SizeTier: pickTier(up, out, ep),
	}
	switch ep {
	case pool.EPImages:
		res := ExtractResult(up.body)
		row.Images = res.URLCount
		if row.Images == 0 {
			row.Images = out.Images
		}
	case pool.EPVideoCreate:
		res := ExtractResult(up.body)
		if res.TaskID != "" {
			row.TaskID = res.TaskID
		}
		if row.SizeTier == "" {
			row.SizeTier = res.SizeTier
		}
		// 建任务阶段不结算金额：只有请求秒（FR-8.6①）
		row.SecEstimated = true
	case pool.EPVideoPoll:
		res := ExtractResult(up.body)
		if res.Completed() && res.RetSeconds > 0 {
			row.RetSeconds = res.RetSeconds
			row.TaskID = firstNonEmpty(row.TaskID, res.TaskID)
			if row.SizeTier == "" {
				row.SizeTier = res.SizeTier
			}
		}
	}
	// 审计行（FR-12.5）：每次客户端调用固定一行，字段自描述可 grep——排障看
	// 这一行就能还原「哪个请求、什么模型、哪把号、多久、试了几次、结算几秒」。
	// key id 不是秘密（sha256 前缀）；req id 与回给客户端的 X-Request-Id 一致。
	videoNote := ""
	switch ep {
	case pool.EPVideoCreate:
		if res := ExtractResult(up.body); res.TaskID != "" {
			videoNote = " task=" + res.TaskID
		}
	case pool.EPVideoPoll:
		if row.RetSeconds > 0 {
			videoNote = fmt.Sprintf(" 结算任务=%s 秒=%d", row.TaskID, row.RetSeconds)
		}
	}
	if h.d.Log != nil {
		h.d.Log(fmt.Sprintf("成功 %s key=%s model=%s HTTP %d %s 尝试=%d 换号=%d req=%s%s",
			r.URL.Path, up.keyID, model, up.status, (time.Duration(up.ms) * time.Millisecond).String(),
			attempts, len(rotations), reqID, videoNote))
	}
	h.record(row)
}

func (h *Handler) recordFail(up *upstream, r *http.Request, ep pool.Endpoint, model, reqID string, attempts int, rotations []string, out Output, taskID string, kind classify.Kind) {
	h.record(stats.Row{
		ReqID: reqID, KeyID: up.keyID, Endpoint: r.URL.Path, Class: StatsClass(ep),
		Model: model, Status: up.status, Kind: kind, Ms: up.ms, Attempts: attempts,
		RotationFrom: rotations, TaskID: taskID, ReqSeconds: out.ReqSeconds, SizeTier: out.SizeTier, TS: h.d.Now(),
	})
	// 事件日志（FR-12.4）：失败请求必须能在日志里查到——今天两次排障全靠
	// state.json 反推，就是缺这一行的教训。key id 不是秘密（sha256 前缀）。
	// 字段与成功行同构（FR-12.5），方便按列 grep。
	if h.d.Log != nil {
		h.d.Log(fmt.Sprintf("失败 %s key=%s model=%s kind=%s HTTP %d %s 尝试=%d 换号=%d req=%s",
			r.URL.Path, up.keyID, model, kind.String(), up.status,
			(time.Duration(up.ms) * time.Millisecond).String(), attempts, len(rotations), reqID))
	}
}

// record 只在「有 key 参与」或「确实失败」时入账：无 key 的本地拒绝由调用方直接记。
func (h *Handler) record(row stats.Row) {
	if h.d.Stats == nil {
		return
	}
	if row.KeyID != "" || row.Kind != classify.ErrNone {
		h.d.Stats.Apply(row)
	}
}

// ---- 小工具 ----

func newReqID() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (u *upstream) closeLater() {
	// 流式响应的 body 由 pump 负责关闭；非流式已读完即关。此处留作显式无操作点，
	// 防止后面有人把 pump 改了却忘了收尾（设计方案 §5 的「所有权交接」注释位）。
}

func (u *upstream) kindBucket() string { return u.kind.String() }

func isIdempotent(method string) bool {
	switch strings.ToUpper(method) {
	case http.MethodGet, http.MethodHead, http.MethodOptions, http.MethodPut, http.MethodDelete:
		return true
	}
	return false
}

func isHop(k string) bool {
	switch http.CanonicalHeaderKey(k) {
	case "Connection", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
		"Transfer-Encoding", "Upgrade", "Keep-Alive", "Content-Length":
		return true
	}
	return false
}

func queryMap(r *http.Request) map[string]string {
	out := map[string]string{}
	for k, v := range r.URL.Query() {
		if len(v) > 0 {
			out[k] = v[0]
		}
	}
	return out
}

// buildURL 拼上游绝对 URL 并保留 query。亲和补过的 model_name 已在 r 上，
// 这里统一从 r.URL 取，避免两套 query 拼装。
func buildURL(host string, r *http.Request) (string, error) {
	u, err := url.Parse(host)
	if err != nil {
		return "", err
	}
	u.Path = strings.TrimSuffix(u.Path, "/") + r.URL.Path
	u.RawQuery = r.URL.RawQuery // withQueryParam 已经重编过 RawQuery，这里不二次拼装
	if u.Scheme == "" {
		u.Scheme = "https"
	}
	return u.String(), nil
}

// withQueryParam 返回一个带补充 query 的请求拷贝（不改原请求）。
func withQueryParam(r *http.Request, k, v string) *http.Request {
	q := r.URL.Query()
	q.Set(k, v)
	nr := *r
	nu := *r.URL
	nu.RawQuery = q.Encode()
	nr.URL = &nu
	return &nr
}

func bodyReader(b []byte) io.Reader {
	if len(b) == 0 {
		return nil
	}
	return bytes.NewReader(b)
}

func taskIDFromPath(p string) string {
	i := strings.LastIndex(strings.TrimRight(p, "/"), "/")
	if i < 0 || i+1 >= len(p) {
		return ""
	}
	tail := p[i+1:]
	if strings.Contains(tail, ".") || len(tail) < 4 {
		return ""
	}
	return tail
}

func firstNonEmpty(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func pickTier(up *upstream, out Output, ep pool.Endpoint) string {
	if out.SizeTier != "" {
		return out.SizeTier
	}
	if ep == pool.EPImages || ep == pool.EPVideoCreate || ep == pool.EPVideoPoll {
		return ExtractResult(up.body).SizeTier
	}
	return ""
}

func readAtLeast(r io.Reader, buf *bytes.Buffer, min int) (int, error) {
	tmp := make([]byte, 4096)
	total := 0
	for total < min {
		n, err := r.Read(tmp)
		if n > 0 {
			buf.Write(tmp[:n])
			total += n
		}
		if err != nil {
			return total, err
		}
	}
	return total, nil
}

// flushWriter 在 copy 时逐块 flush —— SSE 不 flush 就等于把流憋在本地缓冲区。
type flushWriter struct{ w http.ResponseWriter }

func (f flushWriter) Write(p []byte) (int, error) {
	n, err := f.w.Write(p)
	if err == nil && n > 0 {
		f.w.(http.Flusher).Flush()
	}
	return n, err
}

// handleTaskLongPoll 长轮询：挂起直到任务终态或 wait 秒超时（上限 120s）。
// 未知 id 直接 404；已知 id 在后台轮询到终态时经 wake 通道唤醒立即返回。
func (h *Handler) handleTaskLongPoll(w http.ResponseWriter, r *http.Request) {
	tid := strings.TrimPrefix(r.URL.Path, "/proxy/task/")
	if tid == "" || h.d.Facade == nil || h.pl == nil {
		writeProxyError(w, http.StatusNotFound, "proxy_task_unknown", "任务不存在", true)
		return
	}
	// 调用方轮询的是 Agnes 原始 id（自映射）——查表翻译到当前上游任务。
	rec, ok := h.d.Facade.ByUpstream(tid)
	if !ok {
		writeProxyError(w, http.StatusNotFound, "proxy_task_unknown", "任务不存在或已结束", true)
		return
	}
	pid := rec.ProxyID
	waitS := 0
	if q := queryMap(r); q != nil {
		waitS, _ = strconv.Atoi(q["wait"])
	}
	if waitS <= 0 || waitS > 120 {
		waitS = 120
	}
	deadline := h.d.Now().Add(time.Duration(waitS) * time.Second)
	for {
		// 终态（completed/failed）立即返回；否则挂起到超时再给当前最新状态
		st, sok := h.pl.State(pid)
		if sok && st.Terminal && len(st.Body) > 0 {
			w.Header().Set("Content-Type", "application/json")
			w.Header().Set("X-Proxy-Task-State", st.Status)
			_, _ = w.Write(st.Body)
			return
		}
		if !h.d.Now().Before(deadline) {
			if sok && len(st.Body) > 0 {
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("X-Proxy-Task-State", st.Status)
				_, _ = w.Write(st.Body)
				return
			}
			writeProxyError(w, http.StatusRequestTimeout, "proxy_poll_timeout",
				"等待 "+strconv.Itoa(waitS)+" 秒未到终态，请稍后再来（任务仍在追踪中）", true)
			return
		}
		time.Sleep(300 * time.Millisecond)
	}
}
