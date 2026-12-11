package stats

import (
	"sync"
	"testing"
	"time"

	"agnesproxy/internal/classify"
)

// 测试组 ⑫（FR-8.6/8.7）：秒数与张数。这是本代理最容易记错账的地方。

func table() *PricingTable {
	return &PricingTable{
		VideoPerSec: map[string]float64{"720P": 0.15, "1080P": 0.25, "1K": 0.25, "2K": 0.35},
		FlashPerSec: 0,
		ImagePer1k:  map[string]float64{"1K": 70, "2K": 120, "3K": 140, "4K": 160},
		Src:         "官方文档 pricing@2026-10-29",
	}
}

func newEngine() *Engine {
	e := New(table(), 0)
	e.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	t := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	e.SetClock(func() time.Time { return t })
	return e
}

// AC-17 的核心：请求 "5" 响应 "4" 时金额按 4 秒计。
func TestVideoTwoPhaseSettlement(t *testing.T) {
	e := newEngine()
	e.Apply(Row{
		KeyID: "k1", Endpoint: "/v1/videos", Class: ECVideoCreate, Model: "agnes-video-2.5",
		Status: 200, Kind: classify.ErrNone, TaskID: "vid_1", ReqSeconds: 5, SizeTier: "720P",
	})
	// 建任务阶段：只有请求秒，不得算钱（还没产出）
	v := e.Snapshot()
	if v.Day.ReqSeconds != 5 {
		t.Errorf("请求秒 = %d want 5", v.Day.ReqSeconds)
	}
	if v.Day.RetSeconds != 0 {
		t.Errorf("建任务就写返回秒 = %d，应等结算", v.Day.RetSeconds)
	}
	if v.Day.CostCNYMicro != 0 {
		t.Errorf("建任务阶段金额 = %d 微元，应未结算", v.Day.CostCNYMicro)
	}
	if v.PendingVideo != 1 {
		t.Errorf("待结算任务 = %d want 1", v.PendingVideo)
	}

	// 轮询到终态：官方示例返 "4"
	e.Apply(Row{
		KeyID: "k1", Endpoint: "/agnesapi", Class: ECVideoPoll, Status: 200,
		Kind: classify.ErrNone, TaskID: "vid_1", RetSeconds: 4, SizeTier: "720P",
	})
	v = e.Snapshot()
	if v.Day.RetSeconds != 4 {
		t.Errorf("返回秒 = %d want 4", v.Day.RetSeconds)
	}
	want := int64(4 * 0.15 * 1e6)
	if v.Day.CostCNYMicro != want {
		t.Errorf("金额 = %d want %d（4 秒 × 0.15）", v.Day.CostCNYMicro, want)
	}
	if v.PendingVideo != 0 {
		t.Error("结算后必须从 pending 移除，否则常驻进程会涨内存")
	}
}

// 官方计费公式含输入视频秒（wiki vid25 定价节）。
func TestVideoCostIncludesInputSeconds(t *testing.T) {
	e := newEngine()
	e.Apply(Row{
		KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200,
		TaskID: "vid_2", ReqSeconds: 8, InputSeconds: 3, SizeTier: "2K",
	})
	e.SettleVideo("vid_2", 8, "2K")
	got := e.Snapshot().Day.CostCNYMicro
	want := int64((8 + 3) * 0.35 * 1e6)
	if got != want {
		t.Errorf("金额 = %d want %d（(输出8+输入3)×0.35）", got, want)
	}
}

// flash 限时免费：单价 0 必须显式入账（面板显示 ¥0 + 限时免费注记），
// 不能因为 0 就当成「未知」。
func TestFlashZeroPriceIsKnownNotUnknown(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5-flash", Status: 200, TaskID: "v3", ReqSeconds: 5, SizeTier: "720P"})
	e.SettleVideo("v3", 5, "720P")
	v := e.Snapshot()
	if v.Day.CostCNYMicro != 0 {
		t.Errorf("flash 金额 = %d want 0", v.Day.CostCNYMicro)
	}
	if v.Day.Estimated != 0 {
		t.Errorf("flash 是已知单价，不该标 estimated（得 %d）", v.Day.Estimated)
	}
	if v.PricingSrc == "" {
		t.Error("单价必须带来源标注（判据分层）")
	}
}

// 取不到返回秒 ⇒ 保留请求口径并标 estimated，绝不记 0（FR-8.5）。
func TestMissingReturnSecondsMarksEstimated(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200, TaskID: "v4", ReqSeconds: 6, SizeTier: "1080P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, TaskID: "v4", RetSeconds: 6, SecEstimated: true})
	v := e.Snapshot()
	if v.Day.Estimated != 1 {
		t.Errorf("estimated = %d want 1", v.Day.Estimated)
	}
	sec, _, est := e.TodayCost()
	if sec != 6 || !est {
		t.Errorf("TodayCost = %d/%v，估算口径要传出去", sec, est)
	}
}

// 图片按分辨率档分开计（FR-8.7）：连续 3 张 2K 只进 2K 档。
func TestImagesByTierNotMixed(t *testing.T) {
	e := newEngine()
	for i := 0; i < 3; i++ {
		e.Apply(Row{KeyID: "k1", Class: ECImages, Model: "agnes-image-2.5-flash", Status: 200, Images: 1, SizeTier: "2K"})
	}
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 1, SizeTier: "1K"})
	v := e.Snapshot()
	if v.Day.ImagesByTier["2K"] != 3 || v.Day.ImagesByTier["1K"] != 1 {
		t.Errorf("分档张数 = %v（2K 应 3、1K 应 1）", v.Day.ImagesByTier)
	}
	want := int64(430000) // (3×¥120 + 1×¥70)/1000 张 = ¥0.43
	if v.Day.CostCNYMicro != want {
		t.Errorf("图片金额 = %d want %d", v.Day.CostCNYMicro, want)
	}
}

