package pool

import (
	"os"
	"testing"
	"time"
)

// TestMain 把测试进程的 time.Local 钉成 UTC+8。
//
// 本文件的窗口断言以「测试钟（12:00 UTC）的本地 20:00」为基准；CI runner 是 UTC，
// 不钉时区时「本地」就是 12:00，19:00–21:00 之类的固定窗口会全部判成窗外
// （2026-12-12 GitHub Actions 上五条用例全红，本机 +08:00 却全绿）。
// 判据本身走 time.Local，测试也钉 time.Local，两边同源才谈得上确定性。
func TestMain(m *testing.M) {
	old := time.Local
	time.Local = time.FixedZone("TEST+08", 8*3600)
	code := m.Run()
	time.Local = old
	os.Exit(code)
}

// ---- FR-3.17 每 key 时段禁用 --------------------------------------------
//
// 本文件锁五件事：窗口判定三向（当天内/跨零点/零长度）、判据进健康门
// （严格排除 + 502 计数）、旁路豁免照旧、不是惩罚（不冷却不写 Reason）、
// 以及**变异验证**锚（TestScheduleIsNotColdStorage——把 healthyLocked 里的
// 时段判据注释掉它必须 FAIL，对齐 FR-3.16 的 TestFilterIsNotColdStorage 先例）。
//
// 测试钟 newPool 默认 2026-10-29 12:00 UTC；Windows 本地时区是 +08:00，
// 所以用具体本地时刻构造窗口，不假设时区（判据本身就走 time.Local）。

// localHM 把 "HH:MM" 换算成测试钟**当天**的本地时刻（Schedule 判据只看当天内
// 分/秒，且走 time.Local）。测试钟 clock 是 UTC 值，本机时区 +08:00 ⇒ 本地
// 20:00——所以窗口一律用「判据同源」的本地钟构造，不假设时区。
// 把测试钟平移到「本地 12:00」：clock 是 UTC，先取它在本地的当天，再拼目标时分。
func localHM(clockT time.Time, hm string) time.Time {
	t, err := time.ParseInLocation("15:04", hm, time.Local)
	if err != nil {
		panic(err)
	}
	return time.Date(clockT.Year(), clockT.Month(), clockT.Day(),
		t.Hour(), t.Minute(), 0, 0, time.Local)
}

// shift 把测试钟平移 n 分钟：进窗/出窗的时刻断言用它。clock 是 UTC 值，
// 平移后的本地时刻 = (UTC 时分 + n 分 + 时区偏移) 当天内取模——断言与判据
// （time.Local）同源，不混 UTC 与本地。
func shift(n int) func() time.Time {
	return func() time.Time { return clock.Add(time.Duration(n) * time.Minute) }
}

func sched(start, end, cls string) Schedule {
	s, err := NewSchedule(start, end, []string{cls})
	if err != nil {
		panic(err)
	}
	return s
}

func TestScheduleBlocksVideoInWindowOnly(t *testing.T) {
	p := newPool(t, "k1", "k2")
	// 测试钟本地 20:00（UTC 12:00 + 8h）：窗口 19:00–21:00 覆盖它
	p.SetSchedule("k1", sched("19:00", "21:00", "video"))

	// 窗口内：k1 的 video 被挡，顺位给 k2（严格排除）
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k2" {
		t.Fatalf("窗口内 video 应挡 k1 顺位 k2，得 %+v", k)
	}
	// 窗口内：未禁类别照常首选（付费号凌晨只禁 video 的场景：chat 必须照跑）
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k1" {
		t.Fatalf("窗口内只禁 video，chat 应仍给 k1，得 %+v", k)
	}
	// 出窗（+3h = 22:00）：自动恢复，无需任何清状态动作
	p.SetClock(shift(3 * 60))
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("出窗后 video 应恢复 k1（现算判据天然自愈），得 %+v", k)
	}
	p.SetClock(func() time.Time { return clock })
}

func TestScheduleCrossesMidnight(t *testing.T) {
	p := newPool(t, "k1")
	// 跨零点窗口 23:00–08:00：测试钟本地 20:00 不在窗内
	p.SetSchedule("k1", sched("23:00", "08:00", "video"))
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("本地 20:00 不在 23:00–08:00 窗口内，video 应放行 k1，得 %+v", k)
	}
	// 23:30（start 后）：进窗 = +3h30m
	p.SetClock(shift(3*60 + 30))
	if k := p.Pick(EPVideoCreate, ""); k != nil {
		t.Fatalf("23:30 应在跨零点窗口内（单 key 池，挡住即 nil），得 %+v", k)
	}
	// 07:30（end 前，次日侧）：仍在窗内 = +11h30m
	p.SetClock(shift(11*60 + 30))
	if k := p.Pick(EPVideoCreate, ""); k != nil {
		t.Fatalf("07:30 应仍在跨零点窗口内，得 %+v", k)
	}
	// 08:00 整（== end，不含）：出窗 = +12h
	p.SetClock(shift(12 * 60))
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("now == end 应已出窗（[start,end) 不含端点），得 %+v", k)
	}
	p.SetClock(func() time.Time { return clock })
}

