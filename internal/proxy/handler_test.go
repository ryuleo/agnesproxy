package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
	"agnesproxy/internal/transport"
)

// fakeUpstream 是可编程假上游。脚本**按命中顺序**逐条消费（不按 key），
// 因为「先命中哪把 key」由 pool 的付费优先 + LRU 决定，测试不得依赖它。
// 每条形如 "429" 或 "200:{...body...}"。脚本用完即循环返回最后一条。
type fakeUpstream struct {
	mu     sync.Mutex
	script []string
	hits   int
	auths  []string // 依次记录被命中的 key 明文（测试用 IDOf 反查）
	paths  []string
	hang   time.Duration // >0 时每次响应前睡这么久（测超时矩阵）
}

func newFake(script ...string) *fakeUpstream {
	return &fakeUpstream{script: script}
}

func (f *fakeUpstream) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	auth := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")
	f.mu.Lock()
	i := f.hits
	if i >= len(f.script) {
		i = len(f.script) - 1
	}
	if i < 0 {
		i = 0
	}
	tok := f.script[i]
	f.hits++
	f.auths = append(f.auths, auth)
	f.paths = append(f.paths, r.URL.Path+"?"+r.URL.RawQuery)
	hang := f.hang
	f.mu.Unlock()

	code := 200
	body := tok
	if j := strings.Index(tok, ":"); j >= 0 {
		fmt.Sscanf(tok[:j], "%d", &code)
		body = tok[j+1:]
	} else {
		fmt.Sscanf(tok, "%d", &code)
		body = ""
	}
	if body == "" {
		body = `{"ok":true}`
	}
	if hang > 0 {
		time.Sleep(hang)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_, _ = io.WriteString(w, body)
}

// hitIDs 返回被命中的 key id 序列。
func (f *fakeUpstream) hitIDs() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]string, 0, len(f.auths))
	for _, a := range f.auths {
		out = append(out, keys.IDOf(a))
	}
	return out
}

func (f *fakeUpstream) hitCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.hits
}

func (f *fakeUpstream) seenPaths() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

