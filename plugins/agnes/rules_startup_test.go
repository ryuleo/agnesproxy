//go:build agnes

package agnes

import (
	"testing"
	"time"

	"agnesproxy/internal/config"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

// 启动装配必须把 key_schedules / model_filters 装进池子（0.2.87 回归锁）。
//
// 现场（2026-12-16 凌晨）：newRuntime 先 loadKeys 再 pool.New，而规则装配
// 整块写在 loadKeys 的 `if rt.pl != nil` 里 ⇒ 每次启动都被跳过。表现是
// 重启后时段禁用与模型过滤全线失效，00:00–08:00 的视频窗口没挡住任何号，
// 视频建单一路走到被禁的 key 上；要等面板改一次配置触发 reload 才恢复。
//
// 这里走真实启动路径（newRuntime），而不是只测 pool 的纯函数——纯函数一直
// 是对的，出问题的是「没人调它」。
func TestStartupAppliesScheduleAndFilters(t *testing.T) {
	dir := t.TempDir()
	idA := keys.IDOf("sk-AAAA1111")
	idB := keys.IDOf("sk-BBBB2222")

	rows := "sk-AAAA1111@https://apihub.agnes-ai.cn\n" +
		"sk-BBBB2222@https://apihub.agnes-ai.cn\n"
	blob, err := config.SealKeysRows([]byte(rows))
	if err != nil {
		t.Fatal(err)
	}
	// 窗口包住「此刻」：前后各 1 小时。跨零点由 pool 的跨日窗口语义处理，
	// 这样测试不依赖运行时刻，也不会在 23:59 那分钟假失败。
	now := time.Now()
	start := now.Add(-time.Hour).Format("15:04")
	end := now.Add(time.Hour).Format("15:04")

	cfg := config.Default()
	cfg.Keys = blob
	// chat 让 B 排第一（B 被过滤），video 让 A 排第一（A 被时段禁）。
	cfg.Orders = map[string][]string{
		"chat":  {idB, idA},
		"video": {idA, idB},
	}
	cfg.KeySchedules = map[string]config.KeyScheduleCfg{
		idA: {Start: start, End: end, DisabledClasses: []string{"video"}},
	}
	cfg.ModelFilters = map[string]config.ModelFilterCfg{
		idB: {BlockedModels: []string{"agnes-3.0-flash"}},
	}
	if err := config.Save(dir, cfg); err != nil {
		t.Fatal(err)
	}

	rt, err := newRuntime(nil, dir, "test")
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	// 时段禁用：窗口内视频建单不许选 A。
	if k := rt.pl.Pick(pool.EPVideoCreate, ""); k == nil || k.ID == idA {
		t.Fatalf("时段窗口内视频建单不该选到 %s，实际 %v", idA, k)
	}
	// 时段只禁 video，不该波及 chat。
	if k := rt.pl.Pick(pool.EPChat, ""); k == nil || k.ID != idB {
		t.Fatalf("文本不受视频时段禁用影响，应选到 %s，实际 %v", idB, k)
	}
	// 模型过滤：被禁模型不许落到 B。
	if k := rt.pl.Pick(pool.EPChat, "agnes-3.0-flash"); k == nil || k.ID == idB {
		t.Fatalf("被过滤的模型不该选到 %s，实际 %v", idB, k)
	}
}
