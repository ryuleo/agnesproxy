package proxy

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

// gateWriter 是首字节闸门（FR-3.10）。
//
// 为什么必须有它：一旦状态码/头部（尤其 SSE 的 text/event-stream）写给了客户端，
// 就再也改不了 —— 此时上游才报错，换 key 重试会让客户端收到「200 + 半截流 + 错误体」
// 的缝合怪。所以「能不能换 key」必须问闸门，不能问配置。
type gateWriter struct {
	w        http.ResponseWriter
	mu       sync.Mutex
	wrote    bool // 首字节已出
	code     int  // 已写状态码
	sse      bool // 已按 SSE 头写（决定 clearSSEHeaders 是否需要）
	hijacked bool
}

func (g *gateWriter) Header() http.Header { return g.w.Header() }

func (g *gateWriter) WriteHeader(code int) {
	g.mu.Lock()
	if !g.wrote {
		g.wrote = true
		g.code = code
		ct := g.w.Header().Get("Content-Type")
		if strings.Contains(ct, "text/event-stream") {
			g.sse = true
		}
	}
	wrote := g.wrote
	g.mu.Unlock()
	if wrote && g.code != code {
		// 重复写状态码：http 会自己 warn，这里只保状态不被覆盖
		return
	}
	g.w.WriteHeader(code)
}

func (g *gateWriter) Write(p []byte) (int, error) {
	g.mu.Lock()
	if !g.wrote {
		g.wrote = true
		if g.code == 0 {
			g.code = http.StatusOK
		}
	}
	g.mu.Unlock()
	return g.w.Write(p)
}

// CanRotate 回答「现在还能不能悄悄换一把 key 重来」。
func (g *gateWriter) CanRotate() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	return !g.wrote
}

// clearSSEHeaders 在「已按流式准备但还没写首字节」时把流式头擦掉，
// 让错误响应回到正常 JSON 形态（FR-4.5；换 key 重试路径必调，
// 参考实现踩过：残留 event-stream 会让客户端把错误体当流解析）。
func (g *gateWriter) clearSSEHeaders() {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.wrote {
		return
	}
	h := g.w.Header()
	h.Del("Content-Type")
	h.Del("Cache-Control")
	h.Del("Connection")
	h.Del("X-Accel-Buffering")
	g.sse = false
}

// Flush 透传（SSE 必须逐块 flush）。
func (g *gateWriter) Flush() {
	if f, ok := g.w.(http.Flusher); ok {
		f.Flush()
	}
}

// ---- 亲和表（FR-5）----

type affEntry struct {
	keyID string
	model string // FR-5.4：查询 URL 必须带 model_name，纯 video_id 只对 mode=text 有效
	at    time.Time
}

// Affinity 是「任务 → key」的粘性表。
//
// 存在的理由：视频/有状态接口的任务 id 只在创建它的 key 上可查（OQ-1 待实测），
// 换 key 查会得到 404/空，表现为「任务凭空消失」。
//
// 纪律（C-7，参考实现踩过的事故）：**Lookup 命中不等于可以直接用**。
// 命中后必须再交 Pool.PickByID 走一次健康判据 —— 否则被标死的 key 会被永久粘住，
// 每个请求都白打一次必 401 的探测。
type Affinity struct {
	mu      sync.Mutex
	m       map[string]affEntry
	ttl     time.Duration
	cap     int
	now     func() time.Time
	enabled bool
}

func NewAffinity(enabled bool, ttl time.Duration, capacity int) *Affinity {
	if capacity <= 0 {
		capacity = 1000
	}
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	return &Affinity{m: map[string]affEntry{}, ttl: ttl, cap: capacity, now: time.Now, enabled: enabled}
}

func (a *Affinity) SetClock(f func() time.Time) {
	a.mu.Lock()
	a.now = f
	a.mu.Unlock()
}

// Bind 记录任务归属。enabled=false（FR-5.3 关掉亲和）时是空操作。
func (a *Affinity) Bind(taskID, keyID, model string) {
	if a == nil || !a.enabled || taskID == "" || keyID == "" {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	a.m[taskID] = affEntry{keyID: keyID, model: model, at: a.now()}
	a.evictLocked()
}

// Lookup 返回粘到的 key（仍需 PickByID 复判健康）。
func (a *Affinity) Lookup(taskID string) (keyID, model string, ok bool) {
	if a == nil || !a.enabled || taskID == "" {
		return "", "", false
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	e, ok := a.m[taskID]
	if !ok {
		return "", "", false
	}
	if a.now().Sub(e.at) > a.ttl {
		delete(a.m, taskID)
		return "", "", false
	}
	return e.keyID, e.model, true
}

// Release 在任务进终态后解绑（FR-5.6），腾出表位。
func (a *Affinity) Release(taskID string) {
	if a == nil {
		return
	}
	a.mu.Lock()
	delete(a.m, taskID)
	a.mu.Unlock()
}

func (a *Affinity) evictLocked() {
	if len(a.m) <= a.cap {
		return
	}
	// 按最旧淘汰（不用堆：cap 只有 1000 量级，O(n) 足够且可读）
	for len(a.m) > a.cap {
		var oldest string
		var at time.Time
		for id, e := range a.m {
			if oldest == "" || e.at.Before(at) {
				oldest, at = id, e.at
			}
		}
		delete(a.m, oldest)
	}
}

// Snapshot 给 state.json 落盘用（persist=true 时；v1 默认 false，FR-5.3）。
func (a *Affinity) Snapshot() map[string]string {
	if a == nil {
		return nil
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	if !a.enabled || len(a.m) == 0 {
		return nil
	}
	out := make(map[string]string, len(a.m))
	for id, e := range a.m {
		out[id] = e.keyID + "|" + e.model
	}
	return out
}

// Load 回填（只回填还在 TTL 内的）。
func (a *Affinity) Load(m map[string]string) {
	if a == nil || len(m) == 0 {
		return
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	for id, v := range m {
		key, model, found := strings.Cut(v, "|")
		if !found || key == "" {
			continue
		}
		a.m[id] = affEntry{keyID: key, model: model, at: a.now()}
	}
	a.evictLocked()
}
