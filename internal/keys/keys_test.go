package keys

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// 测试组 ①（设计方案 §14）：key.txt 解析入池。母本行为必须逐条对齐。

func write(t *testing.T, body string) string {
	t.Helper()
	p := filepath.Join(t.TempDir(), "key.txt")
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestParseFormats(t *testing.T) {
	p := write(t, strings.Join([]string{
		"# 整行注释必须跳过",
		"",
		"cpk-PaidAAAA1111111111111111@https://api.agnes-ai.cn",   // 付费 + 国内网关：收
		"sk-IntlBBBB2222222222222222@https://apihub.agnes-ai.cn", // 免费 + 国际：收
		"https://apihub.agnes-ai.cn|sk-IntlCCCC3333333333333333", // 旧 host|key 写法：收
		"sk-DefaultDDDD4444444444444",                            // 无网关 ⇒ DefaultHost（国际）：收
	}, "\n"))
	pool, err := parseFile(p)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(pool.Keys()) != 4 {
		t.Fatalf("入池数 = %d, want 4（%v）", len(pool.Keys()), pool.Warnings())
	}
	if got := pool.Keys()[0]; got.ID != IDOf("cpk-PaidAAAA1111111111111111") {
		t.Errorf("顺序即优先级：首位必须是文件里第一行那把，得 id=%s", got.ID)
	}
	if !pool.Keys()[0].Explicit {
		t.Error("显式标注网关的 key 必须记 Explicit=true（母本 _EXPLICIT 行为）")
	}
	for _, k := range pool.Keys() {
		if !strings.HasPrefix(k.Host, "https://") {
			t.Errorf("host 未补协议: %q", k.Host)
		}
		if strings.HasSuffix(k.Host, "/") {
			t.Errorf("host 未去尾斜杠: %q", k.Host)
		}
	}
}

// 入池只校验前缀，两站不通的防线由行内显式网关承担。
// （2026-10-31 实测：国内站的 sk- key 在 api.agnes-ai.cn 上是可用的，
// 旧口径「sk- 只收国际站」会把好 key 静默丢掉。）
func TestAllowedChecksPrefixOnly(t *testing.T) {
	if !Allowed("sk-abc", "https://api.agnes-ai.cn") {
		t.Error("国内站 sk- 必须入池（实测可用）")
	}
	if !Allowed("sk-abc", "https://apihub.agnes-ai.cn") {
		t.Error("apihub 应算国际站（母本口径：含 apihub 即非 CN）")
	}
	if !Allowed("cpk-abc", "https://api.agnes-ai.cn") {
		t.Error("cpk- 必须全网关收")
	}
	if Allowed("Bearer-xyz", "https://apihub.agnes-ai.cn") {
		t.Error("未知前缀不得入池")
	}
	if Allowed("sk-abc", "") || Allowed("", "https://apihub.agnes-ai.cn") {
		t.Error("空 key 或空网关不得入池")
	}
	p := write(t, "sk-CNok111111111111111111111@https://api.agnes-ai.cn")
	pool, err := parseFile(p)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(pool.Keys()) != 1 || !IsCNHost(pool.Keys()[0].Host) {
		t.Fatalf("国内站 sk- 应入池且保留自己的网关，得 %+v", pool.Keys())
	}
}

// 母本会把行内注释拼进 host 产生非法 URL —— 本实现按 FR-1.2 明确拒绝该行并给出原因。
func TestInlineCommentRejectedNotSilentlyMangled(t *testing.T) {
	p := write(t, "cpk-Good000000000000000000000@https://api.agnes-ai.cn # 付费主力\n"+
		"sk-IntlOnly999999999999999@https://apihub.agnes-ai.cn")
	pool, err := parseFile(p)
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if len(pool.Keys()) != 1 {
		t.Fatalf("行内注释行必须被跳过，得 %d 把", len(pool.Keys()))
	}
	if len(pool.Warnings()) != 1 || pool.Warnings()[0].Line != 1 {
		t.Fatalf("warning = %+v, want 第 1 行一条", pool.Warnings())
	}
	if strings.Contains(pool.Keys()[0].Host, "#") {
		t.Errorf("host 里混进了注释: %q", pool.Keys()[0].Host)
	}
}

func TestDedupAndID(t *testing.T) {
	p := write(t, "cpk-Dup111111111111111111111@https://api.agnes-ai.cn\n"+
		"cpk-Dup111111111111111111111@https://api.agnes-ai.cn\n"+
		"https://api.agnes-ai.cn|cpk-Dup111111111111111111111")
	pool, err := parseFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Keys()) != 1 {
		t.Fatalf("重复 key 应去重，得 %d", len(pool.Keys()))
	}
	if len(pool.Warnings()) != 2 {
		t.Errorf("两次重复应各记一条 warning，得 %d", len(pool.Warnings()))
	}
	id := IDOf("cpk-Dup111111111111111111111")
	if len(id) != 16 {
		t.Errorf("ID 长度 = %d, want 16（sha256[:16]）", len(id))
	}
	if IDOf("cpk-Dup111111111111111111111") != id {
		t.Error("ID 必须稳定（state.json 以它为键）")
	}
}

