package keys

import (
	"errors"
	"fmt"
	"strings"
)

// Editor 负责行级增删改（FR-9.4）。它只做「行级增删改」，绝不做解析改写：
//
// 面板的写操作必须**逐字保留**没被碰过的行 —— 用户排的顺序、停用态、
// 旧格式（host|key）都是他的资产。任何「parse → 重新生成」的写法都会把
// 用户精心排的顺序洗掉，出现一次用户就不会再信任这个面板。
//
// v0.2.25 起存储后端是 config.json 里的密文块（FR-1.9）：load 解密出原始行，
// save 把改完的行加密写回并落盘。编辑器本身不知道加密与文件的存在。
type Editor struct {
	load func() ([]byte, error)
	save func([]byte) error
}

// ErrNotFound 表示按 id 找不到对应行（面板应据此回 404 而不是静默成功）。
var ErrNotFound = errors.New("key 不存在（可能已被其它窗口改动，请刷新）")

// NewEditor 绑定一个行集合的读写后端。
func NewEditor(load func() ([]byte, error), save func([]byte) error) *Editor {
	return &Editor{load: load, save: save}
}

// Lines 读出原始行（保留空行与停用行）。
func (e *Editor) Lines() ([]string, error) {
	b, err := e.load()
	if err != nil {
		return nil, err
	}
	if len(b) == 0 {
		return nil, nil
	}
	text := strings.ReplaceAll(string(b), "\r\n", "\n")
	return strings.Split(text, "\n"), nil
}

// write 经后端持久化（后端负责原子写）。
func (e *Editor) write(lines []string) error {
	var sb strings.Builder
	for i, l := range lines {
		if i > 0 {
			sb.WriteByte('\n')
		}
		sb.WriteString(l)
	}
	return e.save([]byte(sb.String()))
}

// lineFor 找 id 对应的行下标，并返回该行的 secret / host / 是否显式标注网关 / 是否注释态。
func (e *Editor) lineFor(lines []string, id string) (int, string, string, bool, bool, error) {
	for i, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		disabled := strings.HasPrefix(line, "#")
		if disabled {
			line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
		}
		secret, host := splitLine(line)
		if secret == "" {
			continue
		}
		if IDOf(secret) == id {
			return i, secret, host, hasSeparator(line), disabled, nil
		}
	}
	return -1, "", "", false, false, ErrNotFound
}

// keyLine 报告这一行是不是一行「有 secret 的 key」（注释态也算）。
// 分区注释、空行都不算，所以搬家时它们留在原位。
func keyLine(raw string) bool {
	line := strings.TrimSpace(raw)
	if line == "" {
		return false
	}
	if strings.HasPrefix(line, "#") {
		line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
	}
	secret, _ := splitLine(line)
	// 必须长得像 key 才算：分区注释（`# ---- 主力 ----`）拆出来也是一串
	// 非空文本，不加前缀限制就会被当成一把 key 排进顺序里。
	// 判据与 Parse 共用 looksLikeSecret，避免两处写法漂移（停用 key 两边都要认）。
	return looksLikeSecret(secret)
}

// Order 返回文件里 key 的出现顺序（注释态的也算）。
// 这就是选号优先级（FR-3.12）：上面的先用，限流才往下走。
func (e *Editor) Order() ([]string, error) {
	lines, err := e.Lines()
	if err != nil {
		return nil, err
	}
	var out []string
	for _, raw := range lines {
		if !keyLine(raw) {
			continue
		}
		line := strings.TrimSpace(raw)
		if strings.HasPrefix(line, "#") {
			line = strings.TrimSpace(strings.TrimPrefix(line, "#"))
		}
		secret, _ := splitLine(line)
		out = append(out, IDOf(secret))
	}
	return out, nil
}

// Move 把一把 key 在文件里上移/下移一格（delta=-1/+1，FR-3.12）。
//
// 为什么落成「文件行序」而不是另存一份顺序：key.txt 是唯一事实来源，
// 顺序必须跟着它走 —— 换个工具打开这个文件，看到的先后应该就是实际优先级，
// 重启/拷机也不会变。只交换两行 key 的内容，注释与空行不动。
func (e *Editor) Move(id string, delta int) error {
	if delta == 0 {
		return nil
	}
	lines, err := e.Lines()
	if err != nil {
		return err
	}
	idx, _, _, _, _, err := e.lineFor(lines, id)
	if err != nil {
		return err
	}
	step := 1
	if delta < 0 {
		step = -1
	}
	tgt := -1
	for i := idx + step; i >= 0 && i < len(lines); i += step {
		if keyLine(lines[i]) {
			tgt = i
			break
		}
	}
	if tgt < 0 {
		if step < 0 {
			return errors.New("已经在最上面了")
		}
		return errors.New("已经在最下面了")
	}
	lines[idx], lines[tgt] = lines[tgt], lines[idx]
	return e.write(lines)
}

