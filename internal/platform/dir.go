// Package platform 装「只有宿主系统才知道」的事：数据目录、日志文件、单实例锁、
// 开机自启、控制台附加。这些东西在别的包里一律通过接口/函数注入，
// 好让 keys/pool/proxy/admin 那几层能在任意机器上跑测试（NFR-3.1 体验）。
//
// 本包按 NFR-3.1（v1.6.5）**不计入覆盖率红线**：Win32 调用要么需要真机桌面会话，
// 要么是常量字符串拼接，硬凑数字只会写出「测试自己」的假测试。
// 它靠结构断言（见 platform_test.go）+ `--selftest` 覆盖。
package platform

import (
	"os"
	"path/filepath"
	"strings"
)

// AppName 是数据目录名、自启项名、日志文件名共用的标识。
const AppName = "agnes-proxy"

// EnvDataDir 允许测试/用户强制指定数据目录（空则走默认推导）。
const EnvDataDir = "AGNES_PROXY_DATA"

// DataDir 决定状态文件、日志放哪（FR-11.9）。
// 顺序：环境变量 → exe 同目录（便携优先，zip 解压就能跑）→ 用户目录兜底。
//
// 为什么不是「一律 exe 同目录」：用户把 exe 丢进 C:\Program Files 时那里不可写，
// 硬写会导致「双击没反应」——最糟的一类故障（没有控制台可看错误）。
// 为什么不是「一律 %LOCALAPPDATA%」：便携形态是 FR-11 的主要交付方式，
// 数据跟着 exe 走，拷 U 盘也带着冷却状态。
func DataDir(exePath string) string {
	if v := strings.TrimSpace(os.Getenv(EnvDataDir)); v != "" {
		return filepath.Clean(v)
	}
	if exePath != "" {
		d := filepath.Dir(exePath)
		if writable(d) {
			return d
		}
	}
	if base, err := os.UserConfigDir(); err == nil && base != "" {
		return filepath.Join(base, AppName)
	}
	if base, err := os.UserHomeDir(); err == nil && base != "" {
		return filepath.Join(base, "."+AppName)
	}
	return "."
}

// ExeDir 返回 exe 所在目录（取不到就空串，DataDir 会走兜底）。
func ExeDir() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	return filepath.Dir(p)
}

// ExePath 返回 exe 全路径（自启命令要用）。取不到时返回 os.Args[0] 的绝对化结果。
func ExePath() string {
	if p, err := os.Executable(); err == nil && p != "" {
		if abs, err := filepath.Abs(p); err == nil {
			return abs
		}
		return p
	}
	if len(os.Args) > 0 {
		if abs, err := filepath.Abs(os.Args[0]); err == nil {
			return abs
		}
		return os.Args[0]
	}
	return ""
}

// EnsureDir 建目录（0777 会被 umask/ACL 收窄；Windows 上真正生效的是继承 ACL）。
func EnsureDir(dir string) error {
	if dir == "" || dir == "." {
		return nil
	}
	return os.MkdirAll(dir, 0o755)
}

// writable 用「真的写一个文件再删」判断，而不是查权限位：
// NTFS 不实现 Unix 权限位，os.Stat().Mode().Perm() 在 Windows 上永远返回 0666/0777，
// 拿它判断可写性会得出「Program Files 可写」这种致命结论。
func writable(dir string) bool {
	f, err := os.CreateTemp(dir, ".agnes-wtest-*")
	if err != nil {
		return false
	}
	name := f.Name()
	f.Close()
	os.Remove(name)
	return true
}