func TestScheduleZeroLengthAndDisabledAreNoop(t *testing.T) {
	p := newPool(t, "k1")
	// start == end = 零长度窗口挡不住任何时刻（防「配置成 00:00–00:00 全天禁」）
	p.SetSchedule("k1", sched("09:00", "09:00", "video"))
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("零长度窗口应视为未启用，得 %+v", k)
	}
	// v0.2.69 兜底语义变更：NewSchedule 对「起止齐全但类别为空」的配置按
	// video 兜底（0.2.68 实测有真实存档：面板草稿漏带 classes，PATCH 落盘
	// {start,end} 无类别 ⇒ 判据永不生效）。pool 层直接构造的空 Schedule
	// 仍是未启用（SetSchedule 判空清条目不变）——兜底只发生在 config 装配。
	s, err := NewSchedule("09:00", "18:00", nil)
	if err != nil {
		t.Fatalf("NewSchedule 不应报错: %v", err)
	}
	if !s.ClassesDisabled[ClassVideo] {
		t.Fatal("起止齐全但类别为空 ⇒ 应按 video 兜底（0.2.69 死配置复活）")
	}
	if s.ClassesDisabled[ClassChat] || s.ClassesDisabled[ClassImage] {
		t.Fatal("兜底只补 video，不得扩散到 chat/images")
	}
	// pool 层空 Schedule 语义不变：SetSchedule 判空清条目
	p.SetSchedule("k1", Schedule{Start: localHM(clock, "09:00"), End: localHM(clock, "18:00")})
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("pool 层无类别的 Schedule = 未启用（兜底只在 NewSchedule），得 %+v", k)
	}
	if _, ok := p.ScheduleOf("k1"); ok {
		t.Fatal("空配置应清条目（不留僵尸 map，与 SetFilter 同款）")
	}
	// "HH:MM" 非法 → NewSchedule 拒收（runtime 留痕跳过整条）
	if _, err := NewSchedule("9点", "18:00", []string{"video"}); err == nil {
		t.Fatal("非 HH:MM 应报错（否则静默吞掉用户配置）")
	}
	if _, err := NewSchedule("09:00", "", []string{"video"}); err == nil {
		t.Fatal("start/end 不成对应报错")
	}
	// 空起止 = 未启用（零值 Schedule，不出错）
	if s, err := NewSchedule("", "", nil); err != nil || !s.empty() {
		t.Fatalf("空起止应返回零值 Schedule，得 %+v err=%v", s, err)
	}
}

func TestScheduleIsNotPenaltyAndBypassStays(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.SetSchedule("k1", sched("19:00", "21:00", "video"))
	_ = p.Pick(EPVideoCreate, "") // 撞时段

	// 配置意图不是故障：不冷却、不写 Reason、旁路豁免视角下仍健康
	if !p.HealthyBypassFilter("k1", EPVideoCreate, "") {
		t.Fatal("时段禁用不得影响旁路豁免判据（HealthyBypassFilter 仍应放行）")
	}
	if sn, ok := p.SnapshotOf("k1"); ok && sn.Reason != "" {
		t.Fatalf("时段禁用不得写 Reason（不是故障），得 %q", sn.Reason)
	}
	// 轮询旁路照旧：窗口开始前已建单的视频任务照样能查（钱已花）
	if k, ok := p.PickByIDBypassFilter("k1", EPVideoPoll, "agnes-video-2.5-flash"); !ok || k == nil {
		t.Fatal("EPVideoPoll 旁路不得含时段判据（轮询丢结果比拥堵更糟）")
	}
	// 502 计数：窗口内被挡的 k1 计入「被你的过滤/时段禁用排除」
	if n := p.FilteredOutOf(ClassVideo, ""); n != 1 {
		t.Fatalf("FilteredOutOf(video) 应 = 1（时段禁用并入计数），得 %d", n)
	}
	// 清除 = 出窗等效
	p.SetSchedule("k1", Schedule{})
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("清除时段后应恢复首选，得 %+v", k)
	}
}

func TestScheduleSurvivesReloadAndSameID(t *testing.T) {
	p := newPool(t, "k1")
	p.SetSchedule("k1", sched("19:00", "21:00", "video"))
	// reload 同 id：时段必须保留（PATCH 后立刻发的请求不等 reload 也有正确行为）
	p.Reload([]string{"k1"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	if k := p.Pick(EPVideoCreate, ""); k != nil {
		t.Fatal("reload 同 id 后时段禁用应保留")
	}
	// SetSchedules 整表装配（reload 链路用）：旧条目被替换
	p.SetSchedules(map[string]Schedule{"k1": sched("00:00", "23:59", "chat")})
	if k := p.Pick(EPChat, ""); k != nil {
		t.Fatal("整表装配替换后旧时段应失效（新窗口禁 chat）")
	}
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("整表装配的新类别应生效（video 不在新窗口），得 %+v", k)
	}
}

// 变异验证锚（FR-3.17 验收、对齐 FR-3.16 先例）：注释掉 healthyLocked 里的
// 时段判据 ⇒ 本测试 FAIL。判据只剩冷却/过滤那几行时，窗口内的 k1 会被选出。
func TestScheduleIsNotColdStorage(t *testing.T) {
	p := newPool(t, "k1")
	p.SetSchedule("k1", sched("19:00", "21:00", "video"))
	if p.Pick(EPVideoCreate, "") != nil {
		t.Fatal("变异验证锚：时段判据失效（被注释/被改），窗口内的 key 被 Pick 选出")
	}
	if p.Healthy("k1", EPVideoCreate, "") {
		t.Fatal("Healthy 必须含时段判据（C-7 唯一入口）")
	}
}
