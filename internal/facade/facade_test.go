package facade

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestFacadeRoundTripAndRebuild(t *testing.T) {
	dir := t.TempDir()
	f := New(dir)
	pid, err := f.Create("up-1", "keyA", "agnes-video-2.5-flash",
		[]byte(`{"model":"agnes-video-2.5-flash","prompt":"一只猫"}`))
	if err != nil {
		t.Fatal(err)
	}
	if rec, ok := f.Lookup(pid); !ok || rec.UpstreamID != "up-1" || len(rec.Body) == 0 {
		t.Fatalf("Lookup 不符：%+v", rec)
	}
	if err := f.UpdateUpstream(pid, "up-2", "keyB"); err != nil {
		t.Fatal(err)
	}
	rec, _ := f.Lookup(pid)
	if rec.UpstreamID != "up-2" || rec.KeyID != "keyB" || rec.Rebuilds != 1 {
		t.Fatalf("重建计数不符：%+v", rec)
	}
	if f.RebuildsLeft(pid) != MaxRebuilds-1 {
		t.Fatal("剩余次数不符")
	}
	// 持久化：新实例扫目录恢复（重启不丢映射——FR-5.3 的门面版）
	f2 := New(dir)
	if rec2, ok := f2.Lookup(pid); !ok || rec2.UpstreamID != "up-2" || rec2.Rebuilds != 1 {
		t.Fatalf("重启恢复失败：%+v", rec2)
	}
	f2.Delete(pid)
	if _, ok := f2.Lookup(pid); ok {
		t.Fatal("删除后不应存在")
	}
	if _, err := os.Stat(filepath.Join(dir, pid+".json")); !os.IsNotExist(err) {
		t.Fatal("任务文件未删")
	}
}

// 7 天孤儿清理：老任务文件在 New 时被删，不把任务目录撑爆。
func TestFacadePrunesStaleTasks(t *testing.T) {
	dir := t.TempDir()
	f := New(dir)
	if _, err := f.Create("up-old", "k", "m", []byte(`{"p":1}`)); err != nil {
		t.Fatal(err)
	}
	// 手工把 CreatedAt 改老
	p := filepath.Join(dir, "p-.json")
	entries, _ := os.ReadDir(dir)
	found := false
	for _, e := range entries {
		if strings.HasSuffix(e.Name(), ".json") {
			found = true
			b, _ := os.ReadFile(filepath.Join(dir, e.Name()))
			b = []byte(strings.Replace(string(b), "2026", "2025", 1))
			os.WriteFile(filepath.Join(dir, e.Name()), b, 0o600)
			_ = p
		}
	}
	if !found {
		t.Fatal("没有任务文件")
	}
	f2 := New(dir)
	if f2.Count() != 0 {
		t.Fatalf("7 天前的任务应被清理，实存 %d", f2.Count())
	}
}
