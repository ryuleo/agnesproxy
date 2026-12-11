package feedback

import (
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// FR-16 核心：环形 50、原子持久化、限频、忽略。
func TestAddListRoundTrip(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "feedback.json"))
	if _, err := s.Add("  返回内容和 prompt 无关  ", "1.2.3.4", nil); err != nil {
		t.Fatal(err)
	}
	list := s.List()
	if len(list) != 1 {
		t.Fatalf("条数 %d want 1", len(list))
	}
	if list[0].Note != "返回内容和 prompt 无关" || list[0].IP != "1.2.3.4" {
		t.Fatalf("内容不符：%+v", list[0])
	}
	if list[0].TS.IsZero() {
		t.Fatal("时间戳缺失")
	}
	// 新的在前
	if _, err := s.Add("第二条", "1.2.3.4", nil); err != nil {
		t.Fatal(err)
	}
	if s.List()[0].Note != "第二条" {
		t.Fatal("List 应倒序（新的在前）")
	}
	// 持久化：新实例读回
	s2 := New(filepath.Join(dir, "feedback.json"))
	if s2.Count() != 2 {
		t.Fatalf("持久化丢失：%d", s2.Count())
	}
}

func TestRingCapFifty(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "feedback.json"))
	for i := 0; i < 55; i++ {
		// 每条不同 IP：本测试验环形上限，避开 10/min 限频
		if _, err := s.Add("note-"+strconv.Itoa(i), "10.0.0."+strconv.Itoa(i%200+1), nil); err != nil {
			t.Fatal(err)
		}
	}
	if s.Count() != MaxEntries {
		t.Fatalf("环形上限失效：%d want 50", s.Count())
	}
	list := s.List()
	if list[len(list)-1].Note != "note-5" {
		t.Fatalf("最老 5 条应被淘汰，最老实存 %s", list[len(list)-1].Note)
	}
	if list[0].Note != "note-54" {
		t.Fatalf("最新不符：%s", list[0].Note)
	}
}

func TestRejects(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "feedback.json"))
	if _, err := s.Add("   ", "1.1.1.1", nil); err != ErrEmpty {
		t.Fatalf("空内容应 ErrEmpty，实得 %v", err)
	}
	if _, err := s.Add(strings.Repeat("x", MaxNoteLen+1), "1.1.1.1", nil); err != ErrTooLong {
		t.Fatalf("超长应 ErrTooLong，实得 %v", err)
	}
	// 限频：同 IP 前 10 次过、第 11 次拒；不同 IP 不受影响
	for i := 0; i < 10; i++ {
		if _, err := s.Add("ok", "9.9.9.9", nil); err != nil {
			t.Fatalf("第 %d 次不应限频：%v", i+1, err)
		}
	}
	if _, err := s.Add("ok", "9.9.9.9", nil); err != ErrRateLimited {
		t.Fatalf("第 11 次应 ErrRateLimited，实得 %v", err)
	}
	if _, err := s.Add("ok", "8.8.8.8", nil); err != nil {
		t.Fatalf("不同 IP 不应受限：%v", err)
	}
}

func TestDismiss(t *testing.T) {
	s := New(filepath.Join(t.TempDir(), "feedback.json"))
	id, err := s.Add("第一条", "1.1.1.1", nil)
	if err != nil {
		t.Fatal(err)
	}
	s.Add("第二条", "1.1.1.1", nil)
	if ok, _ := s.Dismiss(id); !ok {
		t.Fatal("Dismiss 应命中")
	}
	if s.Count() != 1 {
		t.Fatalf("删除后条数 %d want 1", s.Count())
	}
	if ok, _ := s.Dismiss(id); ok {
		t.Fatal("重复删除应 false")
	}
	s.DismissAll()
	if s.Count() != 0 {
		t.Fatalf("清空后条数 %d", s.Count())
	}
}

// 时钟可注入（与 store 同款测试纪律）。
func TestClockInjectable(t *testing.T) {
	dir := t.TempDir()
	s := New(filepath.Join(dir, "feedback.json"))
	pinned := time.Date(2026, 11, 2, 9, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return pinned }
	if _, err := s.Add("时间戳用注入时钟", "1.1.1.1", nil); err != nil {
		t.Fatal(err)
	}
	if got := s.List()[0].TS; !got.Equal(pinned) {
		t.Fatalf("时间戳 %v want %v", got, pinned)
	}
}

// sanitizeNote 回归锁（0.2.63）：GBK 提交（json.Unmarshal 后含 U+FFFD）→
// 占位标注，不再裸存「锟斤拷」；正常 UTF-8 原样透传。
func TestSanitizeNote(t *testing.T) {
	cases := []struct {
		name, in, wantSub string
		wantExact         bool
	}{
		{"正常 UTF-8 原样", "出图失败：尺寸不对", "出图失败：尺寸不对", true},
		{"含替换符 → 占位标注", "实\ufffd\ufffd：\ufffd\ufffd通道", "（注：提交方编码非 UTF-8", false},
		{"替换符被统一占位", "\ufffd\ufffd\ufffd", "（注：提交方编码非 UTF-8", false},
	}
	for _, c := range cases {
		got := sanitizeNote(c.in)
		if c.wantExact {
			if got != c.wantSub {
				t.Errorf("%s：got %q want %q", c.name, got, c.wantSub)
			}
		} else if !strings.Contains(got, c.wantSub) {
			t.Errorf("%s：got %q want 含 %q", c.name, got, c.wantSub)
		}
	}
	// 占位标注后不得再有裸替换符
	if got := sanitizeNote("\ufffd\ufffd"); strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("占位后仍含裸替换符: %q", got)
	}
}