// FR-3.9 统计归位：A 号 429 → B 号 200，客户端行记 200，A 号只加失败桶不加总数。
func TestRotationAccountingPlacement(t *testing.T) {
	e := newEngine()
	e.Apply(Row{
		KeyID: "kb", Class: ECChat, Status: 200, Kind: classify.ErrNone,
		RotationFrom: []string{"ka"},
	})
	v := e.Snapshot()
	a, b := v.PerKey["ka"], v.PerKey["kb"]
	if a.Total != 0 {
		t.Errorf("A 号总数 = %d want 0（一次请求只能计一次）", a.Total)
	}
	if a.Fail != 1 {
		t.Errorf("A 号失败 = %d want 1 —— 不然看不出它在被浪费", a.Fail)
	}
	if b.Total != 1 || b.Success != 1 || b.Fail != 0 {
		t.Errorf("B 号 = %+v want total/success=1", b)
	}
	if v.Day.CostCNYMicro != 0 {
		t.Error("chat 不计秒数产出")
	}
}

// 跨日滚动：今日清零、累计不动（FR-8.1 双口径）。
func TestDayRollKeepsTotal(t *testing.T) {
	var mu sync.Mutex
	now := time.Date(2026, 10, 29, 23, 59, 0, 0, time.UTC)
	e := New(table(), 0)
	e.SetClock(func() time.Time { return now })
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Status: 200, TaskID: "v", ReqSeconds: 5, SizeTier: "720P"})
	mu.Lock()
	now = now.Add(2 * time.Hour) // 跨过 0 点
	mu.Unlock()
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})

	v := e.Snapshot()
	if v.Today != "2026-10-30" {
		t.Errorf("today = %s", v.Today)
	}
	if v.Day.ReqSeconds != 0 {
		t.Errorf("今日请求秒 = %d，跨日必须清零", v.Day.ReqSeconds)
	}
	if v.Total.ReqSeconds != 5 {
		t.Errorf("累计请求秒 = %d want 5（累计口径不得清零）", v.Total.ReqSeconds)
	}
	if k := v.PerKey["k1"]; k.Today != 1 || k.Total != 2 {
		t.Errorf("per-key 今日/累计 = %d/%d want 1/2", k.Today, k.Total)
	}
}

// FR-8.3：环形缓冲 60 点，61 分钟后最旧点被挤掉。
func TestMinuteRingEvicts(t *testing.T) {
	base := time.Date(2026, 10, 29, 0, 0, 0, 0, time.UTC)
	e := New(table(), 0)
	e.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	var cur time.Time
	e.SetClock(func() time.Time { return cur })
	for i := 0; i < 61; i++ {
		cur = base.Add(time.Duration(i) * time.Minute)
		e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	}
	v := e.Snapshot()
	if len(v.PerMinute) != 60 {
		t.Fatalf("环形点数 = %d want 60", len(v.PerMinute))
	}
	oldest := v.PerMinute[0].Minute * 60
	if time.Unix(oldest, 0).Sub(base) != time.Minute {
		t.Errorf("最旧点 = %v，第 0 分钟应已被挤掉", time.Unix(oldest, 0))
	}
}

// FR-8.4：122 条失败后内存留 100，且最新一条在前。
func TestFailLogCap(t *testing.T) {
	e := newEngine()
	for i := 0; i < 122; i++ {
		e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 429, Kind: classify.ErrRateLimit, Endpoint: "/v1/chat/completions"})
	}
	v := e.Snapshot()
	if len(v.FailLog) != 100 {
		t.Fatalf("失败日志 = %d want 100", len(v.FailLog))
	}
	if v.FailLog[0].Kind != "rate_limit" {
		t.Errorf("首行 = %s，最新的必须在最前", v.FailLog[0].Kind)
	}
}

// 「不知道」不得显示 0：单价缺档时标 estimated，不静默算出 ¥0。
func TestUnknownPricingMarksEstimated(t *testing.T) {
	e := New(&PricingTable{VideoPerSec: map[string]float64{}, ImagePer1k: map[string]float64{}}, 0)
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 2, SizeTier: "8K"})
	v := e.Snapshot()
	if v.Day.CostCNYMicro != 0 {
		t.Error("缺档位却算出金额")
	}
	if v.Day.Estimated == 0 {
		t.Error("必须标 estimated —— 面板要显示「—」而不是 ¥0（FR-8.5）")
	}
}

// 落盘往返：state.json 里的账本必须能恢复（重启不丢「今日 X 秒」）。
func TestPersistenceRoundTrip(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200, TaskID: "v", ReqSeconds: 5, SizeTier: "720P"})
	e.SettleVideo("v", 4, "720P")
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 3, SizeTier: "2K"})
	b, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	e2 := New(table(), 0)
	e2.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	if err := e2.Unmarshal(b); err != nil {
		t.Fatalf("回填失败: %v", err)
	}
	v1, v2 := e.Snapshot(), e2.Snapshot()
	if v2.Day.RetSeconds != v1.Day.RetSeconds || v2.Day.CostCNYMicro != v1.Day.CostCNYMicro {
		t.Errorf("秒数/金额丢了: %+v vs %+v", v2.Day, v1.Day)
	}
	if v2.Day.ImagesByTier["2K"] != 3 {
		t.Errorf("张数丢档: %v", v2.Day.ImagesByTier)
	}
	if len(b) > 4096 {
		t.Errorf("账本 %d B，state.json 会肥", len(b))
	}
	// 明文 key 不得出现在账本里（只有 sha256 前缀 id）
	for _, frag := range []string{"sk-", "cpk-"} {
		if contains(string(b), frag) {
			t.Errorf("账本含疑似明文 key 片段 %q", frag)
		}
	}
}

func contains(s, sub string) bool {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return true
		}
	}
	return false
}