// newTestHandler 用真实 keys.Pool（临时 key.txt 解析）+ 真实 pool/stats/transport 装配。
func newTestHandler(t *testing.T, secrets []string, srv *httptest.Server) (*Handler, *pool.Pool, *stats.Engine, *keys.Pool) {
	t.Helper()
	var lines []string
	for _, s := range secrets {
		lines = append(lines, s+"@"+srv.URL)
	}
	kf := t.TempDir() + "/key.txt"
	if err := os.WriteFile(kf, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kp, err := parseRowsFile(kf)
	if err != nil {
		t.Fatal(err)
	}
	if len(kp.Keys()) != len(secrets) {
		t.Fatalf("测试 key 被 Allowed 过滤：得到 %d 把，期望 %d（假 key 必须用国际站 host）", len(kp.Keys()), len(secrets))
	}
	host := map[string]string{}
	paid := map[string]bool{}
	for _, k := range kp.Keys() {
		host[k.ID], paid[k.ID] = k.Host, k.Paid
	}
	pp := pool.New(pool.Config{Soft: 30 * time.Second, Hard: 18000 * time.Second, Model: 600 * time.Second, Threshold: 3},
		kp.IDs(), func(id string) string { return host[id] }, func(id string) bool { return paid[id] })
	// 单价表给已知值：测试验的是记账链路，不是价格真值（价格由 config_test 锁死）
	pr := &stats.PricingTable{
		VideoPerSec: map[string]float64{"720P": 0.15, "1080P": 0.25, "1K": 0.25, "2K": 0.35},
		FlashPerSec: 0,
		ImagePer1k:  map[string]float64{"1K": 70, "2K": 120, "3K": 140, "4K": 160},
		Src:         "test",
	}
	s := stats.New(pr, 100)
	cl := transport.New(transport.Params{Connect: 5 * time.Second, Idle: 60 * time.Second, Headers: map[transport.Class]time.Duration{
		transport.Chat: 60 * time.Second, transport.Images: 180 * time.Second, transport.VideoCreate: 60 * time.Second,
		transport.VideoPoll: 30 * time.Second, transport.Other: 120 * time.Second,
	}, PoolSize: 16})
	h := NewHandler(Deps{
		Keys: kp, Pool: pp, Stats: s, Clients: cl,
		Affinity: NewAffinity(true, time.Hour, 100),
		Now:      time.Now,
	})
	t.Cleanup(func() { cl.CloseIdleConnections() })
	return h, pp, s, kp
}

func do(h http.Handler, method, path string, body string, hdr map[string]string) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != "" {
		rd = strings.NewReader(body)
	}
	r := httptest.NewRequest(method, path, rd)
	for k, v := range hdr {
		r.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	h.ServeHTTP(w, r)
	return w
}

func idOf(secret string) string { return keys.IDOf(secret) }

// totalReqs = 各 key Total 之和（不含被换掉的尝试）。
func totalReqs(v stats.View) int {
	var n int
	for _, k := range v.PerKey {
		n += k.Total
	}
	return n
}

// ④-A：第一把 429 → 换第二把成功（429 属 Rotatable，FR-3.1/3.7）。
func TestRotateOnRateLimit(t *testing.T) {
	f := newFake("429", "200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pp, st, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/chat/completions", `{"model":"agnes-2.0-flash","messages":[]}`, nil)
	if w.Code != 200 {
		t.Fatalf("want 200 after rotate, got %d body=%s", w.Code, w.Body.String())
	}
	ids := f.hitIDs()
	if len(ids) != 2 || ids[0] == ids[1] {
		t.Fatalf("应恰好换了一把：%v", ids)
	}
	if pp.Healthy(ids[0], pool.EPChat, "") {
		t.Error("429 的 key 应进冷却")
	}
	if !pp.Healthy(ids[1], pool.EPChat, "") {
		t.Error("成功的 key 必须健康")
	}
	v := st.Snapshot()
	if got := totalReqs(v); got != 1 {
		t.Errorf("总数应为 1（被换掉的 key 不得进总数，FR-3.9），实际 %d", got)
	}
	if v.PerKey[ids[0]].Fail != 1 {
		t.Errorf("首把的失败桶应为 1，实际 %+v", v.PerKey[ids[0]])
	}
	if v.PerKey[ids[1]].Total != 1 || v.PerKey[ids[1]].Success != 1 {
		t.Errorf("终把应记 Total=1/Success=1，实际 %+v", v.PerKey[ids[1]])
	}
}

// ④-B：401 首次即标死并换把（FR-3.2/6.x）。
func TestAuthInvalidMarksDeadAndRotates(t *testing.T) {
	f := newFake("401", "200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pp, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	if w := do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil); w.Code != 200 {
		t.Fatalf("want 200, got %d", w.Code)
	}
	dead := f.hitIDs()[0]
	if pp.Healthy(dead, pool.EPChat, "") {
		t.Error("401 首次即标死，不得只冷却")
	}
	// 第二个请求不得再撞死号（白打一次必 401 的探测）
	f2 := newFake("200")
	_ = f2
	before := f.hitCount()
	do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil)
	if f.hitCount()-before != 1 {
		t.Errorf("第二请求应只打一次（跳过死号），实际 %d", f.hitCount()-before)
	}
	if ids := f.hitIDs(); ids[len(ids)-1] == dead {
		t.Error("标死的 key 又被选中了")
	}
}

// ④-C：chat 的 5xx 不换 key —— 文本侧 5xx 多为上游整体抖动，换号只会放大失败
// （参考实现实测：一次 5xx 换号被打成 9 次）。产出型端点的换号见下面三组。
func TestUpstream5xxNeverRotates(t *testing.T) {
	body := `{"error":{"message":"bad gateway","type":"server_error"}}`
	f := newFake("503:" + body)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, st, _ := newTestHandler(t, []string{"sk-a", "sk-b", "sk-c"}, srv)

	w := do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil)
	if w.Code != 503 {
		t.Fatalf("5xx 必须原样透传 503，got %d body=%s", w.Code, w.Body.String())
	}
	if w.Body.String() != body {
		t.Errorf("上游原文被改：got %q want %q", w.Body.String(), body)
	}
	if f.hitCount() != 1 {
		t.Errorf("5xx 不得换 key，应只打 1 次，实际 %d", f.hitCount())
	}
	if v := st.Snapshot(); v.PerKey[f.hitIDs()[0]].Fail != 1 {
		t.Errorf("5xx 失败要落进该 key 的失败桶：%+v", v.PerKey)
	}
}

