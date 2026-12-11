package platform

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"
)

// 本包按 NFR-3.1（v1.6.5）不计入覆盖率红线，但这几条是**真能写出来**的结构断言：
// 数据目录选择、日志轮转、单实例锁、自启命令形态。剩下的 Win32 部分靠 --selftest。

func TestDataDirEnvOverrideWins(t *testing.T) {
	want := filepath.Join(t.TempDir(), "custom")
	t.Setenv(EnvDataDir, want)
	if got := DataDir("C:/somewhere/agnes-proxy.exe"); got != want {
		t.Fatalf("环境变量应优先：want %q got %q", want, got)
	}
}

func TestDataDirPrefersWritableExeDir(t *testing.T) {
	t.Setenv(EnvDataDir, "")
	dir := t.TempDir()
	if got := DataDir(filepath.Join(dir, "agnes-proxy.exe")); got != dir {
		t.Fatalf("可写的 exe 目录应被采用（便携形态）：want %q got %q", dir, got)
	}
}

func TestDataDirFallsBackWhenExeDirUnwritable(t *testing.T) {
	t.Setenv(EnvDataDir, "")
	// 用一个不存在的目录当 exe 目录：CreateTemp 必然失败 ⇒ 必须回退到用户目录，
	// 绝不能返回那个不可写路径（否则用户双击后静默失败）。
	missing := filepath.Join(t.TempDir(), "nope", "deeper")
	got := DataDir(filepath.Join(missing, "agnes-proxy.exe"))
	if got == missing {
		t.Fatal("不可写的 exe 目录不得被当作数据目录")
	}
	if got == "" || got == "." {
		t.Fatalf("应回退到用户目录，实得 %q", got)
	}
}

func TestDailyWriterRotatesByDayAndPurgesOld(t *testing.T) {
	dir := t.TempDir()
	w, err := OpenLog(dir, "agnes-proxy")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()

	base := time.Date(2026, 10, 29, 23, 59, 0, 0, time.Local)
	cur := base
	w.SetClock(func() time.Time { return cur })

	if _, err := w.Write([]byte("day one\n")); err != nil {
		t.Fatal(err)
	}
	// 造一个 20 天前的旧日志，验证会被清掉
	old := filepath.Join(dir, "agnes-proxy-"+base.AddDate(0, 0, -20).Format("2006-01-02")+".log")
	if err := os.WriteFile(old, []byte("ancient\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	cur = base.Add(2 * time.Minute) // 跨天
	if _, err := w.Write([]byte("day two\n")); err != nil {
		t.Fatal(err)
	}
	if got := filepath.Base(w.Path()); got != "agnes-proxy-2026-10-30.log" {
		t.Fatalf("跨天后应写到新文件，实得 %q", got)
	}
	// 跨天那次写入会触发清理
	if _, err := os.Stat(old); !os.IsNotExist(err) {
		t.Fatalf("超过 %d 天的日志应被清理: %v", LogKeepDays, err)
	}
	// 当天的两份都还在（按天切，不是覆盖）
	if _, err := os.Stat(filepath.Join(dir, "agnes-proxy-2026-10-29.log")); err != nil {
		t.Fatalf("昨天的日志不该被删: %v", err)
	}
}

func TestDailyWriterDegradesInsteadOfFailing(t *testing.T) {
	// 日志写不进去绝不能把代理搞崩：Write 应「假装成功」而不是返回错误。
	w := &DailyWriter{dir: filepath.Join(t.TempDir(), "gone"), prefix: "x", now: time.Now}
	w.failed = true
	n, err := w.Write([]byte("hello"))
	if err != nil || n != 5 {
		t.Fatalf("已退化的写入器应吞掉错误并回报全部写入：n=%d err=%v", n, err)
	}
}

func TestAcquireReportsLivePeer(t *testing.T) {
	dir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/wake" || r.Header.Get("X-Internal-Auth") != "s3cret" {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		// 真实 /wake 总是带回一个带令牌的登录链接；只回 200 不算活着
		// （WakePeer 要求 url 非空，否则二级启动拿不到面板地址）。
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		fmt.Fprint(w, `{"ok":true,"url":"http://127.0.0.1:1/?t=deadbeef"}`)
	}))
	defer srv.Close()
	port, _ := strconv.Atoi(strings.TrimPrefix(strings.TrimPrefix(srv.URL, "http://"), "127.0.0.1:"))

	first, err := Acquire(dir)
	if err != nil {
		t.Fatalf("首次取锁应成功: %v", err)
	}
	if err := first.Update(port, "s3cret"); err != nil {
		t.Fatal(err)
	}
	defer first.Release()

	_, err = Acquire(dir)
	var running *ErrAlreadyRunning
	if !errors.As(err, &running) {
		t.Fatalf("旧实例活着时应返回 ErrAlreadyRunning，实得 %v", err)
	}
	if running.Peer.Port != port {
		t.Fatalf("应带出旧实例端口 %d，实得 %d", port, running.Peer.Port)
	}
}

