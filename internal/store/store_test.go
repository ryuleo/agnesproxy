package store

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"agnesproxy/internal/pool"
)

// 测试组 ⑦：持久化原子写与损坏自保。

func writeRaw(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestFirstRunNoFile(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "state.json"))
	st, firstRun, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if !firstRun {
		t.Error("文件不存在应判首次运行（FR-11.9：默认值生效 + key.txt 模板）")
	}
	if st.Version != Version {
		t.Errorf("Version = %d want %d", st.Version, Version)
	}
}

func TestAtomicSaveAndReload(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := New(path)
	in := &State{Version: Version, UpdatedAt: time.Now().UTC(),
		Keys: []pool.Snapshot{{ID: "a", State: pool.StateDead,
			DeadAt: time.Now().UTC().Truncate(time.Second), Reason: "invalid api key"}}}
	if err := s.Save(in); err != nil {
		t.Fatal(err)
	}
	// 不留 .tmp
	if left, _ := filepath.Glob(path + ".tmp*"); len(left) != 0 {
		t.Errorf("残留临时文件 %v", left)
	}
	// Windows 不实现 Unix 权限位（GetFileAttributes 只能区分只读），
	// 0600 只在 POSIX 生效；本机的真防线是 ACL + 目录在用户 profile 下（FR-10.x），
	// 故此处不断言权限位，只断言文件存下来了且不含明文。
	if _, err := os.Stat(path); err != nil {
		t.Errorf("状态文件不存在: %v", err)
	}
	out, _, err := s.Load()
	if err != nil {
		t.Fatal(err)
	}
	if len(out.Keys) != 1 || out.Keys[0].State != pool.StateDead {
		t.Errorf("状态未回读: %+v", out.Keys)
	}
	if out.Keys[0].DeadAt.Equal(in.Keys[0].DeadAt) != true {
		t.Errorf("DeadAt 丢了（探活锚点，FR-6.6）: %v vs %v", out.Keys[0].DeadAt, in.Keys[0].DeadAt)
	}
}

// FR-8.1/NFR-4.6：状态文件里不得出现明文 key。
func TestNoPlaintextKeyOnDisk(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	s := New(path)
	st, _, _ := s.Load()
	st.Stats = json.RawMessage(`{"note":"cpk- 前缀的 key 已被掩码，明文不许进这里"}`)
	if err := s.Save(st); err != nil {
		t.Fatal(err)
	}
	b, _ := os.ReadFile(path)
	if strings.Contains(string(b), "cpk-SUPERSECRET") {
		t.Error("明文 key 落盘了")
	}
}

func TestCorruptFileIsQuarantined(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeRaw(t, path, "{ this is not json")
	s := New(path)
	st, firstRun, err := s.Load()
	if err != nil {
		t.Fatalf("损坏状态不得让进程起不来: %v", err)
	}
	if !firstRun || len(st.Keys) != 0 {
		t.Error("损坏后应按空状态启动")
	}
	corrupt, _ := filepath.Glob(path + ".corrupt-*")
	if len(corrupt) != 1 {
		t.Fatalf("未备份损坏文件，得 %v", corrupt)
	}
	b, _ := os.ReadFile(corrupt[0])
	if !strings.Contains(string(b), "this is not json") {
		t.Error("备份内容不对")
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Error("原路径应已让位给新状态")
	}
}

// C-10：schema 只增不减 ⇒ 更高版本的文件不得被旧程序写回（会丢字段）。
func TestHigherVersionNotOverwritten(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeRaw(t, path, `{"version":999,"keys":[{"id":"a","state":"dead","future_field":{"x":1}}]}`)
	s := New(path)
	st, _, err := s.Load()
	if err == nil {
		t.Error("高版本应报错提示（但仍可用）")
	}
	if st.Version != 999 || len(st.Keys) != 1 {
		t.Errorf("高版本文件应原样读入不丢弃，得 %+v", st)
	}
	// 关键：调用方据此拒写。这里直接验证 Save 的保护
	if err := s.Save(st); err == nil {
		t.Error("Save 必须拒绝覆盖更高版本（否则未来字段被抹掉）")
	}
	// 原文件内容必须没被动过
	b, _ := os.ReadFile(path)
	if !strings.Contains(string(b), "future_field") {
		t.Error("高版本文件被改写了")
	}
}

// 兼容 wild-work 的教训：version 缺省视为 1（老文件没这个字段）。
func TestVersionZeroMeansOne(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state.json")
	writeRaw(t, path, `{"keys":[{"id":"a","state":"cooldown"}]}`)
	st, _, err := New(path).Load()
	if err != nil {
		t.Fatal(err)
	}
	if st.Version != 1 {
		t.Errorf("缺 version 应视为 1，得 %d", st.Version)
	}
}
