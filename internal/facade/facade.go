// Package facade 是 FR-14.0（v0.2.28 提前落地的门面第一块）：代理任务标识。
//
// 职责：为每个视频任务生成代理自己的 p-<id>，保存「代理 id → 上游 task_id +
// 建单号 + 创建参数（重建原料）+ 重建计数」，支持轮询翻译、换号续查与重建。
// 重建由 handler 按 classify 分类决定（可重建才重建，上限 3 次），本包只管账。
//
// 存储形态（用户拍板：所有任务都存创建参数、都支持重建）：
//   - 每任务一个文件 tasks/<pid>.json（含完整创建体，图生视频的 MB 级 body 也不进
//     state.json），结算/放弃/终态时删除；
//   - 内存索引启动时扫目录重建，无需另写映射文件。
//
// 并发：Mutex 保护；pid 生成用 crypto/rand 8 字节 hex（p- 前缀 + 16 hex）。
package facade

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// MaxRebuilds 是单任务重建上限（用户：3 次错误就返回错误）。
const MaxRebuilds = 3

// ErrUnknown 表示 pid 不在任务表里（已结算/已放弃/从未存在）。
var ErrUnknown = errors.New("代理任务不存在（已结算/已放弃，或从未创建）")

// Record 是一个代理任务的全部账目。Body 是创建请求体原样字节（重建原料）。
type Record struct {
	ProxyID    string          `json:"proxy_id"`
	UpstreamID string          `json:"upstream_id"`
	KeyID      string          `json:"key_id"`
	Model      string          `json:"model,omitempty"`
	Rebuilds   int             `json:"rebuilds"`
	CreatedAt  time.Time       `json:"created_at"`
	Body       json.RawMessage `json:"body"`
}

// Facade 管理全部代理任务。
type Facade struct {
	mu   sync.Mutex
	dir  string // tasks/ 目录
	now  func() time.Time
	task map[string]*Record
}

// New 打开（或初始化）任务目录并扫描建索引。
func New(dir string) *Facade {
	f := &Facade{dir: dir, now: time.Now, task: map[string]*Record{}}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return f
	}
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
			continue
		}
		b, err := os.ReadFile(filepath.Join(dir, e.Name()))
		if err != nil {
			continue
		}
		var r Record
		if json.Unmarshal(b, &r) == nil && r.ProxyID != "" {
			// 孤儿清理：超过 7 天的任务文件（正常任务几分钟就终态）直接删，
			// 防止图生视频的大 body 把任务目录撑爆。
			if f.now().Sub(r.CreatedAt) > 7*24*time.Hour {
				os.Remove(filepath.Join(dir, e.Name()))
				continue
			}
			f.task[r.ProxyID] = &r
		}
	}
	return f
}

// Create 登记一个新任务：生成 pid、落任务文件，返回 pid。
func (f *Facade) Create(upstreamID, keyID, model string, body []byte) (string, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var raw [8]byte
	if _, err := rand.Read(raw[:]); err != nil {
		return "", err
	}
	pid := "p-" + hex.EncodeToString(raw[:])
	rec := &Record{ProxyID: pid, UpstreamID: upstreamID, KeyID: keyID, Model: model,
		CreatedAt: f.now(), Body: append([]byte(nil), body...)}
	if err := f.write(rec); err != nil {
		return "", err
	}
	f.task[pid] = rec
	return pid, nil
}

// Lookup 取任务账目（副本）。
func (f *Facade) Lookup(pid string) (Record, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.task[pid]; ok {
		return *r, true
	}
	return Record{}, false
}

// ByUpstream 按上游 task_id 反查任务（轮询翻译用：调用方轮询的是 Agnes 原始 id，
// 重建后映射指向新 id——查一次映射才知道现在该问谁）。
func (f *Facade) ByUpstream(upstreamID string) (Record, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, r := range f.task {
		if r.UpstreamID == upstreamID {
			return *r, true
		}
	}
	return Record{}, false
}

// UpdateUpstream 重建后更新当前上游 task_id，并使重建计数 +1。
func (f *Facade) UpdateUpstream(pid, upstreamID, keyID string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	r, ok := f.task[pid]
	if !ok {
		return ErrUnknown
	}
	r.UpstreamID, r.KeyID = upstreamID, keyID
	r.Rebuilds++
	return f.write(r)
}

// Delete 终态清理（结算/放弃/重建次数耗尽）：删文件 + 删索引。
func (f *Facade) Delete(pid string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	delete(f.task, pid)
	os.Remove(filepath.Join(f.dir, pid+".json"))
}

// RebuildsLeft 报告还能重建几次（≥0）。
func (f *Facade) RebuildsLeft(pid string) int {
	f.mu.Lock()
	defer f.mu.Unlock()
	if r, ok := f.task[pid]; ok {
		return MaxRebuilds - r.Rebuilds
	}
	return 0
}

// List 返回全部任务（按建单时间升序），面板「在跑视频」用。
func (f *Facade) List() []Record {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]Record, 0, len(f.task))
	for _, r := range f.task {
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.Before(out[j].CreatedAt) })
	return out
}

// Count 报告任务总数。
func (f *Facade) Count() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return len(f.task)
}

func (f *Facade) write(r *Record) error {
	if err := os.MkdirAll(f.dir, 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	tmp := filepath.Join(f.dir, r.ProxyID+".tmp")
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, filepath.Join(f.dir, r.ProxyID+".json"))
}