// 入池来源只有 key.txt 一处：**不读 AGNES_API_KEY**（有意差异，见 keys.go 注释）。
func TestNoEnvKeyInPool(t *testing.T) {
	pool, err := parseFile(write(t, "cpk-A1111111111111111111111@https://api.agnes-ai.cn"+"\n"+
		"sk-CN2222222222222222222222@https://api.agnes-ai.cn"+"\n"+
		"sk-Intl3333333333333333333@https://apihub.agnes-ai.cn"))
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Keys()) != 3 {
		t.Fatalf("三行都应入池（含国内站 sk-），得 %d", len(pool.Keys()))
	}
	if got := StationOf(pool.Keys()[1].Host); got != "国内站" {
		t.Errorf("第二把应算国内站，得 %q", got)
	}
	k, ok := pool.Secret(IDOf("sk-Intl3333333333333333333"))
	if !ok || k != "sk-Intl3333333333333333333" {
		t.Errorf("Secret 取回不符: %q %v", k, ok)
	}
	if pool.IDs()[0] != IDOf("cpk-A1111111111111111111111") {
		t.Error("付费 key 应排在最前（选号时优先）")
	}
}

// FR-9.5：脱敏串本身兼任「未改动」记号（FR-9.4），格式不能随手改。
func TestMaskShape(t *testing.T) {
	got := Mask("cpk-ABCDEFGHIJKLMNOPQRSTUV")
	if !strings.HasSuffix(got, "****STUV") || !strings.HasPrefix(got, "cpk-ABCDEFGH") {
		t.Errorf("Mask = %q, want 前12+****+尾4", got)
	}
	if strings.Contains(Mask("cpk-ABCDEFGHIJKLMNOPQRSTUV"), "IJKLMN") {
		t.Error("中间字符泄漏")
	}
	short := Mask("sk- tiny")
	if !strings.Contains(short, "****") {
		t.Errorf("短串也必须脱敏: %q", short)
	}
}

// 测试组 ①d（v1.10）：文件行序就是优先级，上移/下移就是改行序（FR-3.12）。
// 注释行与空行是分区标记，搬家时必须原地不动，否则用户辛苦写的分组注释会跟着 key 乱跑。
func TestEditorOrderAndMove(t *testing.T) {
	p := write(t, strings.Join([]string{
		"# ---- 主力 ----",
		"cpk-PaidAAAA1111111111111111@https://api.agnes-ai.cn",
		"sk-IntlBBBB2222222222222222@https://apihub.agnes-ai.cn",
		"",
		"# ---- 备用 ----",
		"sk-IntlCCCC3333333333333333",
		"# sk-IntlDDDD4444444444444444",
	}, "\n"))
	ed := newFileEditor(t, p)
	order, err := ed.Order()
	if err != nil {
		t.Fatal(err)
	}
	// 注释态那把也算在顺序里（停用只是不参与选号，位置仍是用户的意图）。
	if len(order) != 4 {
		t.Fatalf("顺序应有 4 把，得 %d（%v）", len(order), order)
	}
	ccc := IDOf("sk-IntlCCCC3333333333333333")
	if order[2] != ccc {
		t.Fatalf("第三位应是 CCC，得 %v", order)
	}

	if err := ed.Move(ccc, -1); err != nil {
		t.Fatalf("上移: %v", err)
	}
	order, _ = ed.Order()
	if order[1] != ccc {
		t.Fatalf("上移一格后应在第二位，得 %v", order)
	}
	// 再上移一格就该到顶：到顶了必须报错而不是静默不动。
	if err := ed.Move(ccc, -1); err != nil {
		t.Fatalf("再上移一格应成功: %v", err)
	}
	order, _ = ed.Order()
	if order[0] != ccc {
		t.Fatalf("应已到首位，得 %v", order)
	}
	if err := ed.Move(ccc, -1); err == nil {
		t.Error("已经在最上面了还上移，应该报错")
	}
	// 分区注释不能被挤走：文件里那两行 `# ---- ...` 仍在原来的行号上。
	lines, _ := ed.Lines()
	if !strings.HasPrefix(lines[0], "# ----") || !strings.HasPrefix(lines[4], "# ----") {
		t.Fatalf("分区注释应原地不动，得 %q / %q", lines[0], lines[4])
	}
	// 下移回来，确认可逆。
	if err := ed.Move(ccc, 1); err != nil {
		t.Fatal(err)
	}
	order, _ = ed.Order()
	if order[1] != ccc {
		t.Fatalf("下移一格应回第二位，得 %v", order)
	}
	// 不存在的 id：报错，且文件不得被改动。
	before, _ := ed.Lines()
	if err := ed.Move(IDOf("sk-Nope0000000000000000000000"), -1); err == nil {
		t.Error("不存在的 key 应该报错")
	}
	after, _ := ed.Lines()
	if strings.Join(before, "\n") != strings.Join(after, "\n") {
		t.Error("失败的移动不得改动文件")
	}
}

