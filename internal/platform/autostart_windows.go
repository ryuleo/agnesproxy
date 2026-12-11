//go:build windows

package platform

import (
	"errors"
	"strings"

	"golang.org/x/sys/windows/registry"
)

// AutostartName 是 HKCU\...\Run 下的值名（FR-11.12）。
const AutostartName = "AgnesProxy"

const runKey = `Software\Microsoft\Windows\CurrentVersion\Run`

// AutostartCommand 是写进注册表的命令行（FR-11.12 要求带 --autostart 以便不弹通知）。
func AutostartCommand(exe string) string {
	return `"` + exe + `" --autostart`
}

// AutostartEnabled 报告自启项是否指向「当前这份 exe」。
//
// 为什么要比对路径而不是「存在即真」：用户换目录/换版本后旧项还指着旧路径，
// 显示「已开启」却根本不会启动新版本——那是最坑人的状态。
func AutostartEnabled() (bool, error) {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.QUERY_VALUE)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	defer k.Close()
	v, _, err := k.GetStringValue(AutostartName)
	if err != nil {
		if errors.Is(err, registry.ErrNotExist) {
			return false, nil
		}
		return false, err
	}
	want := ExePath()
	if want == "" {
		return strings.TrimSpace(v) != "", nil
	}
	return strings.Contains(v, want), nil
}

// SetAutostart 开/关开机自启（写 HKCU，不需要管理员权限；FR-11.12）。
func SetAutostart(on bool) error {
	k, err := registry.OpenKey(registry.CURRENT_USER, runKey, registry.SET_VALUE|registry.QUERY_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if !on {
		if err := k.DeleteValue(AutostartName); err != nil && !errors.Is(err, registry.ErrNotExist) {
			return err
		}
		return nil
	}
	exe := ExePath()
	if exe == "" {
		return errors.New("取不到自身路径，无法写自启项")
	}
	return k.SetStringValue(AutostartName, AutostartCommand(exe))
}
