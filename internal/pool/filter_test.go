package pool

import (
	"testing"
	"time"

	"agnesproxy/internal/classify"
)

// ---- FR-3.16 每 key 调用过滤 --------------------------------------------
//
// 本文件锁四件事：判据四向（类别/模型/旁路/不罚）、502 计数、随迁、
// 以及**变异验证**锚（TestFilterIsNotColdStorage 是变异靶——把 healthyLocked
// 里的过滤判据注释掉它必须 FAIL，对齐 FR-10.6 先例）。

func TestFilterBlocksClassButNotOthers(t *testing.T) {
	p := newPool(t, "k1", "k2")
	p.SetFilter("k1", NewFilter([]string{"chat", "images"}, nil))

	// 被禁类别：k1 不该被选中，顺位给 k2（严格排除，不许偷偷动用 k1）
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k2" {
		t.Fatalf("k1 禁 chat 后 Pick(EPChat) 应给 k2，得 %+v", k)
	}
	if k := p.Pick(EPImages, ""); k == nil || k.ID != "k2" {
		t.Fatalf("k1 禁 images 后 Pick(EPImages) 应给 k2，得 %+v", k)
	}
	// 未禁类别：k1 照常首选
	if k := p.Pick(EPVideoCreate, ""); k == nil || k.ID != "k1" {
		t.Fatalf("k1 只禁 chat/images，Pick(EPVideoCreate) 应仍给 k1，得 %+v", k)
	}
	// 全禁光：k2 也禁 chat ⇒ nil，绝不回落到被过滤的 k1
	p.SetFilter("k2", NewFilter([]string{"chat"}, nil))
	if k := p.Pick(EPChat, ""); k != nil {
		t.Fatalf("某类别候选全被过滤时应 nil（严格排除），得 %+v", k)
	}
	if n := p.FilteredOutOf(ClassChat, ""); n != 2 {
		t.Fatalf("FilteredOutOf(chat) 应 = 2，得 %d", n)
	}
}

// 变异验证锚（FR-3.16 验收、对齐 FR-10.6 先例）：注释掉 healthyLocked 里的
// 过滤判据 ⇒ 本测试 FAIL。判据只剩冷却那一行时，被过滤的 k1 会被选出来。
func TestFilterIsNotColdStorage(t *testing.T) {
	p := newPool(t, "k1")
	p.SetFilter("k1", NewFilter([]string{"chat"}, nil))
	if p.Pick(EPChat, "") != nil {
		t.Fatal("变异验证锚：过滤判据失效（被注释/被改），被过滤的 key 被 Pick 选出")
	}
	if p.Healthy("k1", EPChat, "") {
		t.Fatal("Healthy 必须含过滤判据（C-7 唯一入口）")
	}
}

func TestFilterBlocksExactModelOnly(t *testing.T) {
	p := newPool(t, "k1")
	p.SetFilter("k1", NewFilter(nil, []string{"agnes-2.0-pro"}))

	if k := p.Pick(EPChat, "agnes-2.0-pro"); k != nil {
		t.Fatalf("黑名单模型应被挡，得 %+v", k)
	}
	// 精确匹配：前缀相似的别的模型不受牵连（FR-3.16 验收原句）
	if k := p.Pick(EPChat, "agnes-2.0-pro-v2"); k == nil || k.ID != "k1" {
		t.Fatalf("精确匹配不得波及 agnes-2.0-pro-v2，得 %+v", k)
	}
	// 无模型调用（如 catch-all）不受黑名单影响
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k1" {
		t.Fatalf("model 为空时黑名单不生效，得 %+v", k)
	}
	if n := p.FilteredOutOf(ClassChat, "agnes-2.0-pro"); n != 1 {
		t.Fatalf("FilteredOutOf 应 = 1，得 %d", n)
	}
	if n := p.FilteredOutOf(ClassChat, "agnes-2.0-pro-v2"); n != 0 {
		t.Fatalf("非黑名单模型不计入过滤账，得 %d", n)
	}
}

