//go:build agnes

package agnes

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"agnesproxy/internal/config"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

// 测试用 runtime：只装配导入/导出路径需要的东西（kp 池、编辑器、config、dirty 通道）。
func newBackupApp(t *testing.T, dir string) *runtime {
	t.Helper()
	rt := &runtime{dir: dir, kp: keys.New(nil), notes: map[string]string{},
		cfg: config.Default(), version: "test",
		dirty: make(chan struct{}, 1)}
	rt.cfg.DataDir = dir
	rt.ed = keys.NewEditor(rt.cfgKeyRows, rt.cfgSaveRows)
	rt.pl = pool.New(pool.Config{}, rt.kp.IDs(), rt.hostOf, rt.paidOf)
	return rt
}

const rowsAB = "sk-AAAA1111@https://apihub.agnes-ai.cn\n" +
	"# sk-BBBB2222@https://apihub.agnes-ai.cn\n" // b 停用

// 导出 = 整个 config.json；key 必须是密文（FR-1.9 的「防君子」回归锁）。
func TestExportIsWholeConfigAndNeverPlaintext(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	rt.cfg.Notes = map[string]string{keys.IDOf("sk-AAAA1111"): "lyra"}
	body, err := rt.exportConfig()
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(body, []byte("sk-AAAA1111")) {
		t.Fatal("导出里出现了 key 明文（FR-1.9 底线）")
	}
	var probe config.Config
	if err := json.Unmarshal(body, &probe); err != nil {
		t.Fatalf("导出不是合法 config：%v", err)
	}
	if probe.ConfigVersion < 3 || probe.Keys == nil || len(probe.Notes) != 1 {
		t.Fatalf("导出缺字段：version=%d keys=%v notes=%v", probe.ConfigVersion, probe.Keys, probe.Notes)
	}
}

// 导入往返：key（含停用态）、排序、备注落到导入方 config 并立即生效。
func TestImportV3RoundTrip(t *testing.T) {
	src := newBackupApp(t, t.TempDir())
	blob, err := config.SealKeysRows([]byte(rowsAB))
	if err != nil {
		t.Fatal(err)
	}
	src.cfg.Keys = blob
	src.cfg.Orders = map[string][]string{"video": {keys.IDOf("sk-BBBB2222"), keys.IDOf("sk-AAAA1111")}}
	src.cfg.Notes = map[string]string{keys.IDOf("sk-AAAA1111"): "lyra"}
	exported, err := src.exportConfig()
	if err != nil {
		t.Fatal(err)
	}

	dstDir := t.TempDir()
	dst := newBackupApp(t, dstDir)
	if _, err := dst.ed.Add("sk-OLD9999", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err) // 预置一把旧 key：导入是整体覆盖，它应消失
	}
	sum, err := dst.importConfig(exported)
	if err != nil {
		t.Fatal(err)
	}
	if sum.Keys != 1 || sum.Disabled != 1 || sum.Notes != 1 || !sum.OrdersImported {
		t.Fatalf("导入汇总不符：%+v", sum)
	}
	// 立即生效：池里只剩 a（b 停用），video 顺序来自导入
	if got := dst.pl.Order(pool.ClassVideo); len(got) != 2 || got[0] != keys.IDOf("sk-BBBB2222") {
		t.Fatalf("导入后 video 顺序不符：%v", got)
	}
	if dst.notes[keys.IDOf("sk-AAAA1111")] != "lyra" {
		t.Fatalf("备注未生效：%v", dst.notes)
	}
	// 落盘核对：config.json 无明文
	raw, _ := os.ReadFile(filepath.Join(dstDir, "config.json"))
	if bytes.Contains(raw, []byte("sk-AAAA1111")) {
		t.Fatal("导入落盘的 config.json 出现 key 明文")
	}
	// 重启路径：newRuntime 从落盘的 config 恢复同样内容（插件级装配，无壳资源）
	rt2, err := newRuntime(nil, dstDir, "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(rt2.kp.IDs()) != 1 || rt2.notes[keys.IDOf("sk-AAAA1111")] != "lyra" {
		t.Fatalf("重启后未从 config 恢复：ids=%d notes=%v", len(rt2.kp.IDs()), rt2.notes)
	}
}

// 旧格式包（kind=agnesproxy-config）明确拒绝并指路。
func TestImportRejectsOldBundle(t *testing.T) {
	rt := newBackupApp(t, t.TempDir())
	old := `{"kind":"agnesproxy-config","version":1,"keys":[{"secret":"sk-AAAA1111"}]}`
	if _, err := rt.importConfig([]byte(old)); err == nil || !strings.Contains(err.Error(), "旧版") {
		t.Fatalf("旧包应被拒绝并提示，实际 %v", err)
	}
}

// 坏包不许改动现有配置（先全量校验后落盘的纪律）。
func TestImportBadPayloadKeepsConfig(t *testing.T) {
	dir := t.TempDir()
	rt := newBackupApp(t, dir)
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	before, _ := os.ReadFile(filepath.Join(dir, "config.json"))
	cases := map[string][]byte{
		"坏 JSON":  []byte("{ nope"),
		"无 key 块": []byte(`{"config_version":3}`),
		"密文被篡改":   []byte(`{"config_version":3,"keys":{"format":"enc-v1","data":"AAAA"}}`),
		"未知顺序类别":  []byte(`{"config_version":3,"orders":{"nope":["x"]},"keys":{"format":"enc-v1","data":"AAAA"}}`),
	}
	beforeHash := string(before)
	for name, payload := range cases {
		if _, err := rt.importConfig(payload); err == nil {
			t.Fatalf("%s：应拒绝", name)
		}
		after, _ := os.ReadFile(filepath.Join(dir, "config.json"))
		if string(after) != beforeHash {
			t.Fatalf("%s：拒绝时不得改动 config.json", name)
		}
	}
}