// ④-D：非幂等端点（images）读超时/传输错不得换 key 重打（FR-3.4 重复计费）。
func TestNonIdempotentNoTransportRetry(t *testing.T) {
	// 脚本只给一条 200：若代理对非幂等请求重试，命中次数会 >1
	f := newFake("200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/images/generations", `{"model":"agnes-image-2.5-flash","prompt":"p","size":"1K","n":1}`, nil)
	if w.Code != 200 {
		t.Fatalf("want 200, got %d %s", w.Code, w.Body.String())
	}
	if f.hitCount() != 1 {
		t.Errorf("单次成功不该产生多次上游命中：%d", f.hitCount())
	}

	// 传输失败：打一个已关闭的端口 ⇒ 非幂等必须一次都不重试
	dead := httptest.NewServer(newFake("200"))
	deadURL := dead.URL
	dead.Close()
	var lines []string
	for _, s := range []string{"sk-a", "sk-b"} {
		lines = append(lines, s+"@"+deadURL)
	}
	kf := t.TempDir() + "/key.txt"
	if err := os.WriteFile(kf, []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	kp, err := parseRowsFile(kf)
	if err != nil {
		t.Fatal(err)
	}
	host := map[string]string{}
	paid := map[string]bool{}
	for _, k := range kp.Keys() {
		host[k.ID], paid[k.ID] = k.Host, k.Paid
	}
	pp := pool.New(pool.Config{Soft: 30 * time.Second, Hard: 18000 * time.Second, Model: 600 * time.Second, Threshold: 3},
		kp.IDs(), func(id string) string { return host[id] }, func(id string) bool { return paid[id] })
	cl := transport.New(transport.Params{Connect: 300 * time.Millisecond, Idle: time.Second, Headers: map[transport.Class]time.Duration{transport.Images: time.Second}})
	h2 := NewHandler(Deps{Keys: kp, Pool: pp, Stats: stats.New(nil, 10), Clients: cl, Affinity: NewAffinity(true, time.Hour, 10), Now: time.Now})

	w2 := do(h2, "POST", "/v1/images/generations", `{"model":"m","prompt":"p"}`, nil)
	if w2.Code == http.StatusOK {
		t.Fatal("打不通却成功？")
	}
	// 池里的 key 不得因为连不上而被罚（不罚抖动，FR-6.x）
	for _, id := range pp.List() {
		if id.State != pool.StateOK {
			t.Errorf("传输失败不该罚 key（不罚抖动）：%s -> %s %q", id.ID, id.State, id.Reason)
		}
	}
}

// ④-C2：出图收 5xx ⇒ 同一请求内直接换下一把（用户 m06387），客户端只看到成功。
func TestUpstream5xxOnImagesRotatesToNextKey(t *testing.T) {
	ok := `{"data":[{"url":"http://x/a.png"}]}`
	f := newFake(`503:{"error":{"message":"upstream busy"}}`, "200:"+ok)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pl, st, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/images/generations", `{"model":"m","prompt":"p"}`, nil)
	if w.Code != 200 {
		t.Fatalf("第二把号是好的，客户端不该看到失败：got %d body=%s", w.Code, w.Body.String())
	}
	if f.hitCount() != 2 {
		t.Errorf("应打两次上游（第一把 5xx、第二把成功），实际 %d", f.hitCount())
	}
	// 统计归位（FR-3.9）：换号打两次上游，客户端侧只算 **1 次请求**，
	// 失败只进被换掉那把自己的桶，分类计数也不翻倍。
	ids := f.hitIDs()
	v := st.Snapshot()
	if v.Day.Count != 1 {
		t.Errorf("同请求换号不得让客户端侧计数翻倍：day.count=%d", v.Day.Count)
	}
	if v.Day.ByClass["images"] != 1 {
		t.Errorf("by_class[images] 应为 1，实际 %d（%v）", v.Day.ByClass["images"], v.Day.ByClass)
	}
	if c := v.PerKey[ids[0]]; c.Fail < 1 {
		t.Errorf("被换掉的那把要记进自己的失败桶，got %+v", c)
	}
	// 失败那把在该端点类上必须已被顺位（FR-3.14），下一次出图不再撞它
	if pl.Healthy(ids[0], pool.EPImages, "") {
		t.Errorf("5xx 的那把号在 images 类上应进冷却，下一张单不该再选它")
	}
	// 文本侧不受牵连（按维度隔离）
	if !pl.Healthy(ids[0], pool.EPChat, "") {
		t.Errorf("images 的 5xx 不该把该号在 chat 类上冻住")
	}
}

// ④-C3：视频建单 5xx **但响应体已带 video_id** ⇒ 不换号重打（会多建一单多扣一次）。
func TestUpstream5xxWithTaskIDDoesNotRotate(t *testing.T) {
	f := newFake(`503:{"video_id":"vid-9","status":"pending"}`)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-a", "sk-b", "sk-c"}, srv)

	w := do(h, "POST", "/v1/videos", `{"model":"m","prompt":"p"}`, nil)
	if w.Code != 503 {
		t.Fatalf("want 503 透传，got %d", w.Code)
	}
	if f.hitCount() != 1 {
		t.Errorf("响应里已有 task_id，绝不重放（重复建单=重复扣费），实际打了 %d 次", f.hitCount())
	}
}

// ④-C4：整池都 5xx ⇒ 打到池大小为止，最后把上游原文透出去（FR-3.8 / 用户 m06409
// 「除非全部拥堵才能暴露给外部」）。
func TestUpstream5xxExhaustsPoolThenPassesThrough(t *testing.T) {
	last := `{"error":{"message":"all busy 2"}}`
	f := newFake(`503:{"error":{"message":"all busy 1"}}`, "503:"+last)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pl, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/videos", `{"model":"m","prompt":"p"}`, nil)
	if w.Code != 503 {
		t.Fatalf("want 503，got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "all busy") {
		t.Errorf("必须透传上游原文，不包装成 503 自造文案：got %q", w.Body.String())
	}
	if got, want := f.hitCount(), pl.Size(); got != want {
		t.Errorf("换 key 上限=池大小（FR-3.7），got %d want %d", got, want)
	}
}

// ④-C5：轮询的 5xx 不换号 —— 任务建在哪把号就只能问谁，换号只会问出个 404。
func TestUpstream5xxOnPollDoesNotRotate(t *testing.T) {
	f := newFake(`503:{"error":{"message":"busy"}}`)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-a", "sk-b", "sk-c"}, srv)

	w := do(h, "GET", "/agnesapi?video_id=vid-1&model_name=m", "", nil)
	if w.Code != 503 {
		t.Fatalf("want 503，got %d", w.Code)
	}
	if f.hitCount() != 1 {
		t.Errorf("轮询不得换号，实际打了 %d 次", f.hitCount())
	}
}

// ④-E：池耗尽（两把都 429）→ 透传最后一把的上游原文，不包装 503（FR-3.8）。
func TestExhaustedPassthrough(t *testing.T) {
	body := `{"error":{"message":"upstream rate limited","type":"rate_limit_error"}}`
	f := newFake("429:"+body, "429:"+body)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil)
	if w.Code != 429 {
		t.Fatalf("want 429 passthrough, got %d", w.Code)
	}
	if w.Body.String() != body {
		t.Errorf("耗尽时必须原样透传上游 body，got %q", w.Body.String())
	}
	if f.hitCount() != 2 {
		t.Errorf("换 key 上限=池大小，应恰好打 2 次，实际 %d", f.hitCount())
	}
}

// ④-F：一把可用都没有 → 本地 502 带原因（FR-2.6：静默失败最难排）。
func TestNoAvailableKeyLocalError(t *testing.T) {
	f := newFake("200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pp, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	if !pp.SetDisabled(idOf("sk-a"), true, "手工禁用") {
		t.Fatal("SetDisabled 未生效")
	}

	w := do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil)
	if w.Code != http.StatusBadGateway {
		t.Fatalf("want 502, got %d", w.Code)
	}
	var pb proxyErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &pb); err != nil {
		t.Fatalf("本地错误必须是 JSON 封套: %v (%s)", err, w.Body.String())
	}
	if pb.Code != "proxy_no_available_key" {
		t.Errorf("want proxy_no_available_key, got %q", pb.Code)
	}
	if pb.Hint == "" {
		t.Error("本地错误必须带 hint")
	}
	if f.hitCount() != 0 {
		t.Error("无可用 key 时不得打上游")
	}
}

