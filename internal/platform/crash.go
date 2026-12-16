package platform

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime/debug"
	"sort"
	"strings"
	"time"
)

const (
	// crashPrefix 与日常日志（agnes-proxy-<日期>.log）刻意分开命名：
	// 面板「查看日志」与 DailyWriter 的清理都只认 agnes-proxy-*，互不干扰，
	// 崩溃文件也不会被当成日常日志吐给用户。
	crashPrefix = "crash-"
	// crashKeep 是崩溃文件的保留个数：一次事故一个文件（几 KB），
	// 留最近 20 个足够回溯，也不让数据目录无限长。
	crashKeep = 20
)

// InstallCrashOutput 把 Go runtime 的致命输出（未捕获 panic / fatal error，
// 如 concurrent map write、out of memory、栈溢出）追加写进
// <logDir>/crash-<时间>-p<pid>.log，并返回该文件路径。
//
// 为什么必须有：发布版是 `-H windowsgui` 构建，没有控制台、stderr 是无效句柄，
// panic 原文等于直接丢进黑洞——2026-12-15 那次「日志断在半路、系统侧无任何
// 记录」只能靠猜，就是因为缺这一份。
//
// 与 stderr 的关系（runtime/debug 的语义）：这是**额外多写一份**，不是替代。
// 有控制台时（--selftest / CI / 命令行）崩栈照旧出现在 stderr，行为不变。
// 注意一处不对称：`fatal error: xxx` 的那一行抬头由 runtime 只写 stderr，
// 崩溃文件里拿到的是完整堆栈（含 maps.fatal / panic.go 等定位帧），够判因。
//
// 句柄：SetCrashOutput 内部会 dup fd，所以这里返回前就 Close 掉原句柄——
// os.File 带终结器，留着依赖它保活反而会被 GC 提前关掉。
//
// 失败不致命：装不上就退回「只有 stderr」的老行为，服务照常起。
func InstallCrashOutput(logDir string) (string, error) {
	if err := EnsureDir(logDir); err != nil {
		return "", err
	}
	// 先清理再建本次的文件：清理里的「删空文件」判据不能落到新文件头上。
	purgeCrash(logDir, crashKeep)

	name := fmt.Sprintf("%s%s-p%d.log", crashPrefix, time.Now().Format("20060102-150405"), os.Getpid())
	path := filepath.Join(logDir, name)
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return "", err
	}
	defer f.Close()
	if err := debug.SetCrashOutput(f, debug.CrashOptions{}); err != nil {
		return "", err
	}
	return path, nil
}

// purgeCrash 清理崩溃文件：超过 keep 个的按时间删最旧；空文件也删——
// 空就意味着那次运行正常退出（崩溃一定会往里写堆栈），留着只是噪声。
func purgeCrash(logDir string, keep int) {
	ents, err := os.ReadDir(logDir)
	if err != nil {
		return
	}
	names := make([]string, 0, len(ents))
	for _, e := range ents {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, crashPrefix) || !strings.HasSuffix(n, ".log") {
			continue
		}
		// 空文件 = 上次运行没崩过：直接删，别让每个正常启动都留一个空壳。
		if info, err := e.Info(); err == nil && info.Size() == 0 {
			os.Remove(filepath.Join(logDir, n))
			continue
		}
		names = append(names, n)
	}
	if len(names) <= keep {
		return
	}
	// crash-<20060102-150405>-p<pid>.log ⇒ 字典序即时间序，不必看 mtime
	//（拷来拷去 mtime 会变，文件名才是事实）。
	sort.Strings(names)
	for _, n := range names[:len(names)-keep] {
		os.Remove(filepath.Join(logDir, n))
	}
}
