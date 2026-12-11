package proxy

import (
	"testing"
	"time"
)

// 0.2.41 反共振回归锁。场景：6 个视频任务同时建单、全挤一把免费号
// （video_poll 限 2 次/min），旧行为 429 后统一退避 30s → 又同秒醒来 →
// 再限流，任务拖 15-18 分钟。三道防线各一测。

// 1b 相位错开：同批 Track 的任务首查时刻不得全对齐。
func TestPhaseStaggerOnTrack(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	p := newPoller(stopped, time.Now, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	// interval=1.5s ⇒ 相位 [0, 6s)。16 个任务全同相的概率 1/6^15，实测抖动碰撞
	// 率极低；断言「nextPoll 去重后 ≥ 3 档」足够稳健（真对齐是 1 档）。
	for i := 0; i < 16; i++ {
		p.Track(pidOf(i), upOf(i), "k1", "m", time.Time{})
	}
	seen := map[int64]bool{}
	p.mu.RLock()
	for _, t := range p.tasks {
		seen[t.nextPoll.UnixNano()] = true
	}
	p.mu.RUnlock()
	if len(seen) < 3 {
		t.Fatalf("同批 Track 的 nextPoll 只有 %d 档（相位错峰未生效）", len(seen))
	}
}

// 1a+1c 退避递增 + 抖动铺开：连发 429 的任务退避逐次拉长（30s 基础 + 连击
// 5s，上限 60s）且带抖动；成功后账目复位。
func TestRateLimitEscalationAndReset(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	p := newPoller(stopped, time.Now, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	p.Track("p1", "task_R", "k1", "m", time.Time{})

	var last time.Duration
	for i := 1; i <= 7; i++ { // 7 连击：30/35/40/45/50/55/60(夹住)
		d, first := p.markRateLimited("p1")
		if i == 1 && !first {
			t.Fatal("首次进限流态 first=false")
		}
		if i > 1 && first {
			t.Fatal("限流态内重复记 first=true（会刷屏）")
		}
		if d < 30*time.Second || d > 70*time.Second {
			t.Fatalf("第 %d 次退避 %s 越界 [30s,70s]", i, d)
		}
		if i <= 6 && d <= last-10*time.Second {
			// 基础段应单调抬升；抖动 ±10s 内允许回落，但不允许大幅倒退
			t.Fatalf("第 %d 次退避 %s 较上次 %s 明显倒退（递增失效）", i, d, last)
		}
		last = d
	}
	if d, _ := p.markRateLimited("p1"); d > 70*time.Second {
		t.Fatalf("退避未按 60s 上限夹住：%s", d)
	}

	// 成功（非 429）→ 账目复位，且报告「刚从限流态恢复」（日志配对用）
	if !p.clearRateLimited("p1") {
		t.Fatal("限流态内 clear 应返回 wasLimited=true")
	}
	if p.clearRateLimited("p1") {
		t.Fatal("复位后再次 clear 不应再报恢复")
	}
	p.mu.RLock()
	tk := p.tasks["p1"]
	if tk.rlCount != 0 || tk.rlLogged || tk.backoff != 0 {
		p.mu.RUnlock()
		t.Fatal("复位后 rl 账目未清零")
	}
	p.mu.RUnlock()
}

// 多任务同时 429：抖动让 nextPoll 摊开，不再全等（共振锁）。
func TestBackoffJitterSpreadsTasks(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	p := newPoller(stopped, time.Now, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	for i := 0; i < 6; i++ {
		p.Track(pidOf(i), upOf(i), "k1", "m", time.Time{})
	}
	seen := map[int64]bool{}
	for i := 0; i < 6; i++ {
		d, _ := p.markRateLimited(pidOf(i))
		p.mu.RLock()
		seen[p.tasks[pidOf(i)].nextPoll.UnixNano()] = true
		p.mu.RUnlock()
		_ = d
	}
	// 退避窗口 30-40s，6 个任务全同纳秒的概率≈0；全等=共振回归
	if len(seen) < 5 {
		t.Fatalf("6 个任务的退避 nextPoll 只有 %d 档（抖动未摊开）", len(seen))
	}
}

// PollMeta：面板账目读取（polls/限流/上次查询）。
func TestPollMetaAccounting(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	now := time.Now()
	p := newPoller(stopped, func() time.Time { return now }, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	p.Track("p1", "task_M", "k1", "m", now.Add(-3*time.Minute))

	if _, _, ago, ok := p.PollMeta("task_M"); !ok || ago != -1 {
		t.Fatalf("未首查时 ago=%d ok=%v，want -1/true", ago, ok)
	}
	p.mu.Lock()
	p.tasks["p1"].lastPoll = now.Add(-20 * time.Second)
	p.mu.Unlock()
	polls, _, ago, ok := p.PollMeta("task_M")
	if !ok || polls < 1 || ago != 20 {
		t.Fatalf("PollMeta=(%d,%d,%v)，want polls≥1 ago=20", polls, ago, ok)
	}
	if _, _, _, ok := p.PollMeta("task_不存在"); ok {
		t.Fatal("未知任务 ok 应为 false")
	}
}

func pidOf(i int) string { return "p-" + string(rune('a'+i)) }
func upOf(i int) string  { return "task_U" + string(rune('a'+i)) }
