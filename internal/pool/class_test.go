package pool

import (
	"testing"
	"time"

	"agnesproxy/internal/classify"
)

func newClassPool(ids ...string) *Pool {
	return New(DefaultConfig(), ids,
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
}

func idsOf(list []Snapshot) []string {
	out := make([]string, 0, len(list))
	for _, s := range list {
		out = append(out, s.ID)
	}
	return out
}

func eqIDs(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func TestClassOfMapsEndpoints(t *testing.T) {
	cases := map[Endpoint]Class{
		EPChat:        ClassChat,
		EPOther:       ClassChat,
		EPImages:      ClassImage,
		EPVideoCreate: ClassVideo,
		EPVideoPoll:   ClassVideo,
	}
	for ep, want := range cases {
		if got := ClassOf(ep); got != want {
			t.Fatalf("ClassOf(%s) = %s, want %s", ep, got, want)
		}
	}
}

// 三套列表是硬需求（m05393/m05397）：图像列表第一把与文本列表第一把可以不同，
// 否则「分开排」等于没排。
func TestPickFollowsClassOrder(t *testing.T) {
	p := newClassPool("a", "b", "c")
	p.SetOrders(map[Class][]string{
		ClassChat:  {"a", "b", "c"},
		ClassImage: {"c", "b", "a"},
		ClassVideo: {"b", "a", "c"},
	})

	if got := p.Pick(EPChat, ""); got == nil || got.ID != "a" {
		t.Fatalf("chat 应取 a，实际 %v", got)
	}
	if got := p.Pick(EPImages, ""); got == nil || got.ID != "c" {
		t.Fatalf("images 应取 c，实际 %v", got)
	}
	if got := p.Pick(EPVideoCreate, ""); got == nil || got.ID != "b" {
		t.Fatalf("video 应取 b，实际 %v", got)
	}
	// 兜底端点跟文本走（/v1/models 之类）。
	if got := p.Pick(EPOther, ""); got == nil || got.ID != "a" {
		t.Fatalf("other 应跟 chat 取 a，实际 %v", got)
	}
}

// 某一类排过序、另一类没排：没排的那类必须完全跟随 key.txt 行序（旧行为）。
func TestUnsetClassFollowsBaseOrder(t *testing.T) {
	p := newClassPool("a", "b", "c")
	p.SetOrders(map[Class][]string{ClassImage: {"c", "a", "b"}})

	if got := idsOf(p.ListByClass(ClassChat)); !eqIDs(got, []string{"a", "b", "c"}) {
		t.Fatalf("chat 未排过，应跟随行序，实际 %v", got)
	}
	if got := idsOf(p.ListByClass(ClassImage)); !eqIDs(got, []string{"c", "a", "b"}) {
		t.Fatalf("images 应自定义，实际 %v", got)
	}
	if got := p.Pick(EPChat, ""); got == nil || got.ID != "a" {
		t.Fatalf("chat 应取 a，实际 %v", got)
	}
}

// 自定义顺序里的死 id 被丢弃、重复只算一次、缺席的按行序接末尾。
func TestSetOrdersSanitizes(t *testing.T) {
	p := newClassPool("a", "b", "c")
	p.SetOrders(map[Class][]string{ClassVideo: {"c", "zzz", "c", "a"}})
	if got := p.Order(ClassVideo); !eqIDs(got, []string{"c", "a", "b"}) {
		t.Fatalf("video 顺序 = %v, want [c a b]", got)
	}
}

// 删 key / 加 key 之后，三套顺序都要自己修好：存活者保序，新 key 接末尾。
func TestReloadReconcilesClassOrders(t *testing.T) {
	p := newClassPool("a", "b", "c")
	p.SetOrders(map[Class][]string{ClassChat: {"c", "b", "a"}})

	// 删掉 b，加 d
	p.Reload([]string{"a", "c", "d"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })

	if got := p.Order(ClassChat); !eqIDs(got, []string{"c", "a", "d"}) {
		t.Fatalf("reload 后 chat 顺序 = %v, want [c a d]", got)
	}
}

// 顺序只影响「谁先用」，不影响健康判据（C-7）：排第一的 key 进冷却就该顺位。
func TestClassOrderStillRespectsHealth(t *testing.T) {
	clock := time.Unix(1000, 0)
	p := newClassPool("a", "b")
	p.SetClock(func() time.Time { return clock })
	p.SetOrders(map[Class][]string{ClassChat: {"a", "b"}})

	// 端点级冷却（429 的典型处置）：只冻 chat，图像照旧。
	p.Penalize("a", classify.DimKeyEndpoint, 60*time.Second, StateCooldown, "ep=chat")

	if got := p.Pick(EPChat, ""); got == nil || got.ID != "b" {
		t.Fatalf("a 冷却中，应顺位到 b，实际 %v", got)
	}
	// 冷却只作用于该端点类：换个类它又是第一顺位。
	if got := p.Pick(EPImages, ""); got == nil || got.ID != "a" {
		t.Fatalf("images 不该被 chat 的冷却挡住，实际 %v", got)
	}
}

// 停用的 key 不在池里，但位置要保住：停用→启用之间不该被挪到末尾。
func TestScopeKeepsDisabledPosition(t *testing.T) {
	p := newClassPool("a", "c")
	p.SetScope([]string{"a", "b", "c"}) // b 当前停用
	p.SetOrders(map[Class][]string{ClassChat: {"c", "b", "a"}})

	if got := p.Order(ClassChat); !eqIDs(got, []string{"c", "b", "a"}) {
		t.Fatalf("顺序 = %v, want [c b a]", got)
	}
	// b 复用了：位置不变，且立刻可以被选中。
	p.Reload([]string{"a", "b", "c"},
		func(string) string { return "https://apihub.agnes-ai.cn" },
		func(string) bool { return false })
	if got := p.Order(ClassChat); !eqIDs(got, []string{"c", "b", "a"}) {
		t.Fatalf("复用后顺序 = %v, want [c b a]", got)
	}
	if got := p.Pick(EPChat, ""); got == nil || got.ID != "c" {
		t.Fatalf("首把应为 c，实际 %v", got)
	}
}
