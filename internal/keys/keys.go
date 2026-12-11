// Package keys 解析 key 行集合并给出入池后的密钥池。
//
// 规则来源：D:/workbuddy/agnes/_agnes_keys_master.py（母本，仓库内共 67 份副本），
// 逐条对齐 SRS FR-1。行为必须与母本一致，否则同一份 key 列表在代理与旧脚本里
// 会得到不同的池 —— 那将使得「代理统计」与「脚本实际用量」永久对不上账。
// （v0.2.25 起 key.txt 文件退役：行集合以密文住 config.json，解析口径不变。）
package keys

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"sync"
)

const (
	// DefaultHost 与母本 DEFAULT_HOST 一致：不带 @host 的 key 打国际站 apihub。
	DefaultHost = "https://apihub.agnes-ai.cn"
	// PaidPrefix 付费 key 前缀，全网关收。
	PaidPrefix = "cpk-"
)

// Key 是一把入池的密钥。ID 是 sha256(secret)[:16]，用作 state.json 的键
// （SRS §8：明文 key 绝不落盘，NFR-4.6）。
type Key struct {
	ID       string `json:"id"`
	Secret   string `json:"-"` // 仅内存；序列化必须为 -
	Host     string `json:"host"`
	Explicit bool   `json:"explicit"` // 行里显式标注过网关
	Paid     bool   `json:"paid"`
	Line     int    `json:"line"` // 源行号，便于面板指回原行
	// Disabled 表示这一行被 `#` 注释掉了（面板里的「停用」）。
	// 停用的 key **仍然要出现在面板里**（灰显）——否则用户会以为它被删了；
	// 但它不参与选号（IDs 不含它）。
	Disabled bool `json:"disabled"`
}

// Warning 是「行被跳过」的原因，供面板与日志展示（FR-1.2 行内注释禁止 → 报错而非静默吞掉）。
type Warning struct {
	Line   int
	Reason string
}

// Pool 是解析结果，并发安全。
//
// 为什么自带锁而不是「不可变值 + 上层换指针」：proxy 与 admin 都长期持有 *Pool，
// reload（面板保存 key、点重载）要就地生效。换指针需要两处同步，漏一处就出现
// 「代理按新池选出 id、admin 按旧池查不到」这类只在 reload 后才发作的怪 bug；
// 原地替换是原子的，调用方持有的指针始终有效。
type Pool struct {
	mu       sync.RWMutex
	keys     []Key
	warnings []Warning
}

// New 用现成的 Key 列表建池（测试与「程序内构造」用；文件解析走 Parse）。
// 不做入池规则校验：调用方给的就是最终内容。
func New(ks []Key) *Pool {
	cp := make([]Key, len(ks))
	copy(cp, ks)
	return &Pool{keys: cp}
}

// Keys 返回当前池内容的副本（顺序即入池顺序：付费优先，组内按 ID 稳定序）。
func (p *Pool) Keys() []Key {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Key, len(p.keys))
	copy(out, p.keys)
	return out
}

// Warnings 返回解析时跳过的行（面板与日志展示，FR-1.2）。
func (p *Pool) Warnings() []Warning {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]Warning, len(p.warnings))
	copy(out, p.warnings)
	return out
}

// Replace 用另一次解析的结果整体替换池内容（reload / 面板增删 key，FR-9.8）。
func (p *Pool) Replace(other *Pool) {
	if other == nil {
		return
	}
	other.mu.RLock()
	keys := make([]Key, len(other.keys))
	copy(keys, other.keys)
	warn := make([]Warning, len(other.warnings))
	copy(warn, other.warnings)
	other.mu.RUnlock()

	p.mu.Lock()
	p.keys, p.warnings = keys, warn
	p.mu.Unlock()
}

// IsCNHost 判断中国站网关。注意 apihub.agnes-ai.cn 含 "apihub" ⇒ 按国际站算
// （母本注释原话：「api.agnes-ai.cn；注意 apihub 不含子串 'api.agnes-ai.cn'」）。
func IsCNHost(h string) bool {
	return strings.Contains(h, "api.agnes-ai.cn") && !strings.Contains(h, "apihub")
}

// StationOf 给人看的站点名。两站**互不相通**：拿错网关的 key 一定 401，
// 所以面板必须把这个属性显式展示出来，不能只丢一个 URL 让人自己认。
func StationOf(host string) string {
	if IsCNHost(host) {
		return "国内站"
	}
	return "国际站"
}

