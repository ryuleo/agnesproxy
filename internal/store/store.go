// Package store 负责 state.json 的原子读写与损坏自愈（SRS FR-2.6 / FR-6.5 / C-10 / C-11 / FR-12）。
//
// 三条纪律：
//   - 原子写：写 path+".tmp" → Sync → Rename。参考实现用同法（auth.go:233-281 SaveAtomic）。
//   - 损坏自愈：JSON 解析失败 ⇒ 把坏文件改名 .corrupt-<ts> 保留取证，返回「空状态」继续跑，
//     绝不让进程起不来（FR-12.x）。
//   - schema 只增不减（C-10）：读老文件必须能起来，写新文件不得删字段。
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"

	"agnesproxy/internal/pool"
)

// Version 是当前 schema 版本。只递增、不复用。
const Version = 2

// State 是落盘的状态。不含任何明文 key（NFR-4.6）：键一律用 keys.IDOf 的 sha256[:16]。
type State struct {
	Version   int             `json:"version"`
	UpdatedAt time.Time       `json:"updated_at"`
	Keys      []pool.Snapshot `json:"keys"`
	Stats     json.RawMessage `json:"stats,omitempty"` // stats 引擎自己的快照，透传存
	// 未来只允许往下加字段；老文件缺字段=零值=可用（参考实现 stateFile.Version 零值视为 1）
	Affinity map[string]string `json:"affinity,omitempty"` // v1 内存态，persist=false 时留空（FR-5.3）
	// ModelsCatalog 是上游模型清单的落盘历史（FR-15.7，v1.50 新增）：键 = 站标签，
	// 值 = 该站最近一次成功取到的模型名与时刻。断网/401 时面板显示历史 + 失败原文，
	// 黑名单编辑（FR-3.16）的数据源不再重启失忆。只含模型名与时刻，无 key 痕迹。
	ModelsCatalog map[string]CatalogEntry `json:"models_catalog,omitempty"`
	// v2 起 Notes 移出本文件：备注是配置语义，住 config.json 的 notes（FR-1.9）。
	// 这是 C-10「只增不减」唯一一次删字段的破例，理由：备注随配置跨机迁移，
	// 留在这里会让两份事实来源互相漂移；老文件里的 notes 被本版忽略（迁移命令
	// --migrate-v2 已把它们搬进 config.json）。
}

// CatalogEntry 是一个站的清单历史（FR-15.7）。
type CatalogEntry struct {
	Models    []string  `json:"models"`
	FetchedAt time.Time `json:"fetched_at"`
}

// Store 是并发安全的单文件状态存储。
type Store struct {
	mu   sync.Mutex
	path string
	// now 便于测试注入
	now func() time.Time
}

// New 建存储。path 的目录会被 MkdirAll。
func New(path string) *Store { return &Store{path: path, now: time.Now} }

// Path 返回文件路径（日志与面板「文件位置」用）。
func (s *Store) Path() string { return s.path }

// Load 读状态。返回 (state, 是否首次运行/文件不存在, error)。
// 损坏文件不返回 error —— 改名保留后按空状态起（FR-12 自愈）。
func (s *Store) Load() (*State, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	data, err := os.ReadFile(s.path)
	if errors.Is(err, os.ErrNotExist) {
		return &State{Version: Version}, true, nil
	}
	if err != nil {
		return nil, false, err
	}
	var st State
	if uerr := json.Unmarshal(data, &st); uerr != nil {
		if rerr := os.Rename(s.path, s.corruptPath()); rerr != nil {
			return nil, false, fmt.Errorf("状态文件损坏且无法改名保留: %w（原始错误: %v）", rerr, uerr)
		}
		return &State{Version: Version}, true, nil
	}
	if st.Version == 0 {
		st.Version = 1 // 老文件无版本号 ⇒ 视为 1（参考实现同口径；v1 的 notes 字段本版忽略）
	}
	if st.Version > Version {
		// 新程序写过的文件被老程序读到：不写回、只用认识的字段，避免倒退覆盖
		return &st, false, fmt.Errorf("state.json version=%d 高于本程序 %d，按已知字段运行且不会写回", st.Version, Version)
	}
	return &st, false, nil
}

// Save 原子写。调用方负责在状态变更后即时落盘（C-11）。
func (s *Store) Save(st *State) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if st.Version > Version {
		// C-10 反向保护：不得把高版本文件（含本程序不认识的字段）写回，否则未来字段被抹掉
		return fmt.Errorf("拒绝写回：state.json version=%d 高于本程序 %d", st.Version, Version)
	}
	if st.Version == 0 {
		st.Version = Version
	}
	st.UpdatedAt = s.now()
	data, err := json.MarshalIndent(st, "", " ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(s.path), 0o755); err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_TRUNC|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := f.Write(data); err != nil {
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Sync(); err != nil { // 掉电/强杀不留半文件
		f.Close()
		os.Remove(tmp)
		return err
	}
	if err := f.Close(); err != nil {
		os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, s.path) // Windows 上 Rename 目标是已存在文件也原子替换
}

func (s *Store) corruptPath() string {
	return s.path + ".corrupt-" + s.now().Format("20060102-150405")
}
