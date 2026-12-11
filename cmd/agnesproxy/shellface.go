// shellface.go：壳与「agnes 插件」之间的间接层（无 build tag，永远编译）。
//
// 壳绝不直接 import plugins/agnes——那会让纯壳构建编不过。
// 壳只认这个最小接口；"agnes" tag 打上时 bindAgnesPlugin() 被绑定文件
// （plugins_agnes_impl.go）覆盖为真实现，不打 tag 时是 no-op 桩
// （此时壳照常服务：托盘在、HTTP 在、面板/转发缺席，catch-all 404）。
package main

import (
	"sync/atomic"
	"time"
)

// agnesFace 是壳视角的 agnes 插件能力面。
type agnesFace interface {
	// HealthData 托盘 tooltip 数据源（healthy, total, today）。
	HealthData() (int, int, int)
	// IssueToken 签发面板登录令牌（oneShot = 兑换一次即焚）。
	IssueToken(oneShot bool) (string, time.Duration)
	// RunPersistLoop 落盘循环（壳 serve 后启动）。
	RunPersistLoop()
	// Shutdown 插件收尾（FR-13.5 顺序里的落盘点；宿主 hst.Shutdown 已覆盖，
	// 这里是壳侧直连兜底）。
	Shutdown()
	// SelftestFacade 返回自检门面；无插件构建返回 nil。
	SelftestFacade() selftestFace
}

// selftestFace 是 --selftest 需要的最小内部面（生产装配路径的测试后门，
// 语义见 plugins/agnes 的 SelftestFacade）。
type selftestFace interface {
	AddKey(secret, host string) error
	ReloadKeys()
	PoolSize() int
	SaveState() error
}

// shellHooksAll 是传给插件的钩子集（与 plugins/agnes 的 ShellHooks 同构，
// 避免壳 import 插件类型而镜像一份；字段语义见那边注释）。
type shellHooksAll struct {
	InternalSecret func() string
	AutostartOn    func() (bool, error)
	AutostartSet   func(on bool) error
	LocalIP        func() string
	RequestRestart func()
	RequestStop    func()
	LogTail        func(n int) []string
	NotifyHealth   func()
	Port           *atomic.Int32
	SetPort        func(port int) error
}

// bindAgnesPlugin 由 tag 化绑定文件实现：SetVersion + WireShell + MountAll 前注册。
// 无 tag 构建里是 no-op，返回 false（壳据此跳过 agnes 相关步骤）。
var bindAgnesPlugin func(hooks shellHooksAll, version string) agnesFace = nil

// agnesAvailable 报本构建是否含 agnes 插件（selftest 与托盘判断用）。
func agnesAvailable() bool { return bindAgnesPlugin != nil }