// ④-G：视频亲和 —— 创建绑 key，轮询粘回同一 key，且漏传 model_name 时补齐并告知（FR-5.1/5.4）。
func TestVideoAffinitySticky(t *testing.T) {
	f := newFake(
		`200:{"video_id":"vid-1","status":"queued"}`,                                         // 创建
		`200:{"video_id":"vid-1","status":"completed","url":"http://x/y.mp4","seconds":"4"}`, // 轮询
	)
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)

	w := do(h, "POST", "/v1/videos", `{"model":"agnes-video-2.5-flash","prompt":"p","seconds":"5"}`, nil)
	if w.Code != 200 {
		t.Fatalf("create failed: %d %s", w.Code, w.Body.String())
	}
	created := f.hitIDs()[0]
	if _, _, ok := h.d.Affinity.Lookup("vid-1"); !ok {
		t.Fatal("创建成功后必须绑定 video_id → key")
	}

	w2 := do(h, "GET", "/agnesapi?video_id=vid-1", "", nil)
	if w2.Code != 200 {
		t.Fatalf("poll failed: %d", w2.Code)
	}
	if got := f.hitIDs()[1]; got != created {
		t.Errorf("轮询必须粘创建时的 key：want %s got %s", created, got)
	}
	if n := w2.Header().Get("X-Proxy-Notice"); n == "" {
		t.Error("补齐 model_name 必须显式告知（FR-5.4，不得悄悄改）")
	}
	if p := f.seenPaths()[1]; !strings.Contains(p, "model_name=agnes-video-2.5-flash") {
		t.Errorf("出站 query 未补齐 model_name: %q", p)
	}
	// 终态即释放（FR-5.6）
	if _, _, ok := h.d.Affinity.Lookup("vid-1"); ok {
		t.Error("completed 后亲和绑定必须释放")
	}
}

