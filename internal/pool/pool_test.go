package pool

import (
	"strings"
	"testing"
	"time"

	"agnesproxy/internal/classify"
)

// 测试组 ②：key 池与冷却状态机，含 C-7「健康判据唯一入口」回归锁。

var clock = time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)

func newPool(t *testing.T, ids ...string) *Pool {
	t.Helper()
	paidID := ""
	if len(ids) > 0 {
		paidID = ids[0] // 约定：第一个是付费 key
	}
	p := New(DefaultConfig(), ids,
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(id string) bool { return id == paidID })
	p.SetClock(func() time.Time { return clock })
	return p
}

func snap(p *Pool, id string) Snapshot {
	for _, s := range p.List() {
		if s.ID == id {
			return s
		}
	}
	return Snapshot{}
}

// orderOf 把 List 的顺序取成 id 切片：断言顺序时反复要用，别每处都写一遍循环。
func orderOf(p *Pool) []string {
	var out []string
	for _, s := range p.List() {
		out = append(out, s.ID)
	}
	return out
}

// 测试组 ②（v1.10 改判）：列表顺序就是优先级，不再有「付费优先 + 最久未用」的
// 自动排序（User (m03275)：「key 类别可以排序，默认上面的优先，触发限流才走下面」）。
func TestPickFollowsListOrder(t *testing.T) {
	p := newPool(t, "paid", "a1", "a2")
	got := p.Pick(EPChat, "")
	if got == nil || got.ID != "paid" {
		t.Fatalf("首轮应选列表第一把，得 %+v", got)
	}
	// 第一把健康就一直用它：不轮换、不 LRU。顺序是用户排的，替它决定反而不可预测。
	for i := 0; i < 3; i++ {
		if got := p.Pick(EPChat, ""); got == nil || got.ID != "paid" {
			t.Fatalf("第一把健康时应一直用它，第 %d 次得 %+v", i+2, got)
		}
	}
	// 第一把被限流（进冷却）才轮到第二把；第二把也不会因为「刚才用过」而让给第三把。
	p.Penalize("paid", classify.DimKeyEndpoint, time.Minute, StateCooldown, "429 ep=chat")
	a := p.Pick(EPChat, "")
	if a == nil || a.ID != "a1" {
		t.Fatalf("第一把冷却后应给第二把 a1，得 %+v", a)
	}
	if b := p.Pick(EPChat, ""); b == nil || b.ID != "a1" {
		t.Errorf("第二把健康时应继续用它（不轮换），得 %+v", b)
	}
	// 全冷却后按顺序依次往下：a2 是最后一把，它也不健康才回 nil。
	p.Penalize("a1", classify.DimKeyEndpoint, time.Minute, StateCooldown, "429 ep=chat")
	if c := p.Pick(EPChat, ""); c == nil || c.ID != "a2" {
		t.Fatalf("前两把冷却后应给 a2，得 %+v", c)
	}
	p.Penalize("a2", classify.DimKeyEndpoint, time.Minute, StateCooldown, "429 ep=chat")
	if p.Pick(EPChat, "") != nil {
		t.Error("全池冷却时不该给 key（C-7 唯一入口不能绕过）")
	}
}

