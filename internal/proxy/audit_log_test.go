package proxy

import (
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// captureLog 收集 d.Log 行（后台代轮询 goroutine 也会写，需加锁）。
type captureLog struct {
	mu    sync.Mutex
	lines []string
}

func (c *captureLog) add(s string) {
	c.mu.Lock()
	c.lines = append(c.lines, s)
	c.mu.Unlock()
}

func (c *captureLog) all() []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]string(nil), c.lines...)
}

func (c *captureLog) count(sub string) int {
	n := 0
	for _, l := range c.all() {
		if strings.Contains(l, sub) {
			n++
		}
	}
	return n
}

// FR-12.5：每次客户端调用恰好一行成功审计，字段自描述可 grep。
func TestCallAuditLine(t *testing.T) {
	srv := httptest.NewServer(newFake(`200:{"data":[{"url":"http://x/a.png"}]}`))
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	cap := &captureLog{}
	h.d.Log = cap.add

	w := do(h, "POST", "/v1/images/generations", `{"model":"agnes-image-2.5-flash","prompt":"p"}`, nil)
	if w.Code != 200 {
		t.Fatalf("images 调用应成功，got %d body=%s", w.Code, w.Body.String())
	}
	lines := cap.all()
	if len(lines) != 1 {
		t.Fatalf("成功调用应恰好一行审计日志，got %d 行：%v", len(lines), lines)
	}
	l := lines[0]
	for _, want := range []string{
		"成功 /v1/images/generations", "key=", "model=agnes-image-2.5-flash",
		"HTTP 200", "尝试=1", "换号=0", "req=",
	} {
		if !strings.Contains(l, want) {
			t.Errorf("审计行缺 %q：%s", want, l)
		}
	}
	if rid := w.Header().Get("X-Request-Id"); rid != "" && !strings.Contains(l, "req="+rid) {
		t.Errorf("审计行 req= 应与响应头 X-Request-Id 一致：行=%s 头=%s", l, rid)
	}
}

// FR-12.5：轮询到终态的调用，行内带结算任务与秒数。
func TestPollSettleAuditLine(t *testing.T) {
	srv := httptest.NewServer(newFake(`200:{"video_id":"task_P1","status":"completed","url":"http://u/f.mp4","seconds":"4"}`))
	defer srv.Close()
	h, _, _, _ := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	cap := &captureLog{}
	h.d.Log = cap.add

	w := do(h, "GET", "/agnesapi?video_id=task_P1&model_name=agnes-video-2.5-flash", "", nil)
	if w.Code != 200 {
		t.Fatalf("轮询应成功，got %d body=%s", w.Code, w.Body.String())
	}
	if got := cap.count("结算任务=task_P1 秒=4"); got != 1 {
		t.Fatalf("终态轮询应有一行带「结算任务=task_P1 秒=4」，got %d：%v", got, cap.all())
	}
}

// FR-12.7：代轮询终态一行（秒数/tier），不随 500ms 查询刷屏。
func TestBackgroundPollOneTerminalLog(t *testing.T) {
	srv := httptest.NewServer(newFake(`200:{"video_id":"task_L1","status":"completed","url":"http://u/f.mp4","seconds":"4","size":"720P"}`))
	defer srv.Close()
	h0, _, _, kp := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	cap := &captureLog{}
	h0.d.Log = cap.add
	h0.pl = newPoller(make(chan struct{}), h0.d.Now, nil, nil, time.Minute, time.Second, 50*time.Millisecond)

	h0.pl.Track("pid_L1", "task_L1", kp.IDs()[0], "agnes-video-2.5-flash", time.Now())
	h0.backgroundPollOne("pid_L1")
	h0.backgroundPollOne("pid_L1") // 终态后 sweep 不再派发；直调也不应重复计秒/重复行

	if got := cap.count("[代轮询] 任务 task_L1 终态 completed 秒=4"); got != 1 {
		t.Fatalf("终态行应恰好 1 次，got %d：%v", got, cap.all())
	}
	if v := h0.d.Stats.Snapshot(); v.Day.RetSeconds != 4 {
		t.Fatalf("结算幂等：RetSeconds=%d want 4", v.Day.RetSeconds)
	}
}

// FR-12.7：建单号不可用（冷却/标死）只报一次，不随扫描刷屏。
func TestSkipUnavailableLoggedOnce(t *testing.T) {
	srv := httptest.NewServer(newFake(`200:{"video_id":"task_L2","status":"processing"}`))
	defer srv.Close()
	h0, _, _, _ := newTestHandler(t, []string{"sk-AAAA1111"}, srv)
	cap := &captureLog{}
	h0.d.Log = cap.add
	h0.pl = newPoller(make(chan struct{}), h0.d.Now, nil, nil, time.Minute, time.Second, 50*time.Millisecond)

	h0.pl.Track("pid_L2", "task_L2", "no-such-key", "agnes-video-2.5-flash", time.Now())
	for i := 0; i < 3; i++ {
		h0.backgroundPollOne("pid_L2")
	}
	if got := cap.count("顺延重查"); got != 1 {
		t.Fatalf("不可用提示应只记 1 次，got %d：%v", got, cap.all())
	}
	if got := cap.count("终态"); got != 0 {
		t.Fatalf("不可用不应产生终态行：%v", cap.all())
	}
}

// 0.2.39 修复回归：404 重建过的任务 pid ≠ upstream，终态宽限期后必须按 pid
// 清掉，否则僵尸条目常驻内存、门面记录也无法对账。
func TestSweepDeletesRebuiltTask(t *testing.T) {
	now := time.Unix(1700000000, 0)
	p := newPoller(make(chan struct{}), func() time.Time { return now }, nil, nil,
		time.Minute, time.Second, 50*time.Millisecond)
	var deletedPid, deletedUp string
	p.deleteFn = func(pid, up string) { deletedPid, deletedUp = pid, up }

	p.Track("pid_R1", "task_OLD", "k", "m", now.Add(-time.Hour))
	p.mu.Lock()
	tk := p.tasks["pid_R1"]
	tk.upstream = "task_NEW" // 重建：pid 不变，上游 id 换新
	tk.state = TaskState{TaskID: "task_NEW", Terminal: true, UpdatedAt: now.Add(-6 * time.Minute)}
	p.mu.Unlock()

	p.sweep()
	if _, ok := p.State("pid_R1"); ok {
		t.Fatal("重建过的任务终态宽限后应被清理（按 pid 删，不是按 upstream 删）")
	}
	if deletedPid != "pid_R1" || deletedUp != "task_NEW" {
		t.Fatalf("deleteFn 应收到 pid=pid_R1 up=task_NEW，got %s/%s", deletedPid, deletedUp)
	}
}