// 并发安全（-race 下的真实路径：多个请求同时记账）。
func TestConcurrentApply(t *testing.T) {
	e := New(table(), 100)
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			e.Apply(Row{KeyID: "k" + string(rune('a'+i%5)), Class: ECChat, Status: 200})
			e.Snapshot()
			e.TodayCost()
		}(i)
	}
	wg.Wait()
	if n := e.TodayCount(); n != 50 {
		t.Errorf("今日计数 = %d want 50（丢更新说明有竞态）", n)
	}
}

// ---- 测试组 ⑬（FR-8.9）：按天账本 ----
//
// 这组测试锁的是「按天」与「今日/累计」三种口径互不污染：
//   - 次数实时累计，跨日不归零（历史天要留住）
//   - 产出量（秒数/张数/金额）在跨日那一刻从 day 固化，之后不再变
//   - 今天那一行必须是活的（还在被计费改写）

func clockEngine(start time.Time) (*Engine, func(time.Duration)) {
	var mu sync.Mutex
	now := start
	e := New(table(), 0)
	e.SetClock(func() time.Time {
		mu.Lock()
		defer mu.Unlock()
		return now
	})
	return e, func(d time.Duration) {
		mu.Lock()
		now = now.Add(d)
		mu.Unlock()
	}
}

func TestDailyCountsSurviveDayRoll(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 500, Kind: classify.ErrUpstream5xx})
	adv(24 * time.Hour)
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})

	v := e.Snapshot()
	if len(v.Daily) != 2 {
		t.Fatalf("按天条目 = %d want 2: %+v", len(v.Daily), v.Daily)
	}
	d1, d2 := v.Daily[0], v.Daily[1]
	if d1.Date != "2026-10-28" || d2.Date != "2026-10-29" {
		t.Fatalf("日期/顺序不对: %q %q", d1.Date, d2.Date)
	}
	if d1.Count != 2 || d1.Success != 1 || d1.Fail != 1 {
		t.Errorf("昨天 = %d/%d/%d want 2/1/1", d1.Count, d1.Success, d1.Fail)
	}
	if d2.Count != 1 || d2.Success != 1 || d2.Fail != 0 {
		t.Errorf("今天 = %d/%d/%d want 1/1/0", d2.Count, d2.Success, d2.Fail)
	}
	// 今日口径不能因为「按天」而少算
	if v.Day.Count != 1 {
		t.Errorf("Day.Count = %d want 1", v.Day.Count)
	}
	if v.Total.Count != 3 {
		t.Errorf("Total.Count = %d want 3", v.Total.Count)
	}
}

func TestDailyRotationCountsOnce(t *testing.T) {
	e, _ := clockEngine(time.Date(2026, 10, 29, 10, 0, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k2", Class: ECChat, Status: 200, RotationFrom: []string{"k1"}})
	d := e.Snapshot().Daily
	if len(d) != 1 || d[0].Count != 1 {
		t.Fatalf("换过 key 的请求应按 1 次记: %+v", d)
	}
}

func TestDailyPastAccumIsFrozen(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 3, SizeTier: "2K"})
	before := e.Snapshot().Day
	if before.ImagesByTier["2K"] != 3 || before.CostCNYMicro == 0 {
		t.Fatalf("图片记账没生效: %+v", before)
	}

	adv(24 * time.Hour)
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 1, SizeTier: "1K"})

	v := e.Snapshot()
	if len(v.Daily) != 2 {
		t.Fatalf("条目 = %d want 2", len(v.Daily))
	}
	y := v.Daily[0]
	if y.ImagesByTier["2K"] != 3 {
		t.Errorf("昨天的 2K 张数 = %d want 3（跨日必须固化）", y.ImagesByTier["2K"])
	}
	if y.CostCNYMicro != before.CostCNYMicro {
		t.Errorf("昨天的金额 = %d want %d", y.CostCNYMicro, before.CostCNYMicro)
	}
	if y.ImagesByTier["1K"] != 0 {
		t.Errorf("今天的新账漏进昨天了: %v", y.ImagesByTier)
	}
	// 今天是活的：只算今天那一张
	if t2 := v.Daily[1]; t2.ImagesByTier["1K"] != 1 || t2.CostCNYMicro != v.Day.CostCNYMicro {
		t.Errorf("今天 = %+v，应与 Day 一致 %+v", t2, v.Day)
	}
}

func TestDailyPruneKeepsLatest(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 9, 1, 10, 0, 0, 0, time.UTC))
	for i := 0; i < HistDays+10; i++ {
		e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
		adv(24 * time.Hour)
	}
	v := e.Snapshot()
	if len(v.Daily) != HistDays {
		t.Fatalf("保留 %d 天，want %d", len(v.Daily), HistDays)
	}
	if got := v.Daily[len(v.Daily)-1].Date; got != "2026-10-10" {
		t.Errorf("最新一天 = %s want 2026-10-10", got)
	}
	if got := v.Daily[0].Date; got != "2026-09-11" {
		t.Errorf("最早一天 = %s want 2026-09-11（30 天窗口）", got)
	}
	// 裁剪只动历史，累计口径不受影响
	if v.Total.Count != HistDays+10 {
		t.Errorf("Total.Count = %d want %d", v.Total.Count, HistDays+10)
	}
}

func TestDailyMarshalRoundTrip(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 10, 28, 10, 0, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	adv(24 * time.Hour)
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	b, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	e2 := New(table(), 0)
	e2.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	if err := e2.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	a, c := e.Snapshot().Daily, e2.Snapshot().Daily
	if len(a) != len(c) {
		t.Fatalf("按天条目 %d vs %d", len(a), len(c))
	}
	for i := range a {
		if a[i].Date != c[i].Date || a[i].Count != c[i].Count || a[i].Success != c[i].Success {
			t.Errorf("第 %d 天不一致: %+v vs %+v", i, a[i], c[i])
		}
	}
}