// Move 必须原样保留 key 的网关：搬行只能搬整行内容，不能重写它的 host。
func TestMoveKeepsHostAndComment(t *testing.T) {
	p := write(t, strings.Join([]string{
		"sk-IntlAAAA1111111111111111@https://apihub.agnes-ai.cn",
		"sk-IntlBBBB2222222222222222@https://api.agnes-ai.cn",
	}, "\n"))
	ed := newFileEditor(t, p)
	bbb := IDOf("sk-IntlBBBB2222222222222222")
	if err := ed.Move(bbb, -1); err != nil {
		t.Fatal(err)
	}
	pl, err := parseFile(p)
	if err != nil {
		t.Fatal(err)
	}
	ks := pl.Keys()
	if ks[0].ID != bbb {
		t.Fatalf("BBB 应排到首位，得 %s", ks[0].ID)
	}
	if !strings.Contains(ks[0].Host, "api.agnes-ai.cn") || strings.Contains(ks[0].Host, "apihub") {
		t.Errorf("搬行不得改网关，得 %q", ks[0].Host)
	}
}

// 停用（行首 #）的 key 必须留在列表里但不可选（m04387）。
// 回归锁：曾经 parse 直接把 # 行整行丢掉 ⇒ 面板点「停用」后那把 key 凭空消失，
// 用户以为被删了，也没法再点「启用」把它救回来。
func TestParseKeepsDisabledKeys(t *testing.T) {
	p := write(t, strings.Join([]string{
		"# 国际站备用（下面这把先停用）",
		"# sk-IntlAAAA1111111111111111@https://apihub.agnes-ai.cn",
		"cpk-PaidBBBB2222222222222222@https://api.agnes-ai.cn",
	}, "\n"))
	pool, err := parseFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Keys()) != 2 {
		t.Fatalf("应保留 2 把（1 启用 + 1 停用），实得 %d", len(pool.Keys()))
	}
	if ids := pool.IDs(); len(ids) != 1 || ids[0] != IDOf("cpk-PaidBBBB2222222222222222") {
		t.Fatalf("IDs 只该含启用那把，实得 %v", ids)
	}
	var off *Key
	for i := range pool.Keys() {
		if pool.Keys()[i].ID == IDOf("sk-IntlAAAA1111111111111111") {
			off = &pool.Keys()[i]
		}
	}
	if off == nil {
		t.Fatal("停用的 key 必须留在列表里")
	}
	if !off.Disabled {
		t.Fatal("停用的 key 必须标记 Disabled")
	}
	if off.Host != "https://apihub.agnes-ai.cn" {
		t.Fatalf("停用行的网关也要解析出来（面板要显示站点），实得 %q", off.Host)
	}
	if off.Line != 2 {
		t.Fatalf("行号应指向被注释的那行(2)，实得 %d", off.Line)
	}
	for _, w := range pool.Warnings() {
		t.Fatalf("合法停用行不该产生告警: %+v", w)
	}
	// 分区注释（# 后面不是 key）不能被误当停用 key。
	if len(pool.Keys()) != 2 {
		t.Fatal("普通注释被误识别成 key")
	}
}

// 同一把 key 既有启用行又有停用行时，以启用为准；只有两行都启用才算重复告警。
func TestParseDuplicatePrefersEnabled(t *testing.T) {
	const s = "sk-IntlCCCC3333333333333333"
	p := write(t, strings.Join([]string{
		"# " + s + "@https://apihub.agnes-ai.cn",
		s + "@https://apihub.agnes-ai.cn",
	}, "\n"))
	pool, err := parseFile(p)
	if err != nil {
		t.Fatal(err)
	}
	if len(pool.Keys()) != 1 {
		t.Fatalf("同一把 key 只该占一行，实得 %d", len(pool.Keys()))
	}
	if pool.Keys()[0].Disabled {
		t.Fatal("存在启用行时不该判成停用")
	}
	if len(pool.IDs()) != 1 {
		t.Fatal("启用行必须可选")
	}
}

// 全部停用时要报错（服务起来但一把都选不出来，比直接拒绝启动更难排查）。
func TestParseAllDisabledIsError(t *testing.T) {
	p := write(t, "# sk-IntlDDDD4444444444444444@https://apihub.agnes-ai.cn\n")
	pool, err := parseFile(p)
	if err == nil {
		t.Fatal("全部停用必须报错")
	}
	if pool == nil || len(pool.Keys()) != 1 {
		t.Fatal("报错也要把停用 key 带出来，面板才能显示/启用")
	}
}
