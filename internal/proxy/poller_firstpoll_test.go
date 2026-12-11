package proxy

import (
	"testing"
	"time"
)

// ---- FR-4.12 修订 v1.63：首查延迟（poll.first_poll_s，默认 30s）----
//
// 用户实测：单任务独号、建单后 5 秒首查必撞 429——上游对「刚建的单」有
// 查询冷却期，官方文档嘴上的「1-2 秒查一次」与实况不符（今天 105 次 poll
// 429 全部首查即中）。首查延后到冷却期外一次过，省一轮 30-40s 退避。

func TestFirstPollDelaysInitialPoll(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	now := time.Now()
	p := newPoller(stopped, func() time.Time { return now }, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	p.firstPoll = 30 * time.Second

	p.Track("p1", "up1", "k1", "m", time.Time{})
	p.mu.RLock()
	defer p.mu.RUnlock()
	tk := p.tasks["p1"]
	if tk == nil {
		t.Fatal("Track 未登记")
	}
	// 首查时刻必须 ≥ now+30s（随机相位叠加在延迟之上）
	if min := now.Add(30 * time.Second); tk.nextPoll.Before(min) {
		t.Fatalf("首查应 ≥ 建单+30s（冷却期外），得 %v < %v", tk.nextPoll, min)
	}
}

func TestFirstPollZeroKeepsOldBehavior(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	now := time.Now()
	p := newPoller(stopped, func() time.Time { return now }, func(string, ...any) {},
		nil, time.Minute, 2*time.Second, 1500*time.Millisecond)
	// firstPoll 零值 = 旧行为：相位 [0, 4×interval) = [0, 6s)
	p.Track("p1", "up1", "k1", "m", time.Time{})
	p.mu.RLock()
	defer p.mu.RUnlock()
	tk := p.tasks["p1"]
	if max := now.Add(6 * time.Second); tk.nextPoll.After(max) {
		t.Fatalf("firstPoll=0 应保持旧行为（6s 内首查），得 %v > %v", tk.nextPoll, max)
	}
}

func TestSetPollFirstPollHotReload(t *testing.T) {
	stopped := make(chan struct{})
	defer close(stopped)
	p := newPoller(stopped, time.Now, func(string, ...any) {}, nil,
		time.Minute, 2*time.Second, 1500*time.Millisecond)
	// 热更新生效（SetPollFirstPoll 走 handler 薄层）+ nil handler 安全
	h := &Handler{pl: p}
	h.SetPollFirstPoll(45 * time.Second)
	p.mu.RLock()
	got := p.firstPoll
	p.mu.RUnlock()
	if got != 45*time.Second {
		t.Fatalf("SetPollFirstPoll 应热更新 firstPoll，得 %v", got)
	}
	var nh *Handler
	nh.SetPollFirstPoll(time.Second) // 应静默不 panic
}