// ④-H：亲和的 key 标死后不得继续粘（C-7 回归锁 —— 参考实现为此出过事故）。
func TestStickyCannotBypassHealth(t *testing.T) {
	f := newFake("200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pp, _, _ := newTestHandler(t, []string{"sk-a", "sk-b"}, srv)
	tid := "vid-dead"
	dead := idOf("sk-a")
	h.d.Affinity.Bind(tid, dead, "agnes-video-2.5-flash")
	pp.ApplyResult(dead, classify.Result{Kind: classify.ErrAuthInvalid, Reason: "test"}, pool.EPVideoPoll, "agnes-video-2.5-flash")
	if pp.Healthy(dead, pool.EPVideoPoll, "agnes-video-2.5-flash") {
		t.Fatal("前提不成立：A 应已标死")
	}

	w := do(h, "GET", "/agnesapi?video_id="+tid+"&model_name=agnes-video-2.5-flash", "", nil)
	if w.Code != 200 {
		t.Fatalf("want 200 got %d", w.Code)
	}
	if f.hitIDs()[0] == dead {
		t.Error("标死的 key 被粘住了 —— 每个轮询都会白打一次必 401 的探测")
	}
	if _, _, ok := h.d.Affinity.Lookup(tid); ok {
		t.Error("粘到的 key 已不可用，必须解绑")
	}
}

// ⑤：并发 -race。闸门 + 池 + 统计三处共享态必须无竞态。
func TestConcurrentThroughRace(t *testing.T) {
	f := newFake("200")
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, _, st, _ := newTestHandler(t, []string{"sk-a", "sk-b", "sk-c"}, srv)
	h.d.GlobalConc = 8

	var wg sync.WaitGroup
	for i := 0; i < 64; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			w := do(h, "POST", "/v1/chat/completions", fmt.Sprintf(`{"model":"m%d"}`, i%3), nil)
			if w.Code != 200 {
				t.Errorf("req %d got %d %s", i, w.Code, w.Body.String())
			}
		}(i)
	}
	wg.Wait()
	if got := totalReqs(st.Snapshot()); got != 64 {
		t.Errorf("并发下总数丢失：want 64 got %d", got)
	}
	if h.InFlight() != 0 {
		t.Errorf("并发结束后 in-flight 未归零：%d（FR-4.7 try/finally 失守）", h.InFlight())
	}
}

