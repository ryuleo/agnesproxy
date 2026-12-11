package pool

import (
	"testing"
	"time"
)

// ---- FR-3.18 建单歇息 ----------------------------------------------------
//
// 视频建单成功 ⇒ 该号 video_create 端点歇 cfg.CreateRest（默认 30s），
// 下一个建单请求顺位别的号。动机：连发场景同号 10 秒 4 单，第 5 单撞上游
// RPM / 队列满（2026-11-16 实测 12 次 rate limited (RPM) 全部紧跟连发）。
//
// 本文件锁四件事：歇息即顺位、轮询/其它端点免疫、单 key 池与 0 值关闭、
// 歇息不是惩罚（不进 ErrCount 不写 Reason）。

func TestCreateRestRotatesNextCreate(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.RestVideoCreate("k1")

	// 歇息中：建单顺位 k2（严格排除，绝不偷用 k1）
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k2" {
		t.Fatalf("k1 建单后应歇息，Pick(EPVideoCreate) 顺位 k2，得 %+v", k)
	}
	// 出歇期（+30s）：自动恢复，无需清状态
	p.SetClock(func() time.Time { return clock.Add(30 * time.Second) })
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("歇息到期后 k1 应恢复首选，得 %+v", k)
	}
	p.SetClock(func() time.Time { return clock })
}

func TestCreateRestDoesNotTouchOtherEndpoints(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.RestVideoCreate("k1")

	// 轮询旁路免疫（钱已花的任务要能查回结果）：EndpointCooling 按 ep 分维度
	if k, ok := p.PickByIDBypassFilter("k1", EPVideoPoll, "agnes-video-2.5-flash"); !ok || k == nil {
		t.Fatal("建单歇息不得影响轮询（已建单任务的查询必须照常）")
	}
	// chat/images 同理不设门
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k1" {
		t.Fatalf("建单歇息只作用于 video_create，chat 应照常首选，得 %+v", k)
	}
	if k := p.Pick(EPImages, ""); k == nil || k.ID != "k1" {
		t.Fatalf("images 应照常首选，得 %+v", k)
	}
}

func TestCreateRestIsNotPenaltyAndOffSwitches(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.RestVideoCreate("k1")

	// 歇息不是惩罚：ErrCount/Reason 不动（面板不出现红字）
	if sn, ok := p.SnapshotOf("k1"); ok && sn.Reason != "" {
		t.Fatalf("建单歇息不得写 Reason（成功是好消息不是故障），得 %q", sn.Reason)
	}
	if snap2 := snap(p, "k1"); snap2.ErrCount != 0 {
		t.Fatalf("建单歇息不得进 ErrCount，得 %d", snap2.ErrCount)
	}
	// 重复歇息取更晚时刻，不缩短
	p.SetClock(func() time.Time { return clock.Add(10 * time.Second) })
	p.RestVideoCreate("k1")
	p.SetClock(func() time.Time { return clock.Add(25 * time.Second) }) // 距第一次 35s
	// 10s 再建一单 ⇒ 歇到 40s（从歇息起点顺延，不是缩短）：35s 时 k1 仍应被挡
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k2" {
		t.Fatalf("第二次歇息从 10s 起算 30s ⇒ 40s 才恢复，35s 时 k1 仍应歇息（顺位 k2），得 %+v", k)
	}
	p.SetClock(func() time.Time { return clock.Add(41 * time.Second) })
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatal("40s 后应恢复 k1")
	}
	p.SetClock(func() time.Time { return clock })

	// 关闭开关：CreateRest=0 → 不歇
	p0 := New(Config{Soft: 60 * time.Second, Threshold: 3, CreateRest: 0},
		[]string{"k1", "k2"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	p0.RestVideoCreate("k1")
	if k := p0.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatal("CreateRest=0 应关闭歇息（显式配置），k1 照常首选")
	}
	// 单 key 池 C-8：歇了就没号可用，永不歇
	p1 := newPool(t, "only")
	p1.RestVideoCreate("only")
	if k := p1.Pick(EPVideoCreate, ""); k == nil || k.ID != "only" {
		t.Fatal("单 key 池不歇（C-8：歇了就自我锁死）")
	}
}