// ---- 测试组 ⑬（FR-8.10）：今日按小时 ----

// 小时账本只在今天有效：跨日必须清零，昨天的图形走 Daily。
func TestHourlyResetsOnDayRoll(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 10, 29, 9, 0, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 429, Kind: classify.ErrRateLimit})

	v := e.Snapshot()
	if len(v.TodayHours) != 1 || v.TodayHours[0].Hour != 9 {
		t.Fatalf("小时账本 = %+v want 只有 9 点一行", v.TodayHours)
	}
	if h := v.TodayHours[0]; h.Count != 2 || h.Success != 1 || h.Fail != 1 {
		t.Errorf("9 点 = %d 次 / 成功 %d / 失败 %d want 2/1/1", h.Count, h.Success, h.Fail)
	}

	adv(24 * time.Hour)
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})

	v = e.Snapshot()
	if len(v.TodayHours) != 1 || v.TodayHours[0].Hour != 9 || v.TodayHours[0].Count != 1 {
		t.Errorf("跨日后小时账本 = %+v want 只剩今天 9 点的 1 次", v.TodayHours)
	}
}

// 产出量（金额/秒数）是按小时的差值归集的，跨小时不得串账。
func TestHourlyAttributionOfCost(t *testing.T) {
	e, adv := clockEngine(time.Date(2026, 10, 29, 12, 10, 0, 0, time.UTC))
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 2, SizeTier: "2K"})
	adv(50 * time.Minute) // 13:00
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 1, SizeTier: "1K"})

	v := e.Snapshot()
	want := map[int]int{12: 1, 13: 1} // 每小时各一次请求；张数只在当天账本里
	if len(v.TodayHours) != 2 {
		t.Fatalf("小时条目 = %d want 2: %+v", len(v.TodayHours), v.TodayHours)
	}
	// 单价：2K ¥120/千张 ⇒ 单张 120000 micro；1K ¥70/千张 ⇒ 70000 micro
	wantCost := map[int]int64{12: 240000, 13: 70000}
	var sum int64
	for _, h := range v.TodayHours {
		if h.CostCNYMicro != wantCost[h.Hour] {
			t.Errorf("%d 点的金额 = %d want %d", h.Hour, h.CostCNYMicro, wantCost[h.Hour])
		}
		if h.Count != want[h.Hour] {
			t.Errorf("%d 点 = %d 次 want %d", h.Hour, h.Count, want[h.Hour])
		}
		sum += h.CostCNYMicro
	}
	if sum != v.Day.CostCNYMicro {
		t.Errorf("小时金额合计 = %d，应与当天 %d 相等", sum, v.Day.CostCNYMicro)
	}
}

// 小时账本要落盘（面板重启后「今天」的曲线不能凭空消失）。
func TestHourlyMarshalRoundTrip(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 4, SizeTier: "1K"})

	blob, err := e.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	e2 := New(table(), 0)
	e2.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	if err := e2.Unmarshal(blob); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	h1, h2 := e.Snapshot().TodayHours, e2.Snapshot().TodayHours
	if len(h1) != len(h2) || len(h1) == 0 {
		t.Fatalf("小时账本 = %d / %d want 相等且非空", len(h1), len(h2))
	}
	for i := range h1 {
		if h1[i] != h2[i] {
			t.Errorf("第 %d 行 = %+v want %+v", i, h2[i], h1[i])
		}
	}
}

// m05107 的回归锁：老 state.json（只有每 key 计数、没有 Accum.count）加载后，
// 趋势图的「调用」必须与 key 卡片的「今日」对得上，且重复加载不得二次累加。
func TestLegacyCountBackfill(t *testing.T) {
	legacy := []byte(`{"per_key":{"k1":{"total":40,"today":32,"success":30,"fail":0}},
		"day":{"cost_cny_micro":1000},"total":{"cost_cny_micro":1000},"today":"2026-10-29",
		"today_hours":[{"hour":9,"count":5}]}`)

	e, _ := clockEngine(time.Date(2026, 10, 29, 14, 20, 0, 0, time.UTC))
	if err := e.Unmarshal(legacy); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	v := e.Snapshot()
	if v.Day.Count != 32 {
		t.Errorf("今日次数 = %d want 32（老数据以每 key 之和为准）", v.Day.Count)
	}
	if v.Total.Count != 40 {
		t.Errorf("累计次数 = %d want 40（每 key 的 total 之和）", v.Total.Count)
	}
	var hours int
	for _, h := range v.TodayHours {
		hours += h.Count
	}
	if hours != 32 {
		t.Errorf("小时账本合计 = %d want 32（差额挂到加载时所在的小时）", hours)
	}
	// 已有的 9 点那格不能被对账覆盖掉（对账必须在 p.Hours 恢复之后跑）
	var h9 int
	for _, h := range v.TodayHours {
		if h.Hour == 9 {
			h9 = h.Count
		}
	}
	if h9 != 5 {
		t.Errorf("9 点 = %d want 5（历史小时账本不能被覆盖）", h9)
	}

	// 再存再读：gap 已为 0，不得翻倍
	blob, err := e.Marshal()
	if err != nil {
		t.Fatalf("Marshal: %v", err)
	}
	e2, _ := clockEngine(time.Date(2026, 10, 29, 15, 0, 0, 0, time.UTC))
	if err := e2.Unmarshal(blob); err != nil {
		t.Fatalf("Unmarshal#2: %v", err)
	}
	if got := e2.Snapshot().Day.Count; got != 32 {
		t.Errorf("二次加载后今日次数 = %d want 32（不得累加）", got)
	}
	e2.Apply(Row{KeyID: "k1", Class: ECChat, Status: 200})
	if got := e2.Snapshot().Day.Count; got != 33 {
		t.Errorf("新请求后 = %d want 33", got)
	}
}