// MoveTo 把一把 key 移到第 to 位（0 = 最优先；越界夹到两端，FR-3.12）。
//
// 拖动排序用这个：一次拖拽只写一次文件，避免「拖五格 = 五次原子写」在
// 中途被打断时留下半截顺序。实现上仍然是**只换 key 行的内容**，
// 分区注释与空行原地不动（跟 Move 同一套纪律）。
func (e *Editor) MoveTo(id string, to int) error {
	lines, err := e.Lines()
	if err != nil {
		return err
	}
	idx, _, _, _, _, err := e.lineFor(lines, id)
	if err != nil {
		return err
	}
	var pos []int // 文件里所有 key 行的行号，按出现先后
	for i, raw := range lines {
		if keyLine(raw) {
			pos = append(pos, i)
		}
	}
	cur := -1
	for i, p := range pos {
		if p == idx {
			cur = i
			break
		}
	}
	if cur < 0 {
		return errors.New("这把 key 不在文件里")
	}
	if to < 0 {
		to = 0
	}
	if to > len(pos)-1 {
		to = len(pos) - 1
	}
	if to == cur {
		return nil
	}
	step := 1
	if to < cur {
		step = -1
	}
	// 相邻对换逐个挪过去：pos 是固定的槽位，每换一次目标 key 前进一格。
	for c := cur; c != to; c += step {
		lines[pos[c]], lines[pos[c+step]] = lines[pos[c+step]], lines[pos[c]]
	}
	return e.write(lines)
}

// hasSeparator 报告这一行是不是显式写了网关（`key@host` 或 `host|key`）。
// 区分「显式写了默认网关」与「没写」很要紧：前者是用户的明确意图，
// 重写这一行时不能悄悄把网关删掉（面板会显示成没设置过）。
func hasSeparator(line string) bool {
	return strings.Contains(line, "@") || strings.Contains(line, "|")
}

// splitLine 复刻 parseBytes 的三形态拆分（不做合法性校验，只拆）。
// splitLine 与 Parse 共用 splitKeyLine（同一套 `key@host` / `host|key` / 裸 key 规则）。
func splitLine(line string) (secret, host string) { return splitKeyLine(line) }

// NormalizeHost 把用户/pill 传进来的网关写法归一（补 https://、去尾斜杠）。
// 返回空串表示「沿用默认」。
func NormalizeHost(h string) string {
	h = strings.TrimSpace(h)
	h = strings.TrimRight(h, "/")
	if h == "" {
		return DefaultHost
	}
	if !strings.HasPrefix(h, "http") {
		h = "https://" + h
	}
	return h
}

// ValidateSecret 做「进文件之前」的最后一道校验。
// 面板加 key 是最高频的写操作，报错必须具体到「为什么」，否则用户只能瞎试。
func ValidateSecret(secret, host string) error {
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return errors.New("key 不能为空")
	}
	if strings.ContainsAny(secret, " \t") {
		return errors.New("key 里不能有空格或制表符（行内注释会被拼进网关，造成非法 URL）")
	}
	if strings.ContainsAny(secret, "@|#") {
		return errors.New("key 里不能出现 @ | #（会破坏行的分隔语法）")
	}
	if strings.HasPrefix(secret, PaidPrefix) {
		return nil // cpk- 任意网关都收
	}
	if !strings.HasPrefix(secret, "sk-") {
		return fmt.Errorf("前缀既非 %s 也非 sk-，不会被采用", PaidPrefix)
	}
	// 网关不作限制：2026-10-31 实测国内站的 sk- key 可用，
	// 按「sk- 只配 apihub」拦下去会把好 key 挡在门外（与 Allowed 的口径保持一致）。
	return nil
}