// ⑥：闸门。上限 1 + 排队超时必须返回本地 503 proxy_queue_timeout（FR-7.2）。
func TestGateQueueTimeout(t *testing.T) {
	block := make(chan struct{})
	f := &fakeUpstream{script: []string{"200"}, hang: 0}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block // 占住第一个请求，直到测试关掉闸门
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()

	h, _, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	h.d.GlobalConc = 1
	h.d.QueueWait = 150 * time.Millisecond
	h.sem = make(chan struct{}, 1)

	first := httptest.NewRecorder()
	done := make(chan struct{})
	go func() {
		h.ServeHTTP(first, httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
		close(done)
	}()
	time.Sleep(80 * time.Millisecond) // 让第一个占住闸门

	w := do(h, "POST", "/v1/chat/completions", `{"model":"m"}`, nil)
	if w.Code != http.StatusServiceUnavailable {
		close(block)
		<-done
		t.Fatalf("want 503 queue timeout, got %d", w.Code)
	}
	var pb proxyErrorBody
	if err := json.Unmarshal(w.Body.Bytes(), &pb); err != nil || pb.Code != "proxy_queue_timeout" {
		close(block)
		<-done
		t.Errorf("want proxy_queue_timeout, got %+v %s", pb, w.Body.String())
	}
	close(block)
	<-done
	if h.InFlight() != 0 {
		t.Errorf("排队超时后计数未归零：%d", h.InFlight())
	}
	if got := f.hitCount(); got != 1 {
		t.Errorf("排队超时不得让上游白打：want 1 got %d", got)
	}
}

// ⑥-B：超时矩阵 —— images 档头超时到点必须回本地错误，且不罚 key（FR-4.4/3.4）。
func TestImagesTimeoutNoPenalty(t *testing.T) {
	f := &fakeUpstream{script: []string{"200"}, hang: 400 * time.Millisecond}
	srv := httptest.NewServer(f)
	defer srv.Close()
	h, pp, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	cl := transport.New(transport.Params{Connect: 200 * time.Millisecond, Idle: time.Second,
		Headers: map[transport.Class]time.Duration{transport.Images: 100 * time.Millisecond}})
	h.d.Clients = cl
	defer cl.CloseIdleConnections()

	w := do(h, "POST", "/v1/images/generations", `{"model":"agnes-image-2.5-flash","prompt":"p"}`, nil)
	if w.Code == http.StatusOK {
		t.Fatal("上游拖 400ms、头超时 100ms，不可能成功")
	}
	for _, k := range pp.List() {
		if k.State != pool.StateOK {
			t.Errorf("超时不得罚 key（超时≠key 坏，FR-3.4）：%s -> %s", k.ID, k.State)
		}
	}
	if h.InFlight() != 0 {
		t.Errorf("超时后 in-flight 未归零：%d", h.InFlight())
	}
}

// ⑦：并发峰值。峰值要能回答「离 64 的上限还有多远」，所以必须记住历史最大值，
// 且在并发结束后**不回退**（瞬时值归零是正常的）。
func TestInFlightPeakAndLimit(t *testing.T) {
	block := make(chan struct{})
	f := &fakeUpstream{script: []string{"200", "200", "200"}}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()

	h, _, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	if got := h.Limit(); got != 64 {
		t.Fatalf("默认并发上限应为 64，实得 %d", got)
	}

	const n = 3
	var wg sync.WaitGroup
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
		}()
	}
	// 等三个都进到 in-flight（上游被 block 卡住）
	deadline := time.Now().Add(2 * time.Second)
	for h.InFlight() < n && time.Now().Before(deadline) {
		time.Sleep(10 * time.Millisecond)
	}
	if got := h.InFlight(); got != n {
		close(block)
		wg.Wait()
		t.Fatalf("并发计数应为 %d，实得 %d", n, got)
	}
	if got := h.Peak(); got != n {
		close(block)
		wg.Wait()
		t.Fatalf("峰值应为 %d，实得 %d", n, got)
	}
	close(block)
	wg.Wait()
	if got := h.InFlight(); got != 0 {
		t.Errorf("并发结束后 in-flight 未归零：%d", got)
	}
	if got := h.Peak(); got != n {
		t.Errorf("峰值不该随并发结束而回退：want %d got %d", n, got)
	}
}