// FR-8.11（用户 m06034）：统计页要分得清「文本几次 / 图片几张 / 视频几秒」。
// 顺带锁死一个回归：全新引擎（没走 Restore）day/total 的后加 map 必须可用，
// 否则第一次 Apply 就 panic（nil map 写入）。
func TestByClassCountingOnFreshEngine(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/chat/completions", Class: ECChat, Status: 200})
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/images/generations", Class: ECImages, Status: 200, SizeTier: "1K", Images: 2})
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/videos", Class: ECVideoCreate, Status: 200, TaskID: "v1", ReqSeconds: 5, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Endpoint: "/agnesapi", Class: ECVideoPoll, Status: 200, TaskID: "v1"})
	// 秒数走两阶段结算（FR-8.6）：轮询到 completed 才写返回秒
	e.SettleVideo("v1", 4, "720P")

	v := e.Snapshot()
	if got := v.Day.ClassCount(ECChat); got != 1 {
		t.Errorf("day chat 次数 = %d want 1", got)
	}
	if got := v.Total.ClassCount(ECImages); got != 1 {
		t.Errorf("total images 次数 = %d want 1", got)
	}
	if got := v.Day.ClassCount(ECVideoCreate) + v.Day.ClassCount(ECVideoPoll); got != 2 {
		t.Errorf("day video 次数 = %d want 2", got)
	}
	sec, est := v.Day.VideoSeconds()
	if sec != 4 || est {
		t.Errorf("视频秒 = %d estimated=%v want 4 false", sec, est)
	}
	if v.Day.ImagesByTier["1K"] != 2 {
		t.Errorf("图片张数 = %d want 2", v.Day.ImagesByTier["1K"])
	}
	// 旧 state.json 没有 by_class：读不得 panic。
	var legacy Accum
	if legacy.ClassCount(ECChat) != 0 {
		t.Errorf("legacy Accum 应为 0")
	}
}

// FR-8.14（用户 m06649：统计页要看得见每把号出了几张图、几秒视频）：
// 产出量必须按 key 落账，且视频秒数归「建单那把号」而不是轮询那把号。
func TestPerKeyOutputAccounting(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/images/generations", Class: ECImages,
		Status: 200, Kind: classify.ErrNone, Images: 2, SizeTier: "1K"})
	e.Apply(Row{KeyID: "k2", Endpoint: "/v1/videos", Class: ECVideoCreate, Model: "agnes-video-2.5",
		Status: 200, Kind: classify.ErrNone, TaskID: "vid_9", ReqSeconds: 5, SizeTier: "720P"})
	// 轮询由另一把号代发（换号/重启后手查都会这样）
	e.Apply(Row{KeyID: "k3", Endpoint: "/agnesapi", Class: ECVideoPoll,
		Status: 200, Kind: classify.ErrNone, TaskID: "vid_9", RetSeconds: 4, SizeTier: "720P"})

	v := e.Snapshot()
	if got := v.PerKey["k1"].TodayOut.ImagesByTier["1K"]; got != 2 {
		t.Errorf("k1 图片张数 = %d want 2", got)
	}
	if got := v.PerKey["k2"].TodayOut.RetSeconds; got != 4 {
		t.Errorf("秒数应归建单的 k2，实际 k2 = %d", got)
	}
	if got := v.PerKey["k3"].TodayOut.RetSeconds; got != 0 {
		t.Errorf("只发了轮询请求的 k3 不该拿到秒数，实际 = %d", got)
	}
	if got := v.PerKey["k2"].TodayOut.VideosByTier["720P"]; got != 1 {
		t.Errorf("k2 任务数 = %d want 1", got)
	}
	if got := v.PerKey["k2"].Out.RetSeconds; got != 4 {
		t.Errorf("累计口径也须同步，k2.Out = %d", got)
	}

	// 跨日：今日产出清零，累计保留
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/chat/completions", Class: ECChat,
		Status: 200, Kind: classify.ErrNone, TS: time.Date(2026, 10, 30, 1, 0, 0, 0, time.UTC)})
	v = e.Snapshot()
	if len(v.PerKey["k1"].TodayOut.ImagesByTier) != 0 {
		t.Errorf("跨日后今日图片仍挂着 %v", v.PerKey["k1"].TodayOut.ImagesByTier)
	}
	if v.PerKey["k1"].Out.ImagesByTier["1K"] != 2 {
		t.Errorf("跨日后累计应保留，实际 %v", v.PerKey["k1"].Out.ImagesByTier)
	}

	// 快照必须是深拷：拿到 View 之后再来一笔，不能改写已交给 admin 的那份
	before := v.PerKey["k1"].Out.ImagesByTier["1K"]
	e.Apply(Row{KeyID: "k1", Endpoint: "/v1/images/generations", Class: ECImages,
		Status: 200, Kind: classify.ErrNone, Images: 3, SizeTier: "1K"})
	if v.PerKey["k1"].Out.ImagesByTier["1K"] != before {
		t.Errorf("快照被后续 Apply 改写了（浅拷 map）：%d → %d", before, v.PerKey["k1"].Out.ImagesByTier["1K"])
	}
}