// Allowed 判断一行 key 是否入池。
//
// 与母本 _allowed 的**有意差异**：母本拒绝「sk- + 中国站网关」，理由是两站互不相通。
// 但 2026-10-31 实测国内站的免费 sk- key 在 api.agnes-ai.cn 上是**可用**的
// （`GET /v1/models` 两次都 200），继续按前缀拦会把好 key 静默丢掉 —— 用户会看到
// 「key 列表里写了却没进池」。所以这里只校验前缀，两站不互通的防线交给行里
// **显式写的网关**：写成 apihub 的就只打 apihub，写错了上游自己回 401。
func Allowed(secret, host string) bool {
	if secret == "" || host == "" {
		return false
	}
	return strings.HasPrefix(secret, PaidPrefix) || strings.HasPrefix(secret, "sk-")
}

// IDOf 计算 key 的稳定 ID。
func IDOf(secret string) string {
	sum := sha256.Sum256([]byte(secret))
	return hex.EncodeToString(sum[:])[:16]
}

// ParseRows 解析行集合（v0.2.25 起的唯一入口：行集合来自 config.json 的解密块
// FR-1.9，不再从 key.txt 文件读）。rows 为空 ⇒ 空池 + nil（首启无 key 是正常态）。
//
// 支持三种行格式（与母本一致）：
//
//	<key>@<host>   显式网关
//	<host>|<key>   旧写法
//	<key>          打 DefaultHost
//
// 与母本的一个**有意差异**：母本对行内注释不做处理（会把 ` # 备注` 拼进 host 产生非法
// URL —— 这是 SRS 评审的头号问题），本实现改为**明确报错并跳过该行**（FR-1.2），
// 备注住在 config.json 的 notes 里。
func ParseRows(rows []byte) (*Pool, error) {
	if len(rows) == 0 {
		return New(nil), nil
	}
	return parseBytes(rows)
}

func parseBytes(data []byte) (*Pool, error) {
	p := &Pool{}
	// id → 在 p.keys 里的下标。同一把 key 既可能在「启用」行也可能在「停用」行
	// （用户手动注释又尾随一行），此时以**启用**那份为准。
	seen := map[string]int{}
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for n, raw := range lines {
		line := strings.TrimSpace(raw)
		if line == "" {
			continue
		}
		disabled := false
		if strings.HasPrefix(line, "#") {
			// 整行注释有两种：分区/说明文字（跳过）与「被停用的 key」（收下并标记）。
			// 子判据：去掉 # 后是否長得像一把 key（cpk-/sk- 前缀）。
			body := strings.TrimSpace(strings.TrimPrefix(line, "#"))
			if s, _ := splitKeyLine(body); !looksLikeSecret(s) {
				continue
			}
			line, disabled = body, true
		}
		if !disabled && (strings.Contains(line, " #") || strings.Contains(line, "\t#")) {
			p.warnings = append(p.warnings, Warning{Line: n + 1,
				Reason: "禁止行内注释（会被拼进 host 造成非法 URL）；备注请写在面板/state.json"})
			continue
		}
		secret, host := splitKeyLine(line)
		explicit := strings.Contains(line, "@") || strings.Contains(line, "|")
		host = strings.TrimRight(host, "/")
		if host != "" && !strings.HasPrefix(host, "http") {
			host = "https://" + host
		}
		if host == "" {
			host = DefaultHost
		}
		if secret == "" || !strings.HasPrefix(host, "http") {
			if !disabled {
				p.warnings = append(p.warnings, Warning{Line: n + 1, Reason: "key 或 host 为空"})
			}
			continue
		}
		if !Allowed(secret, host) {
			// 前缀不认识 ⇒ 入池没意义（放进去就是每次必 401）。停用行也一样丢弃：
			// 它不是「被停用的 key」，只是一行长得像 key 的东西。
			if !disabled {
				p.warnings = append(p.warnings, Warning{Line: n + 1,
					Reason: "入池规则不通过：前缀既非 cpk- 也非 sk-"})
			}
			continue
		}
		id := IDOf(secret)
		if idx, ok := seen[id]; ok {
			// 同一把 key 两行：启用态胜出（停用行可能只是用户忘了删的备份）。
			if p.keys[idx].Disabled && !disabled {
				p.keys[idx].Disabled = false
				p.keys[idx].Line = n + 1
			} else if !disabled {
				p.warnings = append(p.warnings, Warning{Line: n + 1, Reason: "重复 key，已忽略"})
			}
			continue
		}
		seen[id] = len(p.keys)
		p.keys = append(p.keys, Key{
			ID: id, Secret: secret, Host: host, Disabled: disabled,
			Explicit: explicit, Paid: strings.HasPrefix(secret, PaidPrefix), Line: n + 1,
		})
	}
	// 不改顺序：**文件行序就是优先级**（FR-3.12）。上面的先用，那把被限流/冷却了
	// 才轮到下面那把；面板的上移/下移就是改这里的行序。
	// （旧口径是「付费优先 + 按 ID 稳定排序」，那会让用户排好的顺序失效，已废弃。）
	if len(p.keys) == 0 {
		return p, errors.New("key 列表里没有可用的 key（需 cpk- 或 sk- 前缀）")
	}
	if len(p.IDs()) == 0 {
		return p, errors.New("key 列表里的 key 全部被停用（行首 #）：至少启用一把才能转发")
	}
	return p, nil
}

