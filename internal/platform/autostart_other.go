//go:build !windows

package platform

import "errors"

// AutostartName 在非 Windows 上只是个占位（本产品交付形态是 Windows 单 exe）。
const AutostartName = "AgnesProxy"

// ErrNoAutostart 表示当前平台不支持开机自启。
var ErrNoAutostart = errors.New("本平台不支持开机自启（交付形态为 Windows）")

// AutostartEnabled 在非 Windows 上一律 false。
func AutostartEnabled() (bool, error) { return false, nil }

// SetAutostart 在非 Windows 上一律报错，避免面板显示「设置成功」却在骗人。
func SetAutostart(bool) error { return ErrNoAutostart }