// FR-8.15：待结算视频必须能跨重启活着。
// 落不下来的话，用户点一次「重启服务」换版本，面板的「在跑视频」就归零，
// 而实际上游那几单还在跑 —— 这是谎报，不是刷新。
func TestPendingVideoSurvivesRestart(t *testing.T) {
	pr := &PricingTable{VideoPerSec: map[string]float64{"720P": 0.15}, FlashPerSec: 0,
		ImagePer1k: map[string]float64{"1K": 70}, Src: "test"}
	now := time.Now()
	e := New(pr, 100)
	e.SetClock(func() time.Time { return now })
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5-flash",
		Status: 200, TaskID: "vid-9", ReqSeconds: 5, SizeTier: "720P"})
	if got := e.Snapshot().PendingVideo; got != 1 {
		t.Fatalf("建单后待结算应为 1，实得 %d", got)
	}

	b, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	e2 := New(pr, 100)
	e2.SetClock(func() time.Time { return now })
	if err := e2.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got := e2.Snapshot().PendingVideo; got != 1 {
		t.Fatalf("重启后待结算必须仍是 1，实得 %d（没落盘？）", got)
	}
	// 恢复出来的那单还得能结算，且秒数归到建单号（FR-8.14 的归账链不能断）。
	e2.Apply(Row{KeyID: "k2", Class: ECVideoPoll, Status: 200, TaskID: "vid-9", RetSeconds: 4})
	v := e2.Snapshot()
	if v.PendingVideo != 0 {
		t.Errorf("结算后应清空待结算，实得 %d", v.PendingVideo)
	}
	if got := v.PerKey["k1"].TodayOut.RetSeconds; got != 4 {
		t.Errorf("秒数应归建单号 k1（轮询由 k2 代发），实得 k1=%d", got)
	}
	if got := v.PerKey["k2"].TodayOut.RetSeconds; got != 0 {
		t.Errorf("代发轮询的 k2 不该拿到秒数，实得 %d", got)
	}

	// 七天没回查的单子 = 客户端弃单，不得永远挂在「在跑视频」上。
	e3 := New(pr, 100)
	e3.SetClock(func() time.Time { return now.Add(7 * time.Hour) })
	if err := e3.Unmarshal(b); err != nil {
		t.Fatal(err)
	}
	if got := e3.Snapshot().PendingVideo; got != 0 {
		t.Errorf("超过 %v 的待结算必须丢掉，实得 %d", pendingStale, got)
	}
}

// 旧版 state.json 没有 pending 键：必须视为零值而不是报错（C-10 schema 只增）。
func TestUnmarshalWithoutPendingFieldIsFine(t *testing.T) {
	pr := &PricingTable{VideoPerSec: map[string]float64{"720P": 0.15}, Src: "test"}
	e := New(pr, 100)
	e.SetClock(func() time.Time { return time.Date(2026, 10, 31, 12, 0, 0, 0, time.UTC) }) // 与 JSON today 一致
	if err := e.Unmarshal([]byte(`{"per_key":{},"day":{"count":3},"total":{"count":3},"today":"2026-10-31","by_endpoint":{},"by_model":{},"fail_log":[]}`)); err != nil {
		t.Fatal(err)
	}
	if got := e.Snapshot().PendingVideo; got != 0 {
		t.Errorf("旧状态该是 0，实得 %d", got)
	}
	if got := e.Snapshot().Day.Count; got != 3 {
		t.Errorf("旧账本该照常恢复（看 Day.Count；TodayCount 是 Σ per_key.Today，旧状态没逐 key 数就是 0，别拿它当判据），实得 %d", got)
	}
}

// FR-8.17：趋势图要能按小时画图片张数，所以小时账本必须记 Images。
func TestHourStatCarriesImages(t *testing.T) {
	e := New(table(), 0)
	e.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	base := time.Date(2026, 11, 5, 8, 30, 0, 0, time.Local)
	e.SetClock(func() time.Time { return base })
	// 8 点出 2 张
	e.Apply(Row{ReqID: "r1", Endpoint: "/v1/images/generations", Class: ECImages, Model: "m",
		KeyID: "k1", Status: 200, Kind: classify.ErrNone, Images: 2, SizeTier: "1K"})
	// 挪到 9 点再出 5 张
	e.SetClock(func() time.Time { return base.Add(time.Hour) })
	e.Apply(Row{ReqID: "r2", Endpoint: "/v1/images/generations", Class: ECImages, Model: "m",
		KeyID: "k1", Status: 200, Kind: classify.ErrNone, Images: 5, SizeTier: "1K"})

	v := e.Snapshot()
	var h8, h9 int
	for _, hs := range v.TodayHours {
		if hs.Hour == 8 {
			h8 = hs.Images
		}
		if hs.Hour == 9 {
			h9 = hs.Images
		}
	}
	if h8 != 2 || h9 != 5 {
		t.Fatalf("小时张数记账错：8 点应 2（实得 %d），9 点应 5（实得 %d）", h8, h9)
	}
	// 按天账本靠 images_by_tier（本来就有），趋势图日档要能求和出 7
	tier := v.Day.ImagesByTier
	if got := tier["1K"]; got != 7 {
		t.Fatalf("日档 1K 应 7 张，实得 %d", got)
	}
}