// splitKeyLine 拆 `key@host` / `host|key` / 裸 key 三种写法（与 Editor.splitLine 同构）。
func splitKeyLine(line string) (secret, host string) {
	switch {
	case strings.Contains(line, "@"):
		i := strings.Index(line, "@")
		return strings.TrimSpace(line[:i]), strings.TrimSpace(line[i+1:])
	case strings.Contains(line, "|"):
		i := strings.Index(line, "|")
		return strings.TrimSpace(line[i+1:]), strings.TrimSpace(line[:i])
	default:
		return strings.TrimSpace(line), DefaultHost
	}
}

// looksLikeSecret 判断一段文本是不是 key（而不是分区注释里的中文标题/模板示例）。
//
// 光看前缀不够：key.txt 模板里那几行 `#   cpk-你的付费key@...` 也是 cpk- 开头，
// 会把它们当成「已停用的 key」列到面板上。真 key 的正文只可能是 URL-safe 的
// ASCII（base64url 风格），所以要求前缀之后全是 [A-Za-z0-9_-]。
func looksLikeSecret(s string) bool {
	var rest string
	switch {
	case strings.HasPrefix(s, PaidPrefix):
		rest = s[len(PaidPrefix):]
	case strings.HasPrefix(s, "sk-"):
		rest = s[3:]
	default:
		return false
	}
	if rest == "" {
		return false
	}
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '_' || c == '-' {
			continue
		}
		return false
	}
	return true
}

// 注：**不读环境变量**。母本会把 `AGNES_API_KEY` 当额外迪底并进池，但那会让
// 「key.txt 里明明没有、面板里却多出一把」变成悬案（2026-10-31 用户就为此问过
// 「怎么只有一个key」），而便携 exe 拷到别人机器上还会受对方环境变量影响。
// 入池来源只有一处：exe 旁边的 key.txt。

// IDs 返回全部 key id（顺序即池顺序）。
// IDs 返回**可参与选号**的 key（停用的不算，否则会被挑中去打上游）。
// 面板展示要连停用的一起列，用 Keys()。
func (p *Pool) IDs() []string {
	p.mu.RLock()
	defer p.mu.RUnlock()
	out := make([]string, 0, len(p.keys))
	for _, k := range p.keys {
		if k.Disabled {
			continue
		}
		out = append(out, k.ID)
	}
	return out
}

// Has 报告 id 是否在池内（面板增删 key 后自检用）。
func (p *Pool) Has(id string) bool {
	_, ok := p.Secret(id)
	return ok
}

// Secret 按 id 取明文（reveal 接口专用，必须走鉴权，FR-9.5）。
func (p *Pool) Secret(id string) (string, bool) {
	p.mu.RLock()
	defer p.mu.RUnlock()
	for _, k := range p.keys {
		if k.ID == id {
			return k.Secret, true
		}
	}
	return "", false
}

// Mask 脱敏：前 12 + **** + 后 4（FR-9.5，且脱敏串本身是「未改动」记号，FR-9.4）。
func Mask(secret string) string {
	if len(secret) <= 17 {
		return secret[:1] + "****"
	}
	return fmt.Sprintf("%s****%s", secret[:12], secret[len(secret)-4:])
}
