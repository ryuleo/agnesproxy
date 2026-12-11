//go:build agnes

package agnes

import (
	"testing"

	"agnesproxy/internal/config"
)

// FR-3.16 v0.2.57 修：老配置没有 model_filters 键 ⇒ cfg.ModelFilters 是 nil map，
// setFilter 第一次写入直接 panic「assignment to entry in nil map」（被插件隔离层
// 吃掉，面板只见「过滤保存失败」）。回归锁：从零配置（Default() 不含该键）开始
// 写入/清除必须全程不 panic 且落盘成功。
func TestSetFilterLazyInitOnNilMap(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir) // cfg = config.Default()：ModelFilters 为 nil
	id := "aaaa111122223333"

	if err := rt.setFilter(id, &config.ModelFilterCfg{
		DisabledClasses: []string{"chat"},
		BlockedModels:   []string{"agnes-2.0-pro"},
	}); err != nil {
		t.Fatalf("nil map 首写不应失败: %v", err)
	}
	if len(rt.cfg.ModelFilters) != 1 {
		t.Fatalf("config 应有一条过滤，得 %d", len(rt.cfg.ModelFilters))
	}
	if err := rt.setFilter(id, nil); err != nil {
		t.Fatalf("清除不应失败: %v", err)
	}
	if len(rt.cfg.ModelFilters) != 0 {
		t.Fatalf("清除后应为空，得 %d", len(rt.cfg.ModelFilters))
	}
}