// FR-8.18 账本对账：旧 state.json 的四种「同屏互相打脸」必须加载后自洽。
// 病理全部取自 2026-10-30 的真实 state.json（用户 m08015「今日产出为什么和上面对不上」）：
// ① day 有 images_by_tier 却没 images 标量（面板今日产出显示 0 张）；
// ② total.count(824) < day.count(959) —— 累计比今日还小；
// ③ per_key today(328) > total(73)；
// ④ 按天行 count(1491) 与同日活账(959) 两份数（v1.24 之前的 JSON 影子字段）。
func TestReconcileLedgerFixesContradictions(t *testing.T) {
	raw := `{"per_key":{"aaaa":{"total":73,"success":70,"fail":3,"today":328,"today_success":300,"today_fail":0,"by_kind":{"chat":10,"image":63},"by_class":{"images":63,"video_create":10},"out":{"images_by_tier":{"1K":320,"2K":8}},"today_out":{"images_by_tier":{"1K":320,"2K":8}}}},"day":{"count":959,"success":900,"fail":59,"polls":887,"images_by_tier":{"1K":243,"2K":8},"videos_by_tier":{"720P":12},"by_class":{"chat":6,"images":161,"video_create":23,"video_poll":887,"other":2}},"total":{"count":824,"success":800,"fail":24,"polls":0,"images_by_tier":{"1K":243,"2K":8},"videos_by_tier":{"720P":12}},"today":"2026-10-30","by_endpoint":{},"by_model":{},"fail_log":[],"days":{"2026-10-30":{"date":"2026-10-30","count":1491,"success":1400,"fail":91,"polls":887,"images_by_tier":{"1K":243,"2K":8}}},"today_hours":[{"hour":15,"count":10,"success":9,"fail":1}]}`
	e := New(table(), 0)
	e.SetClock(func() time.Time { return time.Date(2026, 10, 30, 12, 0, 0, 0, time.UTC) }) // 与 JSON today 一致
	if err := e.Unmarshal([]byte(raw)); err != nil {
		t.Fatalf("Unmarshal: %v", err)
	}
	v := e.Snapshot()
	d := v.Day
	if d.Images != 251 {
		t.Errorf("day.images=%d 应为 Σ images_by_tier=251（面板今日产出的读数）", d.Images)
	}
	if v.Total.Images != 251 {
		t.Errorf("total.images=%d 应为 251", v.Total.Images)
	}
	if v.Total.Count < d.Count {
		t.Errorf("total.count=%d < day.count=%d：累计必须 ≥ 今日", v.Total.Count, d.Count)
	}
	if v.Total.Success < d.Success || v.Total.Fail < d.Fail || v.Total.Polls < d.Polls {
		t.Errorf("累计的成败/轮询必须各自 ≥ 今日：%+v vs %+v", v.Total, d)
	}
	k := v.PerKey["aaaa"]
	if k.Total < k.Today {
		t.Errorf("per_key total=%d < today=%d", k.Total, k.Today)
	}
	if k.Out.Images != 328 || k.TodayOut.Images != 328 {
		t.Errorf("per_key 出图张数 out=%d today=%d，应各自等于 Σ 分档=328", k.Out.Images, k.TodayOut.Images)
	}
	// ④ 按天行与活账同源：面板按天读数不许再出现 1491
	for _, row := range v.Daily {
		if row.Date == "2026-10-30" {
			if row.Count != d.Count {
				t.Errorf("按天行 count=%d 与今日活账 %d 不同源", row.Count, d.Count)
			}
			if row.Images != 251 {
				t.Errorf("按天行 images=%d 应为 251", row.Images)
			}
		}
	}
	// 今日次数与轮询读活账（不再 Σ per_key —— 轮询可能打在已停用的号上）
	if got := e.TodayCount(); got != d.Count {
		t.Errorf("TodayCount=%d 应等于 day.count=%d", got, d.Count)
	}
	if got := e.TodayPolls(); got != d.Polls {
		t.Errorf("TodayPolls=%d 应等于 day.polls=%d", got, d.Polls)
	}
}

// 对账必须幂等：跑两次不许再改动（否则每次重启都往上抬一次数）。
func TestReconcileIsIdempotent(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECImages, Status: 200, Images: 2, SizeTier: "1K"})
	first, err := e.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	f := New(table(), 0)
	f.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	if err := f.Unmarshal(first); err != nil {
		t.Fatal(err)
	}
	second, err := f.Marshal()
	if err != nil {
		t.Fatal(err)
	}
	g := New(table(), 0)
	g.SetClock(func() time.Time { return time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC) })
	if err := g.Unmarshal(second); err != nil {
		t.Fatal(err)
	}
	third, _ := g.Marshal()
	if string(second) != string(third) {
		t.Errorf("第二次加载又改了账本：\n%s\n%s", second, third)
	}
}

// FR-8.22：在跑视频按建单号拆分。建单进 pending、终态回查出 pending，
// Snapshot.PendingByKey 与 /status 的 pending_video 同源同和。
func TestPendingByKeySplitsInflightVideos(t *testing.T) {
	e := newEngine()
	mk := func(key, id string) Row {
		return Row{KeyID: key, Class: ECVideoCreate, Model: "agnes-video-2.5",
			Status: 200, Kind: classify.ErrNone, TaskID: id, ReqSeconds: 5, SizeTier: "720P"}
	}
	e.Apply(mk("k1", "va"))
	e.Apply(mk("k1", "vb"))
	e.Apply(mk("k2", "vc"))

	v := e.Snapshot()
	if v.PendingVideo != 3 {
		t.Fatalf("PendingVideo = %d, want 3", v.PendingVideo)
	}
	if v.PendingByKey["k1"] != 2 || v.PendingByKey["k2"] != 1 {
		t.Fatalf("PendingByKey = %v, want k1:2 k2:1", v.PendingByKey)
	}

	// 终态回查（轮询带 RetSeconds）即从徽标消失。
	e.Apply(Row{KeyID: "k2", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "vc", RetSeconds: 4, SizeTier: "720P"})
	v = e.Snapshot()
	if _, ok := v.PendingByKey["k2"]; ok {
		t.Fatalf("settled task still in PendingByKey: %v", v.PendingByKey)
	}
	if v.PendingByKey["k1"] != 2 {
		t.Fatalf("PendingByKey[k1] = %d, want 2", v.PendingByKey["k1"])
	}

	// 全部结算后字段整体消失（omitempty）。
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "va", RetSeconds: 4, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "vb", RetSeconds: 4, SizeTier: "720P"})
	if v = e.Snapshot(); v.PendingVideo != 0 || v.PendingByKey != nil {
		t.Fatalf("after settle: PendingVideo=%d PendingByKey=%v, want 0/nil", v.PendingVideo, v.PendingByKey)
	}
}