func TestFilterIsNotPenalty(t *testing.T) {
	p := newPool(t, "k1")
	p.SetFilter("k1", NewFilter([]string{"chat", "images", "video"}, nil))
	_ = p.Pick(EPChat, "") // 撞过滤

	// 配置意图不是故障：不产生冷却、不写 Reason（面板不出现红字）、
	// 旁路豁免视角下 key 仍是健康的。
	f, ok := p.FilterOf("k1")
	if !ok || len(f.ClassesDisabled) != 3 {
		t.Fatalf("FilterOf 应回原配置，得 %+v (ok=%v)", f, ok)
	}
	if !p.HealthyBypassFilter("k1", EPChat, "") {
		t.Fatal("旁路豁免视角下被过滤的 key 仍是健康的（轮询/清单/探活要能用）")
	}
	if sn, ok2 := p.SnapshotOf("k1"); ok2 && sn.Reason != "" {
		t.Fatalf("过滤不得写 Reason（不是故障），得 %q", sn.Reason)
	}
	// 清除 = 回到无配置态
	p.SetFilter("k1", Filter{})
	if _, ok := p.FilterOf("k1"); ok {
		t.Fatal("空过滤应清条目（不留僵尸 map）")
	}
	if k := p.Pick(EPChat, ""); k == nil || k.ID != "k1" {
		t.Fatalf("清除过滤后应恢复首选，得 %+v", k)
	}
}

func TestFilterBypassOnlyForExemptPaths(t *testing.T) {
	p := newPool(t, "k1", "k2") // 两把：单 key 池 C-8 不罚，标死打不上
	p.SetFilter("k1", NewFilter([]string{"video"}, nil))

	// 已建单任务的轮询走旁路：过滤了 video 类照样能查（钱已花，挡查询丢结果）
	if k, ok := p.PickByIDBypassFilter("k1", EPVideoPoll, "agnes-video-2.5-flash"); !ok || k == nil {
		t.Fatal("轮询旁路：EPVideoPoll 的 PickByIDBypassFilter 应放行")
	}
	if k := p.PickExcludingBypassFilter(EPVideoPoll, "", nil); k == nil {
		t.Fatal("轮询旁路：PickExcludingBypassFilter 应放行")
	}
	// 旁路入口不豁免真实不健康（标死就是标死）
	p.Penalize("k1", classify.DimKey, time.Hour, StateDead, "401")
	if _, ok := p.PickByIDBypassFilter("k1", EPVideoPoll, ""); ok {
		t.Fatal("旁路只免过滤不免冷却/标死（否则 C-7 白设）")
	}
	// 建单没有旁路：video 类被禁后建单必须被挡（新的花钱调用）
	if k := p.Pick(EPVideoCreate, ""); k == nil {
		t.Fatal("k1 禁 video 但 k2 没禁，建单应顺位给 k2（而不是 nil）")
	}
	p.SetFilter("k2", NewFilter([]string{"video"}, nil))
	if k := p.Pick(EPVideoCreate, ""); k != nil {
		t.Fatalf("建单不属于豁免，video 类全被过滤应挡，得 %+v", k)
	}
}

func TestFilterSurvivesReloadAndSameID(t *testing.T) {
	p := newPool(t, "k1")
	p.SetFilter("k1", NewFilter(nil, []string{"agnes-2.0-pro"}))
	// reload 同 id：过滤必须保留（config 是事实来源，但内存态也不该被 reload 洗掉
	// ——admin PATCH 后立刻发的请求不等 reload 也有正确行为）
	p.Reload([]string{"k1"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	if k := p.Pick(EPChat, "agnes-2.0-pro"); k != nil {
		t.Fatal("reload 同 id 后过滤应保留")
	}
	// SetFilters 整表装配（reload 链路用）：旧条目被替换
	p.SetFilters(map[string]Filter{"k1": NewFilter([]string{"images"}, nil)})
	if k := p.Pick(EPChat, "agnes-2.0-pro"); k == nil {
		t.Fatal("整表装配替换后旧黑名单应失效")
	}
	if k := p.Pick(EPImages, ""); k != nil {
		t.Fatal("整表装配的新类别禁用应生效")
	}
}

func TestFilterSnapshotHasNoReasonAndTextsSane(t *testing.T) {
	p := newPool(t, "k1")
	p.SetFilter("k1", NewFilter([]string{"chat"}, []string{"m1"}))
	f, ok := p.FilterOf("k1")
	if !ok || !f.ClassesDisabled[ClassChat] || !f.BlockedModels["m1"] {
		t.Fatalf("FilterOf 回显应与配置一致，得 %+v", f)
	}
	// NewFilter 忽略非法类别名（手改配置写错不拦启动）
	f2 := NewFilter([]string{"nonsense"}, []string{"  ", "m"})
	if len(f2.ClassesDisabled) != 0 {
		t.Fatalf("非法类别名应被忽略，得 %+v", f2.ClassesDisabled)
	}
	if len(f2.BlockedModels) != 1 {
		t.Fatalf("空白模型名应被忽略，得 %+v", f2.BlockedModels)
	}
}