func TestAcquireClearsStaleLock(t *testing.T) {
	dir := t.TempDir()
	// 手工造一个「没有端口」的陈旧锁：模拟上次崩溃留下的文件。
	// 绝不能弹「已在运行」——那会让用户以为程序还活着，其实早死了。
	if err := os.WriteFile(filepath.Join(dir, LockName), []byte(`{"pid":99999}`), 0o644); err != nil {
		t.Fatal(err)
	}
	l, err := Acquire(dir)
	if err != nil {
		t.Fatalf("陈旧锁应被清理并成功取锁: %v", err)
	}
	defer l.Release()
	if !l.held {
		t.Fatal("应持有锁")
	}
}

func TestReleaseIsIdempotent(t *testing.T) {
	l, err := Acquire(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	l.Release()
	l.Release() // 二次调用不得 panic（优雅退出路径会走到）
}

// 重启交接竞态回归锁（0.2.54 现场）：旧实例 shutdown 收尾晚于新实例抢锁，
// Release 若无条件 os.Remove，删掉的是**新实例**的锁——下次双击 exe 会绕过
// 唤醒直接 bind 撞端口、弹「启动失败」。删前必须校验锁文件 PID 还是本进程。
func TestReleaseSparesTakenOverLock(t *testing.T) {
	dir := t.TempDir()

	old, err := Acquire(dir)
	if err != nil {
		t.Fatalf("旧实例取锁应成功: %v", err)
	}
	if err := old.Update(8787, "s3cret"); err != nil {
		t.Fatal(err)
	}

	// 交接：模拟新实例清掉旧锁、写自己的锁。两个实例必然是**不同进程**，
	// 单测里只有本进程一个 PID，所以直接把锁文件写成别人的 PID。
	// （Peer 结构体在这里可用：同包测试。）
	peer := Peer{PID: os.Getpid() + 1, Port: 8787, InternalSecret: "new-secret",
		Started: time.Now().Format(time.RFC3339)}
	b, err := json.Marshal(peer)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, LockName), b, 0o600); err != nil {
		t.Fatal(err)
	}

	// 旧实例现在才走到 Release：锁已易主，必须只放手、不得删文件。
	old.Release()
	if _, err := os.Stat(filepath.Join(dir, LockName)); err != nil {
		t.Fatal("旧实例 Release 删掉了新实例的锁（交接竞态复活）：下个双击将绕过唤醒直接撞 bind")
	}

	// 对照组：锁主本人（把 PID 改回本进程）Release 照常删文件。
	peer.PID = os.Getpid()
	b, _ = json.Marshal(peer)
	if err := os.WriteFile(filepath.Join(dir, LockName), b, 0o600); err != nil {
		t.Fatal(err)
	}
	old.held = true // 模拟「当前持有者」视角再放手
	old.Release()
	if _, err := os.Stat(filepath.Join(dir, LockName)); !os.IsNotExist(err) {
		t.Fatal("锁主本人 Release 后锁文件应被删除")
	}
}

func TestEnsureDirAndExePath(t *testing.T) {
	d := filepath.Join(t.TempDir(), "a", "b")
	if err := EnsureDir(d); err != nil {
		t.Fatal(err)
	}
	if st, err := os.Stat(d); err != nil || !st.IsDir() {
		t.Fatalf("目录应被创建: %v", err)
	}
	if p := ExePath(); p == "" {
		t.Fatal("ExePath 不应为空（测试进程也有可执行文件）")
	}
}