// List 必须按优先级排（面板照这个画上移/下移，顺序错了按钮就是假的）。
// 优先级 = key.txt 行序（FR-3.12），所以 reload 换顺序时**以文件为准**。
func TestListFollowsFileOrderAfterReload(t *testing.T) {
	p := newPool(t, "a", "b", "c")
	got := orderOf(p)
	if strings.Join(got, ",") != "a,b,c" {
		t.Fatalf("List 应按文件顺序，得 %v", got)
	}
	// 用户手改 key.txt 换了顺序，/reload 必须让新顺序生效 ——
	// 否则面板显示的是文件的顺序、实际选号用的是内存里的旧顺序。
	p.Reload([]string{"c", "a", "b", "d"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	got = orderOf(p)
	if strings.Join(got, ",") != "c,a,b,d" {
		t.Fatalf("reload 应按文件顺序重排为 c,a,b,d，得 %v", got)
	}
	// 选号也确实按新顺序（不是只有 List 变了）。
	if c := p.Pick(EPChat, ""); c == nil || c.ID != "c" {
		t.Fatalf("reload 后第一把应是 c，得 %+v", c)
	}
	// 删掉的一把不留在顺序里。
	p.Reload([]string{"b"}, func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	got = orderOf(p)
	if strings.Join(got, ",") != "b" {
		t.Fatalf("reload 后只应剩 b，得 %v", got)
	}
	if p.Pick(EPChat, "") == nil {
		t.Error("只剩一把健康的 key 时仍须可用")
	}
}

// C-7 回归锁（参考实现的真实事故：粘性路由直调 AuthByUID 绕过 healthy()，
// 登录态失效的号被永久粘住，每请求白打一次必 401 的上游）。
// 任何惩罚维度生效后，PickByID 必须拒绝，且与 Healthy() 判定一致。
func TestPickByIDCannotBypassHealth(t *testing.T) {
	cases := []struct {
		name string
		fn   func(p *Pool)
		// 仍应可用的维度（防止冷却越界误冻）
		stillOK func(p *Pool) bool
	}{
		{"key-cooldown", func(p *Pool) {
			p.Penalize("f1", classify.DimKey, time.Minute, StateCooldown, "quota")
		}, func(p *Pool) bool { return p.Healthy("f2", EPChat, "") }},
		{"key-dead", func(p *Pool) {
			p.Penalize("f1", classify.DimKey, 0, StateDead, "invalid api key")
		}, func(p *Pool) bool { return p.Healthy("f2", EPChat, "") }},
		{"manual-disabled", func(p *Pool) {
			p.SetDisabled("f1", true, "用户手动")
		}, func(p *Pool) bool { return p.Healthy("paid", EPChat, "") }},
		{"endpoint-cooling", func(p *Pool) {
			p.Penalize("f1", classify.DimKeyEndpoint, time.Minute, StateCooldown, "rate limit ep=images")
		}, func(p *Pool) bool { return p.Healthy("f1", EPChat, "") }},
		{"model-cooling", func(p *Pool) {
			p.Penalize("f1", classify.DimKeyModel, time.Minute, StateCooldown, "no permission model=agnes-image-2.5-flash")
		}, func(p *Pool) bool { return p.Healthy("f1", EPImages, "agnes-image-2.0-flash") }},
	}
	for _, c := range cases {
		p := newPool(t, "paid", "f1", "f2")
		c.fn(p)
		if k, ok := p.PickByID("f1", EPImages, "agnes-image-2.5-flash"); ok {
			t.Errorf("%s: PickByID 绕过了健康判据，给出 %+v", c.name, k)
		}
		if p.Healthy("f1", EPImages, "agnes-image-2.5-flash") {
			t.Errorf("%s: Healthy() 与 PickByID 判据不一致", c.name)
		}
		if !c.stillOK(p) {
			t.Errorf("%s: 惩罚越界误冻了不该冻的维度", c.name)
		}
	}
}

// 轮换必须能覆盖整池（FR-3.7 上限=池大小的前提），且全试过后必须停手（防死循环）。
func TestPickExcludingCoversWholePoolThenStops(t *testing.T) {
	p := newPool(t, "a", "b", "c")
	tried := map[string]bool{}
	for i := 0; i < 10; i++ {
		k := p.PickExcluding(EPChat, "", tried)
		if k == nil {
			break
		}
		tried[k.ID] = true
	}
	if len(tried) != 3 {
		t.Fatalf("只试到 %d 把（want 3）: %v", len(tried), tried)
	}
	if k := p.PickExcluding(EPChat, "", tried); k != nil {
		t.Errorf("全部试过了还给 key，轮换会死循环: %+v", k)
	}
}

// FR-3.11：端点类冷却只冻那一类。视频 429 不得影响文本（视频 RPM 只有 2–5）。
func TestEndpointCoolingIsScoped(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.Penalize("k1", classify.DimKeyEndpoint, time.Minute, StateCooldown, "429 ep=video_create")
	if p.Healthy("k1", EPVideoCreate, "") {
		t.Error("video_create 仍在冷却却判健康")
	}
	for _, ep := range []Endpoint{EPChat, EPImages, EPVideoPoll} {
		if !p.Healthy("k1", ep, "") {
			t.Errorf("%s 被误冻", ep)
		}
	}
	clock = clock.Add(2 * time.Minute) // 到期自动恢复，无需显式清
	if !p.Healthy("k1", EPVideoCreate, "") {
		t.Error("冷却到期未自动恢复")
	}
}

// C-8 硬约束：单 key 池受罚即全站瘫，必须不施加任何账号级惩罚。
func TestSingleKeyPoolNeverPenalizes(t *testing.T) {
	p := newPool(t, "only")
	if !p.Single() {
		t.Fatal("未识别为单 key 池")
	}
	p.ApplyResult("only", classify.Result{Kind: classify.ErrQuota, Duration: time.Hour, HasDur: true}, EPChat, "")
	p.Penalize("only", classify.DimKey, time.Hour, StateDead, "invalid api key")
	k := p.Pick(EPChat, "")
	if k == nil || k.ID != "only" {
		t.Fatalf("单 key 池必须永远发号（否则把自己锁死），得 %+v", k)
	}
	if !p.Healthy("only", EPChat, "") {
		t.Error("单 key 池被冷却/标死了")
	}
	if s := snap(p, "only"); !strings.Contains(s.Reason, "单 key") {
		t.Errorf("免罚不等于不留痕，面板要能解释: %+v", s)
	}
	if p.ProbeDue("only", time.Hour, time.Hour) {
		t.Error("单 key 池不该安排探活")
	}
}

// 连续同类错误升档（FR-3.6），成功一次清零。
func TestNoteErrorThreshold(t *testing.T) {
	p := newPool(t, "paid", "f1")
	for i := 1; i < 3; i++ {
		if p.NoteError("f1", "upstream_5xx", false) {
			t.Fatalf("第 %d 次就升档了，want 阈值 3", i)
		}
	}
	if !p.NoteError("f1", "upstream_5xx", false) {
		t.Error("第 3 次未升档")
	}
	if snap(p, "f1").ErrCount != 3 {
		t.Errorf("计数 = %d, want 3", snap(p, "f1").ErrCount)
	}
	p.NoteSuccess("f1")
	if s := snap(p, "f1"); s.ErrCount != 0 {
		t.Error("成功未清零 errCount")
	}
	if p.NoteError("f1", "upstream_5xx", false) {
		t.Error("清零后单次即升档")
	}
	// 换一类错误重新计数
	p.NoteSuccess("f1")
	if p.NoteError("f1", "rate_limited", false) || p.NoteError("f1", "upstream_5xx", false) {
		t.Error("不同类错误不该累计")
	}
}

// 401 类走 hard 通道：单次即标死（FR-3.5）。
func TestHardMarkDeadOnce(t *testing.T) {
	p := newPool(t, "paid", "f1")
	if !p.NoteError("f1", "invalid api key", true) {
		t.Fatal("hard 未升档")
	}
	if p.Healthy("f1", EPChat, "") {
		t.Error("hard 升档后仍判健康")
	}
	p.Penalize("f1", classify.DimKey, 0, StateDead, "invalid api key")
	if s := snap(p, "f1"); s.State != StateDead || s.DeadAt.IsZero() {
		t.Errorf("DeadAt 必须记录（探活锚点）: %+v", s)
	}
}

// FR-6.6：探活锚点 = 首次标死时刻，重复标死不续期；每探一次退避翻倍。
func TestDeadAnchorAndProbeBackoff(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.Penalize("k1", classify.DimKey, 0, StateDead, "invalid api key")
	first := snap(p, "k1").DeadAt
	if first.IsZero() {
		t.Fatal("前置条件不成立")
	}
	clock = clock.Add(3 * time.Hour)
	p.Penalize("k1", classify.DimKey, 0, StateDead, "invalid api key")
	if got := snap(p, "k1").DeadAt; !got.Equal(first) {
		t.Errorf("重复标死刷新了锚点（探活窗口被无限推迟）: +%v", got.Sub(first))
	}
	// 探活退避：DeadAt=12:00，base=4h，max=24h ⇒ 窗口依次 16:00 / 20:00 / 04:00(+1d) / 12:00(+1d)
	clock = first.Add(3 * time.Hour) // 15:00
	if p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("未到 4h 窗口就判该探活")
	}
	clock = first.Add(4 * time.Hour) // 16:00：第一次开放
	if !p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("到窗口未判该探活")
	}
	p.MarkProbe("k1") // 探一次（失败）⇒ 下次退避 8h
	if p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("刚探过又判该探（退避未生效）")
	}
	clock = first.Add(8 * time.Hour) // 20:00：第二次开放
	if !p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("8h 窗口未到就关闭")
	}
	p.MarkProbe("k1") // ⇒ 16h
	clock = first.Add(15 * time.Hour)
	if p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("16h 窗口未到就开放")
	}
	clock = first.Add(16 * time.Hour)
	if !p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("16h 后应开放")
	}
	p.MarkProbe("k1") // ⇒ 32h 但封顶 24h
	clock = first.Add(24*time.Hour - time.Second)
	if p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("超过封顶值还在翻倍")
	}
	clock = first.Add(24 * time.Hour)
	if !p.ProbeDue("k1", 4*time.Hour, 24*time.Hour) {
		t.Error("封顶 24h 后应开放")
	}
	p.ClearPenalty("k1") // 探活成功 ⇒ 计数归零
	if s := snap(p, "k1"); s.State != StateOK || s.ProbeCount != 0 {
		t.Errorf("ClearPenalty 未归零: %+v", s)
	}
}

