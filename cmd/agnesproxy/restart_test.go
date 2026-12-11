package main

import (
	"strings"
	"testing"
)

// 重启子进程的参数已固定为「接管 + 不开面板」：端口/监听/密码全部由子进程
// 读 config.json，重启不再复述配置，也不再带 --autostart（重启不是自启）。
func TestRestartArgsIsMinimal(t *testing.T) {
	got := strings.Join(restartArgs(), " ")
	if got != "--takeover --no-open" {
		t.Fatalf("重启参数应恰为 --takeover --no-open，实际 %q", got)
	}
	for _, bad := range []string{"--port", "--listen", "--autostart", "--notray"} {
		if hasExact(restartArgs(), bad) {
			t.Errorf("重启参数不该含 %q（实得 %q）", bad, got)
		}
	}
}

// hasExact 区分「--no-open」与「--open」：前者含后者作子串。
func hasExact(args []string, flag string) bool {
	for _, a := range args {
		if a == flag {
			return true
		}
	}
	return false
}
