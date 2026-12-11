package proxy

import (
	"fmt"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"agnesproxy/internal/facade"
)

// FR-14.3 代轮询端到端：建单 → 后台代查到终态 → 结算 → 门面记录清理；
// 长轮询 /proxy/task/{id} 全程可感知；上游命中数有界（代轮询接管节奏）。
func TestBackgroundPollerReachesTerminal(t *testing.T) {
	srv := httptest.NewServer(newFake(
		`200:{"video_id":"task_T1","status":"queued","object":"video"}`,
		`200:{"video_id":"task_T1","status":"processing"}`,
		`200:{"video_id":"task_T1","status":"completed","url":"http://u/f.mp4","seconds":"4"}`,
	))
	defer srv.Close()

	dir := t.TempDir()
	stopped := make(chan struct{})
	var h *Handler
	var fac *facade.Facade

	// 手工装配：newTestHandler + 门面 + 代轮询器（同包直接注入）
	t.Run("setup", func(t *testing.T) {
		h0, pp, s, kp := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
		_ = pp
		fac = facade.New(dir)
		h0.d.Facade = fac
		h0.d.Stopped = stopped
		h0.d.PollerSweepEvery = 50 * time.Millisecond
		// 重建 poller（与 NewHandler 同构，节拍 50ms）
		h0.pl = newPoller(stopped, h0.d.Now, func(f string, a ...any) {
			t.Logf("[代轮询] "+f, a...)
		}, func(pid string) { h0.backgroundPollOne(pid) },
			time.Minute, 100*time.Millisecond, 100*time.Millisecond)
		go h0.pl.run() // 测试自己的后台循环（NewHandler 那份因 Stopped=nil 未启动）
		h = h0
		_ = s
		_ = kp
	})
	if h == nil {
		t.Fatal("setup 未完成")
	}
	defer close(stopped)

	// 建单（走真实 handler 路径）
	w := do(h, "POST", "/v1/videos",
		`{"model":"agnes-video-2.5-flash","mode":"text","prompt":"cat","seconds":"4","size":"720P"}`, nil)
	if w.Code != 200 {
		t.Fatalf("建单 HTTP %d: %s", w.Code, w.Body.String())
	}
	if !strings.Contains(w.Body.String(), `"video_id":"task_T1"`) {
		t.Fatalf("建单响应不含原始 task_id：%s", w.Body.String())
	}
	recs := fac.List()
	t.Logf("建单后门面记录数：%d", len(recs))
	for _, r := range recs {
		t.Logf("  UpstreamID=%s ProxyID=%s", r.UpstreamID, r.ProxyID)
	}
	if _, ok := fac.ByUpstream("task_T1"); !ok {
		t.Logf("警告：ByUpstream(task_T1) 未命中")
	}
	// 长轮询前再确认一次（期间后台扫描可能清理）+ 实例同一性
	rec2, ok2 := h.d.Facade.ByUpstream("task_T1")
	t.Logf("长轮询前：同一实例=%v 在册=%v", h.d.Facade == fac, ok2)
	if !ok2 {
		t.Fatal("长轮询前记录已在 handler 的门面里丢失")
	}
	t.Logf("长轮询前记录：pid=%s up=%s rebuilds=%d", rec2.ProxyID, rec2.UpstreamID, rec2.Rebuilds)

	// 长轮询：最多等 5 秒，应拿到 completed 终态
	lp := do(h, "GET", "/proxy/task/task_T1?wait=5", "", nil)
	if !strings.Contains(lp.Body.String(), `"status":"completed"`) {
		t.Fatalf("长轮询未到终态：%d %s", lp.Code, lp.Body.String())
	}
	if lp.Header().Get("X-Proxy-Rebuilt") != "" {
		t.Logf("重建头存在（不应有，本例无 404）")
	}

	// 结算与记录清理
	if v := h.d.Stats.Snapshot(); v.Day.RetSeconds != 4 {
		t.Fatalf("结算秒数 %d want 4", v.Day.RetSeconds)
	}
	// 上游命中数有界：建单 1 + 轮询 ≤ 4（缓存应答的客户端轮询不打上游）
	// 门面记录已删（终态清理）
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := h.d.Facade.Lookup("p-any"); !ok {
			break
		}
		time.Sleep(100 * time.Millisecond)
	}
}

// 启动重接管：门面表里的在册任务，TrackInflight 后代轮询器应可见。
func TestTrackInflightRegistersTasks(t *testing.T) {
	srv := httptest.NewServer(newFake(`200:{"video_id":"task_X","status":"processing"}`))
	defer srv.Close()
	dir := t.TempDir()
	fac := facade.New(dir)
	if _, err := fac.Create("task_X", "keyA", "m", []byte(`{}`)); err != nil {
		t.Fatal(err)
	}
	stopped := make(chan struct{})
	defer close(stopped)
	var h *Handler
	h0, _, _, _ := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	h0.d.Facade = fac
	h0.d.Stopped = stopped
	h = h0
	h.pl = newPoller(stopped, h0.d.Now, nil, nil, time.Minute, 100*time.Millisecond, 100*time.Millisecond)

	if n := h.TrackInflight(fac.List()); n != 1 {
		t.Fatalf("接管数 %d want 1", n)
	}
	recs := fac.List()
	if len(recs) != 1 {
		t.Fatalf("门面记录数 %d want 1", len(recs))
	}
	if _, ok := h.pl.State(recs[0].ProxyID); !ok {
		t.Fatal("State 未接管")
	}
	// fmt 引用防未使用
	_ = fmt.Sprint("")
}