// 手动禁用只能手动解（FR-6.1），自动路径不得越权。
func TestDisabledSurvivesAutoPaths(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.SetDisabled("k1", true, "用户手动")
	p.ClearPenalty("k1")
	if s := snap(p, "k1"); s.State != StateDisabled {
		t.Errorf("ClearPenalty 解掉了手动禁用: %+v", s)
	}
	p.ClearPenaltyAll()
	if s := snap(p, "k1"); s.State != StateDisabled {
		t.Errorf("重载自愈解掉了手动禁用: %+v", s)
	}
	if !p.SetDisabled("k1", false, "") {
		t.Error("手动解禁失败")
	}
	if s := snap(p, "k1"); s.State != StateOK {
		t.Errorf("解禁后状态 %+v", s)
	}
}

// §4.4 惩罚映射表：逐 kind 验证「罚哪一维 / 罚不罚」。
func TestApplyResultPunishmentTable(t *testing.T) {
	healthyAfter := map[classify.Kind]bool{ // 该维度是否仍可用（罚 = false）
		classify.ErrNone:           true,
		classify.ErrAuthInvalid:    false, // 401 → key dead
		classify.ErrAuthScope:      false, // 403 → (key,model) 冷却；但换模型仍可用，见下
		classify.ErrRateLimit:      false, // 429 → (key,endpoint) 冷却
		classify.ErrQuota:          false, // 402 → key 冷却 5h
		classify.ErrUpstream5xx:    false, // 产出型端点（本例 EPImages）5xx ⇒ 端点类软冷却
		classify.ErrParam500:       false, // 尺寸 500 → 模型级
		classify.ErrBadRequest:     true,  // 4xx 不罚
		classify.ErrConflict:       true,  // 409 不罚（重试只会造出更多 409）
		classify.ErrClientGone:     true,  // 499 不罚
		classify.ErrRouteConfig:    true,  // 404 不罚不换（D-13）
		classify.ErrContentBlocked: false,
		classify.ErrNetwork:        true, // 网络类不罚 key
	}
	for k, want := range healthyAfter {
		p := newPool(t, "k1", "k2")
		p.ApplyResult("k1", classify.Result{Kind: k, Reason: "x"}, EPImages, "m1")
		if got := p.Healthy("k1", EPImages, "m1"); got != want {
			t.Errorf("%v: 健康=%v want %v", k, got, want)
		}
	}
	// 403 只冻 (key,model)：同一 key 的其它模型必须仍可用（D-12 的落点）
	p := newPool(t, "k1", "k2")
	p.ApplyResult("k1", classify.Result{Kind: classify.ErrAuthScope, Reason: "no permission"}, EPImages, "m-blocked")
	if p.Healthy("k1", EPImages, "m-blocked") {
		t.Error("被拒模型仍判可用")
	}
	if !p.Healthy("k1", EPImages, "m-other") || !p.Healthy("k1", EPChat, "") {
		t.Error("403 越界误冻了整 key")
	}
	// 429 只冻端点类
	p2 := newPool(t, "k1", "k2")
	p2.ApplyResult("k1", classify.Result{Kind: classify.ErrRateLimit, Reason: "429"}, EPVideoCreate, "")
	if p2.Healthy("k1", EPVideoCreate, "") || !p2.Healthy("k1", EPChat, "") {
		t.Error("429 未落在 (key,video_create) 维度")
	}
	if s := snap(p2, "k1"); s.EndpointCooling[string(EPVideoCreate)] == "" {
		t.Errorf("端点冷却未导出到面板: %+v", s)
	}
}