// FR-8.23：按类别的成功数。「建单 N 次 · 成功 M 次」——ByClass 含失败，
// 光看它分不清「没跑」和「跑了没成」；被换掉的号只进失败桶（②），不进类别计数。
func TestClassOKCounters(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200,
		Kind: classify.ErrNone, TaskID: "v1", ReqSeconds: 5, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 502,
		Kind: classify.ErrUpstream5xx, ReqSeconds: 5, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k2", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200,
		Kind: classify.ErrNone, TaskID: "v2", ReqSeconds: 5, SizeTier: "720P"})
	// k1 失败后换 k2 建单成功：k2 计 2 次建单 2 次成功，k1 的类别计数不含换号那次
	e.Apply(Row{KeyID: "k2", RotationFrom: []string{"k1"}, Class: ECVideoCreate,
		Model: "agnes-video-2.5", Status: 200, Kind: classify.ErrNone, TaskID: "v3",
		ReqSeconds: 5, SizeTier: "720P"})

	pk := e.PerKey()
	k1 := pk["k1"]
	if k1.TodayByClass["video_create"] != 2 || k1.TodayClassOK["video_create"] != 1 {
		t.Fatalf("k1 class=%v ok=%v, want video_create 2 / ok 1", k1.TodayByClass, k1.TodayClassOK)
	}
	if k1.ClassOK["video_create"] != 1 {
		t.Fatalf("k1 lifetime ClassOK = %v", k1.ClassOK)
	}
	k2 := pk["k2"]
	if k2.TodayByClass["video_create"] != 2 || k2.TodayClassOK["video_create"] != 2 {
		t.Fatalf("k2 class=%v ok=%v, want 2/2", k2.TodayByClass, k2.TodayClassOK)
	}
}

// FR-8.24：手动放弃在跑任务——从 pending 删除且**不记产出**（结果已取不回，
// 按估算秒数记账等于编造）。未知 task_id 返回 false。
func TestDiscardPendingRemovesWithoutAccounting(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200,
		Kind: classify.ErrNone, TaskID: "vgone", ReqSeconds: 5, SizeTier: "720P"})
	if v := e.Snapshot(); v.PendingVideo != 1 {
		t.Fatalf("建单后 pending=%d, want 1", v.PendingVideo)
	}
	if !e.DiscardPending("vgone") {
		t.Fatal("DiscardPending 应命中")
	}
	if v := e.Snapshot(); v.PendingVideo != 0 || v.Day.RetSeconds != 0 || v.Day.Estimated != 0 {
		t.Fatalf("放弃后不得记账：pending=%d ret=%d est=%d", v.PendingVideo, v.Day.RetSeconds, v.Day.Estimated)
	}
	if e.DiscardPending("vgone") {
		t.Fatal("重复放弃应返回 false")
	}
}

// FR-8.25：零点后零流量，面板读取（Snapshot）也必须翻日——否则昨天的账被
// 继续当「今天」展示（用户 11-01 实报「过了一天页面没刷新」）。
func TestMidnightRollInSnapshot(t *testing.T) {
	e := newEngine() // 时钟钉在 2026-10-29 12:00
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5", Status: 200,
		Kind: classify.ErrNone, TaskID: "v1", ReqSeconds: 5, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "v1", RetSeconds: 4, SizeTier: "720P"})
	// 拨过零点（不做任何 Apply）
	e.SetClock(func() time.Time { return time.Date(2026, 10, 30, 0, 30, 0, 0, time.UTC) })
	v := e.Snapshot()
	if v.Today != "2026-10-30" {
		t.Fatalf("Snapshot 应翻日到 10-30，实际 %s", v.Today)
	}
	if v.Day.RetSeconds != 0 {
		t.Fatalf("新的一天产出应为 0，实际 %d", v.Day.RetSeconds)
	}
	found := false
	for _, d := range v.Daily {
		if d.Date == "2026-10-29" {
			found = true
			if d.RetSeconds != 4 {
				t.Fatalf("昨日账未固化：10-29 ret=%d want 4", d.RetSeconds)
			}
		}
	}
	if !found {
		t.Fatal("10-29 未归档进 daily")
	}
	// 显式 RollIfNewDay 幂等
	e.RollIfNewDay()
	if v2 := e.Snapshot(); v2.Today != "2026-10-30" {
		t.Fatalf("RollIfNewDay 后日期异常：%s", v2.Today)
	}
}

// FR-8.6 修订（v0.2.38）：结算幂等——同一任务的重复轮询不得重复累加秒数。
// 0.2.37 实测：后台代查 500ms 一次，在跑任务回显秒数被反复入账（704s 幻影）。
func TestSettleIdempotentPerTask(t *testing.T) {
	e := newEngine()
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5-flash", Status: 200,
		Kind: classify.ErrNone, TaskID: "v1", ReqSeconds: 4, SizeTier: "720P"})
	// 第一次 completed 轮询：+4s
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "v1", RetSeconds: 4, SizeTier: "720P"})
	// 重复轮询（客户端再查/缓存外直查）：不得再累计
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "v1", RetSeconds: 4, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "v1", RetSeconds: 4, SizeTier: "720P"})
	if v := e.Snapshot(); v.Day.RetSeconds != 4 {
		t.Fatalf("重复结算未去重：RetSeconds=%d want 4", v.Day.RetSeconds)
	}
	// 不同任务独立计数
	e.Apply(Row{KeyID: "k1", Class: ECVideoCreate, Model: "agnes-video-2.5-flash", Status: 200,
		Kind: classify.ErrNone, TaskID: "v2", ReqSeconds: 6, SizeTier: "720P"})
	e.Apply(Row{KeyID: "k1", Class: ECVideoPoll, Status: 200, Kind: classify.ErrNone,
		TaskID: "v2", RetSeconds: 6, SizeTier: "720P"})
	if v := e.Snapshot(); v.Day.RetSeconds != 10 {
		t.Fatalf("第二任务结算后 RetSeconds=%d want 10", v.Day.RetSeconds)
	}
}
