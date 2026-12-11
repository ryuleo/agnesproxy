package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// 日志轮转参数（FR-8.4 / FR-12.3）：按天切，最多留 14 天，单文件超 8MB 也切。
const (
	LogKeepDays = 14
	logMaxBytes = 8 << 20
)

// DailyWriter 是「按天 + 按大小」轮转的日志文件写入器（FR-12.3）。
//
// 为什么不用现成库：依赖封闭是硬约束（FR-11.13，require 块 ≤4 行），
// 而这件事本身只有 40 行。写失败一律**吞掉并退化到丢弃**——
// 日志写不进去绝不能把代理搞崩（它是唯一入口，崩了整个链路断）。
type DailyWriter struct {
	mu      sync.Mutex
	dir     string
	prefix  string
	f       *os.File
	day     string
	written int64
	now     func() time.Time
	failed  bool // 一旦写失败就不反复重试，避免每行日志都触发一次 IO 错误
}

// OpenLog 打开（或创建）当天的日志文件，并清理过期文件。
func OpenLog(dir, prefix string) (*DailyWriter, error) {
	if err := EnsureDir(dir); err != nil {
		return nil, err
	}
	w := &DailyWriter{dir: dir, prefix: prefix, now: time.Now}
	if err := w.openLocked(); err != nil {
		return nil, err
	}
	w.purgeLocked()
	return w, nil
}

// SetClock 供测试注入时间。
func (w *DailyWriter) SetClock(f func() time.Time) { w.now = f }

// Path 返回当前日志文件路径（面板「查看日志」要用）。
func (w *DailyWriter) Path() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.pathLocked()
}

// Dir 返回日志目录。
func (w *DailyWriter) Dir() string { return w.dir }

func (w *DailyWriter) pathLocked() string {
	return filepath.Join(w.dir, fmt.Sprintf("%s-%s.log", w.prefix, w.day))
}

func (w *DailyWriter) openLocked() error {
	w.day = w.now().Format("2006-01-02")
	f, err := os.OpenFile(w.pathLocked(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
	if err != nil {
		return err
	}
	if w.f != nil {
		// 必须关掉旧句柄：否则每天泄漏一个 fd，Windows 上还会导致旧文件
		// 被占着删不掉（清理逻辑与用户的「删日志」都会失败）。
		w.f.Close()
	}
	if st, err := f.Stat(); err == nil {
		w.written = st.Size()
	}
	w.f = f
	w.failed = false
	return nil
}

// Write 实现 io.Writer：先判轮转，再写。
func (w *DailyWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.failed {
		return len(p), nil // 已退化：假装成功，别让调用方反复报错
	}
	if w.needRotateLocked() {
		if err := w.rotateLocked(); err != nil {
			w.failed = true
			return len(p), nil
		}
	}
	n, err := w.f.Write(p)
	w.written += int64(n)
	if err != nil {
		w.failed = true
		return len(p), nil
	}
	return len(p), nil
}

func (w *DailyWriter) needRotateLocked() bool {
	if w.f == nil {
		return true
	}
	if w.now().Format("2006-01-02") != w.day {
		return true
	}
	return w.written >= logMaxBytes
}

func (w *DailyWriter) rotateLocked() error {
	if err := w.openLocked(); err != nil {
		return err
	}
	// 轮转是清理旧日志最自然的时机：服务长期常驻时 OpenLog 一辈子只跑一次。
	w.purgeLocked()
	return nil
}

// Close 关闭当前文件。
func (w *DailyWriter) Close() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.f == nil {
		return nil
	}
	err := w.f.Close()
	w.f = nil
	return err
}

// purgeLocked 删掉超过 LogKeepDays 的旧日志（按文件名里的日期判，不看 mtime——
// 拷来拷去的文件 mtime 会被改，文件名里的日期才是事实）。
func (w *DailyWriter) purgeLocked() {
	entries, err := os.ReadDir(w.dir)
	if err != nil {
		return
	}
	cutoff := w.now().AddDate(0, 0, -LogKeepDays)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		name := e.Name()
		if len(name) < len(w.prefix)+11 || name[:len(w.prefix)] != w.prefix {
			continue
		}
		// 形如 <prefix>-2026-10-29.log
		day := name[len(w.prefix)+1 : len(w.prefix)+11]
		t, err := time.Parse("2006-01-02", day)
		if err != nil {
			continue
		}
		if t.Before(cutoff) {
			os.Remove(filepath.Join(w.dir, name))
		}
	}
}
