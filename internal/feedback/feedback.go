// Package feedback 存储调用方提交的反馈（FR-16，v0.2.37）。
//
// 设计：
//   - 独立文件 feedback.json（不进 state.json——反馈是「人看的便签」，不是账本，
//     单独生命周期单独清理，state 保持瘦）；
//   - 环形上限 50 条（FIFO 淘汰最老），原子写（tmp+Sync+Rename，state.go 同款）；
//   - 按 IP 限频 10 次/分钟（防灌水；0.0.0.0 暴露档下这是唯一免登录可写端点，
//     最坏情况 = 垃圾便签挤掉旧便签，伤不到账本与 key）。
package feedback

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

// MaxEntries 环形上限。
const MaxEntries = 50

// MaxNoteLen 单条反馈正文上限（字节）。
const MaxNoteLen = 4000

// ErrEmpty / ErrTooLong / ErrRateLimited 是 Add 的三种拒绝原因。
var (
	ErrEmpty       = errors.New("反馈内容不能为空")
	ErrTooLong     = errors.New("反馈超过 4KB 上限")
	ErrRateLimited = errors.New("反馈过于频繁，请稍后再试")
)

// Entry 是一条反馈。Ctx 是代理自动附的技术现场（agent 只写主观描述）。
type Entry struct {
	ID       string    `json:"id"`
	TS       time.Time `json:"ts"`
	Note     string    `json:"note"`
	IP       string    `json:"ip,omitempty"`
	Version  string    `json:"version,omitempty"`
	InFlight int       `json:"in_flight,omitempty"`
	LastFail string    `json:"last_fail,omitempty"` // 最近一次失败摘要（kind/status/endpoint），可为空
}

type persisted struct {
	Entries []Entry `json:"entries"`
}

// reReplacementChar 匹配 UTF-8 解码失败产生的替换符（0.2.37 实测：调用方用
// PowerShell/curl 提交 GBK 编码的 JSON，服务端按 UTF-8 硬解 ⇒ 每个汉字变
// U+FFFD，存盘后面板显示「锟斤拷」式乱码，永远读不回来）。
var reReplacementChar = regexp.MustCompile("\uFFFD")

// sanitizeNote 清洗反馈正文：UTF-8 合法性检查 + 修复。
//
// 为什么在存储层修而不是要求调用方改：反馈通道的调用方是 agent/脚本（curl、
// PowerShell Invoke-RestMethod），Windows 上 PowerShell 5.x 的默认编码是 GBK，
// `-d '中文'` 发出去的就是 GBK 字节——要求「每个调用方先转 UTF-8」等于要求
// 用户改脚本，而反馈通道存在的意义就是让 agent 随手写便签。
//
// 修法（保守，只救能救的）：
//  1. UTF-8 合法 ⇒ 原样返回（绝大多数情况，零开销）；
//  2. 含 U+FFFD ⇒ 已被上游 json.Unmarshal 洗过、原始字节不可恢复，用「�」
//     占位标注（至少人知道这里丢过字），不猜内容；
//  3. 完全非法的 UTF-8 字节串（理论上进不到这里——json.Unmarshal 已挡）
//     ⇒ 同 2 处理。
//
// 不引入 golang.org/x/text 做 GBK 猜测转码：json.Unmarshal 之后字节信息已丢
// （U+FFFD 是不可逆替换），转码无从谈起；真要根治得在 readBody 层拦原始字节，
// 而 4KB 正文里混 GBK 的场景值得为它加依赖+复杂度吗——不值得，占位标注够用。
func sanitizeNote(note string) string {
	if utf8.ValidString(note) && !strings.ContainsRune(note, '\uFFFD') {
		return note
	}
	// 有替换符：原始字节已不可恢复。占位符用「□」（U+25A1 WHITE SQUARE）——
	// 它不是 U+FFFD，人一眼知道「这里丢过字」，且不会再被本函数二次命中。
	note = reReplacementChar.ReplaceAllString(note, "□")
	return note + "（注：提交方编码非 UTF-8，部分文字已丢失；请用 UTF-8 编码重新提交）"
}

// Store 是反馈存储（并发安全）。
type Store struct {
	mu      sync.Mutex
	path    string
	entries []Entry
	// 限频：ip → 最近提交时刻序列
	hits map[string][]time.Time
	now  func() time.Time
}

// New 打开（或初始化）反馈文件。损坏自愈：改名留底后按空起（state.go 同款纪律）。
func New(path string) *Store {
	s := &Store{path: path, hits: map[string][]time.Time{}, now: time.Now}
	if b, err := os.ReadFile(path); err == nil {
		var p persisted
		if json.Unmarshal(b, &p) == nil {
			s.entries = p.Entries
		} else {
			_ = os.Rename(path, path+".corrupt-"+s.now().Format("20060102-150405"))
		}
	}
	return s
}

// Allow 按 IP 限频：10 次/分钟。窗口滑动，超窗自动剪。
func (s *Store) Allow(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	var kept []time.Time
	for _, t := range s.hits[ip] {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) >= 10 {
		s.hits[ip] = kept
		return false
	}
	s.hits[ip] = append(kept, now)
	return true
}

// Add 追加一条反馈（环形 FIFO，超 50 淘汰最老）并落盘。
// ctxIn 提供自动上下文（version/inFlight/lastFail 由调用方填）。
// Add 存一条反馈。note 先经 sanitizeNote（见下）。
func (s *Store) Add(note, ip string, ctx func(e *Entry)) (string, error) {
	note = sanitizeNote(note)
	note = strings.TrimSpace(note)
	if note == "" {
		return "", ErrEmpty
	}
	if len(note) > MaxNoteLen {
		return "", ErrTooLong
	}
	if !s.Allow(ip) {
		return "", ErrRateLimited
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	e := Entry{ID: hex.EncodeToString(raw[:]), TS: s.now(), Note: note, IP: ip}
	if ctx != nil {
		ctx(&e)
	}
	s.entries = append(s.entries, e)
	for len(s.entries) > MaxEntries {
		s.entries = s.entries[1:]
	}
	return e.ID, s.save()
}

// List 按时间倒序返回全部反馈（新的在前）。
func (s *Store) List() []Entry {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Entry, len(s.entries))
	for i, e := range s.entries {
		out[len(s.entries)-1-i] = e
	}
	return out
}

// Dismiss 删除一条（面板「忽略」按钮）。返回是否真的删了。
func (s *Store) Dismiss(id string) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i, e := range s.entries {
		if e.ID == id {
			s.entries = append(s.entries[:i], s.entries[i+1:]...)
			return true, s.save()
		}
	}
	return false, nil
}

// DismissAll 清空（面板「全部忽略」）。
func (s *Store) DismissAll() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.entries = nil
	return s.save()
}

// Count 当前条数（面板徽标）。
func (s *Store) Count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.entries)
}

// save 原子写：tmp → Sync → Rename。
func (s *Store) save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	b, err := json.MarshalIndent(persisted{Entries: s.entries}, "", "  ")
	if err != nil {
		return err
	}
	b = append(b, '\n')
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	if fh, err := os.Open(tmp); err == nil {
		_ = fh.Sync()
		_ = fh.Close()
	}
	return os.Rename(tmp, s.path)
}