// 状态导出/回填：key.txt 已删的 id 必须丢弃（FR-2.6 状态文件非真源）；
// unavailable_reason 必须给面板看得懂的话（FR-8.5）。
func TestSnapshotRoundTrip(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.Penalize("k1", classify.DimKey, 0, StateDead, "invalid api key")
	p.MarkProbe("k1")
	p.Penalize("k2", classify.DimKeyEndpoint, time.Minute, StateCooldown, "429 ep=images")
	l := p.List()
	if len(l) != 2 {
		t.Fatalf("List 长度 %d", len(l))
	}
	if !strings.Contains(snap(p, "k1").UnavailableReason, "标死") {
		t.Errorf("dead 缺 unavailable_reason: %+v", snap(p, "k1"))
	}
	p2 := newPool(t, "k1") // k2 已从 key.txt 删除
	p2.Load(l)
	if p2.Size() != 1 {
		t.Errorf("池大小 = %d, want 1（Load 不得凭空造 key）", p2.Size())
	}
	if _, ok := p2.PickByID("k2", EPChat, ""); ok {
		t.Error("Load 把 key.txt 已删的 k2 又造出来了")
	}
	if s := snap(p2, "k1"); s.State != StateDead || s.ProbeCount != 1 {
		t.Errorf("遗留状态/探活计数未恢复: %+v", s)
	}
}