// Add 追加一条 key。host 为空则用默认网关。
func (e *Editor) Add(secret, host string) (string, error) {
	secret = strings.TrimSpace(secret)
	host = NormalizeHost(host)
	if err := ValidateSecret(secret, host); err != nil {
		return "", err
	}
	lines, err := e.Lines()
	if err != nil {
		return "", err
	}
	id := IDOf(secret)
	for _, raw := range lines {
		l := strings.TrimSpace(strings.TrimPrefix(strings.TrimSpace(raw), "#"))
		if l == "" {
			continue
		}
		if s, _ := splitLine(l); s != "" && IDOf(s) == id {
			return "", errors.New("这个 key 已经在文件里了（同一把 key 重复添加只会被忽略）")
		}
	}
	line := secret
	if host != "" {
		// 用户/面板明确指定了网关就写进文件，即便它等于默认网关：
		// 这是「显式」与「留空」的差别，文件里看得见，面板也才能正确回显。
		line = secret + "@" + host
	}
	// 去掉结尾多余空行后追加，避免文件尾部空行越堆越多
	for len(lines) > 0 && strings.TrimSpace(lines[len(lines)-1]) == "" {
		lines = lines[:len(lines)-1]
	}
	lines = append(lines, line)
	if err := e.write(lines); err != nil {
		return "", err
	}
	return id, nil
}

// Remove 删除一条 key（统计不受影响：历史账目在 state.json 里）。
func (e *Editor) Remove(id string) error {
	lines, err := e.Lines()
	if err != nil {
		return err
	}
	i, _, _, _, _, err := e.lineFor(lines, id)
	if err != nil {
		return err
	}
	lines = append(lines[:i], lines[i+1:]...)
	return e.write(lines)
}

// SetHost 改网关，保留 key 本体（脱敏串「未改动」语义的落实点：
// 只改网关时前端传回脱敏串，我们把原文替换掉而不是把脱敏串写进去）。
func (e *Editor) SetHost(id, host string) error {
	lines, err := e.Lines()
	if err != nil {
		return err
	}
	i, secret, _, _, disabled, err := e.lineFor(lines, id)
	if err != nil {
		return err
	}
	host = NormalizeHost(host)
	if err := ValidateSecret(secret, host); err != nil {
		return err
	}
	line := secret
	if host != "" {
		line = secret + "@" + host
	}
	if disabled {
		line = "# " + line
	}
	lines[i] = line
	return e.write(lines)
}

// SetSecret 换掉 key 本体，保留网关与启用状态。
//
// 这是 FR-9.4 最危险的一次写操作：面板把表单值原样回传，用户没动过的字段
// 回传的是脱敏串（`cpk-ABCDEFGH****STUV`）。**脱敏串绝不能被当成新 key 写进文件** ——
// 真写进去，一次「改备注」的保存就会把可用密钥洗成废值，用户只能重录。
// 所以调用方（面板/接口）必须先用 IsMasked 判掉，本函数也再兜一道。
func (e *Editor) SetSecret(id, secret string) (string, error) {
	if IsMasked(secret) {
		return id, errors.New("收到的是脱敏串而非真实 key，已拒绝（脱敏串代表「未改动」）")
	}
	secret = strings.TrimSpace(secret)
	if secret == "" {
		return id, errors.New("key 不能为空")
	}
	lines, err := e.Lines()
	if err != nil {
		return id, err
	}
	i, _, host, explicit, disabled, err := e.lineFor(lines, id)
	if err != nil {
		return id, err
	}
	if err := ValidateSecret(secret, NormalizeHost(host)); err != nil {
		return id, err
	}
	line := secret
	if h := NormalizeHost(host); explicit && h != "" {
		line = secret + "@" + h
	}
	if disabled {
		line = "# " + line
	}
	lines[i] = line
	if err := e.write(lines); err != nil {
		return id, err
	}
	return IDOf(secret), nil
}

// Has 报告文件里是否已有该 id 的行（含被注释的停用行）。
func (e *Editor) Has(id string) bool {
	lines, err := e.Lines()
	if err != nil {
		return false
	}
	_, _, _, _, _, err = e.lineFor(lines, id)
	return err == nil
}

// IsMasked 判断一个提交值是不是脱敏串（FR-9.4 的「未改动」记号）。
// 判据用 `****`：Mask() 的产物必然含它，而真实 key 的字符集里不会有。
func IsMasked(v string) bool { return strings.Contains(v, "****") }

// SetEnabled 停用/启用一行：停用 = 加 `# ` 前缀（人可读、与整行注释同一机制，
// 用户手改也不会被下次解析误解）；启用 = 去掉前缀。
func (e *Editor) SetEnabled(id string, on bool) error {
	lines, err := e.Lines()
	if err != nil {
		return err
	}
	i, secret, host, explicit, disabled, err := e.lineFor(lines, id)
	if err != nil {
		return err
	}
	if on == !disabled {
		return nil // 已是目标状态，幂等返回（面板轮询重复点不该报错）
	}
	line := secret
	if h := NormalizeHost(host); explicit && h != "" {
		line = secret + "@" + h
	}
	if !on {
		line = "# " + line
	}
	lines[i] = line
	return e.write(lines)
}
