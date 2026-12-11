package keys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func writeKeyFile(t *testing.T, content string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// 最重要的一条：面板回传脱敏串时绝不能把脱敏串写进 key.txt（FR-9.4）。
// 这不是「偶尔出错」，而是一次改备注就会把用户所有可用密钥洗成废值。
func TestEditorRejectsMaskedSecret(t *testing.T) {
	p := writeKeyFile(t, "cpk-AAAA1111BBBB2222CCCC3333@https://api.agnes-ai.cn\n")
	id := IDOf("cpk-AAAA1111BBBB2222CCCC3333")
	before := read(t, p)
	e := newFileEditor(t, p)

	if _, err := e.SetSecret(id, Mask("cpk-AAAA1111BBBB2222CCCC3333")); err == nil {
		t.Fatal("脱敏串必须被拒绝，绝不能写回文件")
	}
	if got := read(t, p); got != before {
		t.Fatalf("被拒绝的写操作不得改动文件:\nbefore=%q\nafter =%q", before, got)
	}
}

func TestEditorPreservesUntouchedLines(t *testing.T) {
	// 用户手写的东西（注释、空行、旧格式、顺序）一个都不能动。
	content := strings.Join([]string{
		"# 我的备用 key",
		"cpk-AAAA1111BBBB2222CCCC3333@https://api.agnes-ai.cn",
		"",
		"https://apihub.agnes-ai.cn|sk-DDDD4444EEEE5555",
		"sk-FFFF6666GGGG7777",
		"",
	}, "\n")
	p := writeKeyFile(t, content)
	e := newFileEditor(t, p)

	if err := e.SetEnabled(IDOf("cpk-AAAA1111BBBB2222CCCC3333"), false); err != nil {
		t.Fatal(err)
	}
	got := read(t, p)
	if !strings.Contains(got, "# 我的备用 key") {
		t.Fatalf("手写注释被洗掉了:\n%s", got)
	}
	if !strings.Contains(got, "https://apihub.agnes-ai.cn|sk-DDDD4444EEEE5555") {
		t.Fatalf("旧格式行被改写了:\n%s", got)
	}
	if !strings.Contains(got, "# cpk-AAAA1111BBBB2222CCCC3333@https://api.agnes-ai.cn") {
		t.Fatalf("停用应表现为注释掉该行:\n%s", got)
	}

	// 停用后解析结果里不应再有它，且不得产生「非法行」告警（注释行是合法输入）
	pool, err := parseFile(p)
	if err != nil {
		t.Fatal(err)
	}
	// 停用的 key 仍然要在解析结果里（面板要灰显它，m04387），但不参与选号。
	if len(pool.Keys()) != 3 {
		t.Fatalf("停用后 Keys() 应含全部 3 把（含停用），实得 %d", len(pool.Keys()))
	}
	if len(pool.IDs()) != 2 {
		t.Fatalf("停用后只有 2 把可参与选号，实得 %d", len(pool.IDs()))
	}
	found, off := false, false
	for _, k := range pool.Keys() {
		if k.ID != IDOf("cpk-AAAA1111BBBB2222CCCC3333") {
			continue
		}
		found, off = true, k.Disabled
	}
	if !found {
		t.Fatal("被停用的 key 不该从列表里消失")
	}
	if !off {
		t.Fatal("被停用的 key 必须标记 Disabled")
	}
	for _, w := range pool.Warnings() {
		t.Fatalf("停用行不该产生告警: %+v", w)
	}

	// 再启用回来，文件应恢复原样
	if err := e.SetEnabled(IDOf("cpk-AAAA1111BBBB2222CCCC3333"), true); err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); got != content {
		t.Fatalf("启用后应与原文件逐字节相同:\nwant=%q\ngot =%q", content, got)
	}
}

func TestEditorAddAndRemove(t *testing.T) {
	p := writeKeyFile(t, "cpk-AAAA1111BBBB2222CCCC3333\n")
	e := newFileEditor(t, p)

	id, err := e.Add("sk-ZZZZ9999YYYY8888", "apihub.agnes-ai.cn")
	if err != nil {
		t.Fatal(err)
	}
	if got := read(t, p); !strings.Contains(got, "sk-ZZZZ9999YYYY8888@https://apihub.agnes-ai.cn") {
		t.Fatalf("新增应写入并归一化网关:\n%s", got)
	}
	if !e.Has(id) {
		t.Fatal("新增后应能按 id 找到")
	}
	// 重复添加同一把 key 应被拒绝（否则池里出现重复，冷却会互相干扰）
	if _, err := e.Add("sk-ZZZZ9999YYYY8888", ""); err == nil {
		t.Fatal("重复 key 应被拒绝")
	}
	if err := e.Remove(id); err != nil {
		t.Fatal(err)
	}
	if e.Has(id) {
		t.Fatal("删除后不该还能找到")
	}
	if err := e.Remove(id); err != ErrNotFound {
		t.Fatalf("删不存在的 key 应返回 ErrNotFound，实得 %v", err)
	}
}

func TestEditorValidatesBeforeWriting(t *testing.T) {
	p := writeKeyFile(t, "cpk-AAAA1111BBBB2222CCCC3333\n")
	before := read(t, p)
	e := newFileEditor(t, p)

	cases := []struct {
		name, secret, host, want string
	}{
		{"空 key", "", "", "不能为空"},
		{"含空格", "cpk-AAA BBB", "", "空格"},
		{"含 @", "cpk-AAA@BBB", "", "@"},
		{"未知前缀", "xx-1234", "", "前缀"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			_, err := e.Add(c.secret, c.host)
			if err == nil {
				t.Fatalf("%s 应被拒绝", c.name)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误信息应说明原因（含 %q），实得 %q", c.want, err.Error())
			}
		})
	}
	if got := read(t, p); got != before {
		t.Fatal("校验失败不得改动文件")
	}

	// 国内站 sk- 必须放行：与 Allowed 口径一致（2026-10-31 实测可用）。
	// 曾经这里拦过「sk- 不接中国站」，结果导入一份合法配置会被整包拒绝。
	if err := ValidateSecret("sk-DDDD1111", "https://api.agnes-ai.cn"); err != nil {
		t.Fatalf("国内站 sk- 应放行，实得错误：%v", err)
	}
}

func TestEditorSetHostKeepsSecretBytes(t *testing.T) {
	secret := "cpk-AAAA1111BBBB2222CCCC3333"
	p := writeKeyFile(t, secret+"\n")
	e := newFileEditor(t, p)
	id := IDOf(secret)

	if err := e.SetHost(id, "https://apihub.agnes-ai.cn/"); err != nil {
		t.Fatal(err)
	}
	got := read(t, p)
	if got != secret+"@https://apihub.agnes-ai.cn\n" {
		t.Fatalf("网关改写应保留 key 本体、去掉尾斜杠:\n%q", got)
	}
	if IDOf(secret) != id {
		t.Fatal("id 必须稳定")
	}
}

func TestEditorCreatesMissingFile(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "sub", "key.txt")
	e := newFileEditor(t, p)
	if _, err := e.Add("cpk-AAAA1111BBBB2222CCCC3333", ""); err != nil {
		t.Fatalf("文件不存在时应能创建: %v", err)
	}
	if !strings.HasPrefix(read(t, p), "cpk-") {
		t.Fatal("应写入 key 行")
	}
}