// FR-7.5：并发必须拆成「执行中」与「排队中」。
// 这条同时把老口径的坑钉死：in_flight 含排队，**可以大于闸门上限**，
// 面板拿它除以限上色就会在闸门没满时误报「挤爆」。
func TestConcSplitsActiveAndQueued(t *testing.T) {
	block := make(chan struct{})
	f := newFake("200", "200")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()

	h, _, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	d := h.d
	d.GlobalConc = 1 // 闸门只留 1 格：第二个请求必然进排队
	h2 := NewHandler(d)

	var wg sync.WaitGroup
	req := func() {
		wg.Add(1)
		go func() {
			defer wg.Done()
			h2.ServeHTTP(httptest.NewRecorder(),
				httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
		}()
	}
	req()
	waitFor(t, 2*time.Second, func() bool { return h2.Active() == 1 })
	if got := h2.Queued(); got != 0 {
		close(block)
		t.Fatalf("只有一个请求时不该有排队，实得 %d", got)
	}

	req() // 闸门已被占住 ⇒ 这个进排队
	waitFor(t, 2*time.Second, func() bool { return h2.Queued() == 1 })
	if got := h2.Active(); got != 1 {
		t.Errorf("执行中应恒为 1（闸门上限），实得 %d", got)
	}
	if got := h2.InFlight(); got != 2 {
		t.Errorf("in_flight 应是执行+排队=2，实得 %d", got)
	}
	if got := h2.Limit(); got != 1 || h2.InFlight() <= h2.Limit() {
		t.Errorf("这条要证明 in_flight 能超过上限：in=%d limit=%d", h2.InFlight(), got)
	}
	if got := h2.PeakActive(); got != 1 {
		t.Errorf("执行峰值只能是 1（闸门就 1 格），实得 %d", got)
	}
	if got := h2.Peak(); got != 2 {
		t.Errorf("含排队的峰值应为 2，实得 %d", got)
	}

	close(block)
	wg.Wait()
	for _, f := range []func() int{h2.Active, h2.Queued, h2.InFlight} {
		if got := f(); got != 0 {
			t.Errorf("全部结束后计数未归零：%d（giveUp/finish 配对失守）", got)
		}
	}
	if got, gotA := h2.Peak(), h2.PeakActive(); got != 2 || gotA == 0 {
		t.Errorf("峰值不得随并发结束而回退：peak=%d activePeak=%d", got, gotA)
	}
}

// 排队超时被拒时必须只退 queued、绝不误伤 active（否则面板显示「执行 -1」）。
func TestConcQueueTimeoutReturnsQueuedOnly(t *testing.T) {
	block := make(chan struct{})
	f := newFake("200", "200")
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-block
		f.ServeHTTP(w, r)
	}))
	defer srv.Close()

	h, _, _, _ := newTestHandler(t, []string{"sk-a"}, srv)
	d := h.d
	d.GlobalConc = 1
	d.QueueWait = 100 * time.Millisecond
	h2 := NewHandler(d)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		h2.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest("POST", "/v1/chat/completions", strings.NewReader(`{"model":"m"}`)))
	}()
	waitFor(t, 2*time.Second, func() bool { return h2.Active() == 1 })

	w := do(h2, "POST", "/v1/chat/completions", `{"model":"m"}`, nil) // 排队 100ms 后被拒
	if w.Code != http.StatusServiceUnavailable {
		close(block)
		t.Fatalf("排队超时应 503，实得 %d", w.Code)
	}
	if got := h2.Active(); got != 1 {
		t.Errorf("被拒的请求从未拿令牌，不得动 active：实得 %d", got)
	}
	if got := h2.Queued(); got != 0 {
		t.Errorf("被拒后排队计数应归零，实得 %d", got)
	}
	close(block)
	wg.Wait()
	if got := h2.InFlight(); got != 0 {
		t.Errorf("收尾后 in_flight 未归零：%d", got)
	}
}

func waitFor(t *testing.T, d time.Duration, ok func() bool) {
	t.Helper()
	deadline := time.Now().Add(d)
	for time.Now().Before(deadline) {
		if ok() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", d)
}

// parseRowsFile 测试辅助：文件行集合 → 池（key.txt 已退役，行集合来自解密块；测试沿用文件形态最直观）。
func parseRowsFile(path string) (*keys.Pool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return keys.ParseRows(b)
}

// FR-4.13：轮询 404（route_config_error）必须可换号——跨 key 不可查（OQ-1 实测），
// 孤儿轮询靠它沿顺序找到建单号；同请求对 chat 仍不可换（404 = 调用方配置错）。
func TestPoll404RotatableButChatNot(t *testing.T) {
	h := &Handler{}
	if !h.rotatable(classify.ErrRouteConfig, pool.EPVideoPoll, nil) {
		t.Fatal("轮询 404 应可换号（FR-4.13）")
	}
	if h.rotatable(classify.ErrRouteConfig, pool.EPChat, nil) {
		t.Fatal("chat 的 404 仍不可换号（FR-3.2：调用方配置错）")
	}
}