// FR-2.7：重载 key.txt 后自愈自动惩罚（避免历史冷却把新加的 key 挡在门外）。
func TestClearPenaltyAllSelfHeal(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.ApplyResult("k1", classify.Result{Kind: classify.ErrQuota, Reason: "402"}, EPChat, "")
	p.SetDisabled("k2", true, "手动")
	p.ClearPenaltyAll()
	if !p.Healthy("k1", EPChat, "") {
		t.Error("重载后 k1 未自愈")
	}
	if p.Healthy("k2", EPChat, "") {
		t.Error("手动禁用被自愈解掉了")
	}
}

// m06082「视频队列拥堵之后，为什么没用下一个号跑」的回归锁。
// 旧口径「5xx 一律不罚」让一把号连续 54 次 503 之后仍是 video 顺位第一，
// 下一个任务继续撞它。现在：当前请求不重放（Rotatable 仍为 false），
// 但该 key 的 video_create 维度软冷却，下一个请求自然顺位到下一把。
func TestUpstream5xxOnOutputEndpointDemotesKey(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.ApplyResult("k1", classify.Result{Kind: classify.ErrUpstream5xx, Reason: "upstream_5xx http=503"}, EPVideoCreate, "")
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k2" {
		t.Errorf("503 之后下一个视频任务应顺位到 k2，实际 %v", k)
	}
	// 文本不受牵连（防误伤）
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k1" {
		t.Errorf("视频 5xx 不该冻文本通道，期望 k1，实际 %v", k)
	}
	// 轮询维度不罚：任务是谁建的就只能问谁
	p.ApplyResult("k1", classify.Result{Kind: classify.ErrUpstream5xx, Reason: "upstream_5xx http=503"}, EPVideoPoll, "")
	if !p.Healthy("k1", EPVideoPoll, "") {
		t.Error("轮询 5xx 把该 key 的 video_poll 冻住了，已建任务的查询会失败")
	}
	// 恢复时刻可导出（面板要显示「什么时候恢复」）
	if _, ok := p.NextFree("k1", ClassVideo); !ok {
		t.Error("video 类冷却未给出恢复时间")
	}
	if _, ok := p.NextFree("k1", ClassChat); ok {
		t.Error("chat 类没有冷却，不该给出恢复时间")
	}
	// 连续到 Threshold 次升档。默认表里 soft=model=60s 测不出差别，
	// 这里显式给一档更长时长；顺便锁死「Penalize 不得覆写 LastError」
	// ——覆写了 ErrCount 永远回 1，升档就是死代码。
	cfg := DefaultConfig()
	cfg.Model = 10 * time.Minute
	p3 := New(cfg, []string{"k1", "k2"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	p3.SetClock(func() time.Time { return clock })
	for i := 0; i < cfg.Threshold-1; i++ {
		p3.ApplyResult("k1", classify.Result{Kind: classify.ErrUpstream5xx, Reason: "ep=images 503"}, EPImages, "")
	}
	if u, ok := p3.NextFree("k1", ClassImage); !ok || !u.Equal(clock.Add(cfg.Soft)) {
		t.Errorf("阈值前应是软冷却 %v：ok=%v until=%v", cfg.Soft, ok, u)
	}
	p3.ApplyResult("k1", classify.Result{Kind: classify.ErrUpstream5xx, Reason: "ep=images 503"}, EPImages, "")
	if u, ok := p3.NextFree("k1", ClassImage); !ok || !u.Equal(clock.Add(cfg.Model)) {
		t.Errorf("第 %d 次应升档到 %v：ok=%v until=%v", cfg.Threshold, cfg.Model, ok, u)
	}
}

// ---------- FR-9.15：故障过去之后，面板上那行红字必须跟着消失 ----------

// snapOf 取指定 key 的快照（List 的顺序会被优先序影响，别按下标取）。
func (p *Pool) snapOf(id string) Snapshot {
	for _, s := range p.List() {
		if s.ID == id {
			return s
		}
	}
	panic("快照里没有 " + id)
}

func TestStaleReasonClearsWhenKeyIsUsable(t *testing.T) {
	clock := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.Soft = 30 * time.Second
	// 两把号：单 key 池会走 C-8「免罚不留冷却」，测不到冷却到期这条路径
	p := New(cfg, []string{"k1", "k2"}, func(string) string { return "https://apihub.agnes-ai.cn" }, func(string) bool { return false })
	p.SetClock(func() time.Time { return clock })

	res := classify.Result{Kind: classify.ErrRateLimit, Reason: "ep=images rate limited (RPM)"}
	p.ApplyResult("k1", res, EPImages, "")

	snap := p.snapOf("k1")
	if snap.Reason == "" {
		t.Fatalf("冷却进行中就该有原因: %+v", snap)
	}
	if !strings.Contains(snap.UnavailableReason, "冷却") {
		t.Errorf("冷却进行中要说明为什么不可用，got %q", snap.UnavailableReason)
	}

	// 冷却到期：key 又可用了 ⇒ 原因不再对外输出（以前它永远挂着，
	// 用户看到的就是「这把号还在错」）。
	clock = clock.Add(time.Minute)
	snap = p.snapOf("k1")
	if snap.State != StateOK {
		t.Fatalf("冷却应已到期: %+v", snap)
	}
	if snap.Reason != "" || snap.UnavailableReason != "" {
		t.Errorf("可用的 key 不该再带陈旧原因，got reason=%q unavailable=%q", snap.Reason, snap.UnavailableReason)
	}
	// 但内部记录还在（排障时 state.json 里能看到上次错的是哪类）
	if p.keys["k1"].Reason == "" {
		t.Errorf("快照层隐藏不等于清库：内部 Reason 应留到下一次成功才清")
	}

	// 成功一次 ⇒ 连内部记录也归零
	p.NoteSuccess("k1")
	if p.keys["k1"].Reason != "" {
		t.Errorf("成功即代表恢复，内部 Reason 也该清掉，got %q", p.keys["k1"].Reason)
	}
}

func TestSuccessKeepsReasonWhileAnotherClassStillCooling(t *testing.T) {
	clock := time.Date(2026, 10, 29, 12, 0, 0, 0, time.UTC)
	cfg := DefaultConfig()
	cfg.Soft = 5 * time.Minute
	p := New(cfg, []string{"k1", "k2"}, func(string) string { return "https://apihub.agnes-ai.cn" }, func(string) bool { return false })
	p.SetClock(func() time.Time { return clock })
	p.ApplyResult("k1", classify.Result{Kind: classify.ErrRateLimit, Reason: "ep=images 429"}, EPImages, "")

	// chat 成功不该把还没到期的 images 冷却说明抹掉
	p.NoteSuccess("k1")
	if s := p.snapOf("k1"); s.UnavailableReason == "" {
		t.Errorf("images 还在冷却，必须仍然说明原因: %+v", s)
	}
	if _, ok := p.NextFree("k1", ClassImage); !ok {
		t.Errorf("images 冷却不该被一次 chat 成功清掉")
	}
}

// FR-4.14：视频建单按「在跑最少」选号——有单在跑的先用下一个，全员等载后轮回。
func TestVideoCreateSkipsBusyKeys(t *testing.T) {
	busy := map[string]int{"a": 0, "b": 0, "c": 0}
	p := New(Config{Soft: time.Second, Hard: time.Minute, Model: time.Second, Threshold: 3,
		BusyOf: func(id string) int { return busy[id] }}, []string{"a", "b", "c"}, func(string) string { return "https://apihub.agnes-ai.cn" }, func(string) bool { return false })
	pick := func() string { return p.Pick(EPVideoCreate, "").ID }

	// 全空闲：按顺序 a；a 忙 → b；ab 都忙 → c；全员忙 → 轮回 a
	if got := pick(); got != "a" {
		t.Fatalf("全空闲应选 a，实际 %s", got)
	}
	busy["a"] = 1
	if got := pick(); got != "b" {
		t.Fatalf("a 忙应选 b，实际 %s", got)
	}
	busy["b"] = 1
	if got := pick(); got != "c" {
		t.Fatalf("ab 忙应选 c，实际 %s", got)
	}
	busy["c"] = 1
	if got := pick(); got != "a" {
		t.Fatalf("全员等载应轮回 a，实际 %s", got)
	}
	// chat 不受影响：仍是顺序第一
	if got := p.Pick(EPChat, "").ID; got != "a" {
		t.Fatalf("chat 应维持顺序语义，实际 %s", got)
	}
}
