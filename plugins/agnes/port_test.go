//go:build agnes

package agnes

import (
	"errors"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"agnesproxy/internal/config"
)

// port 桥回归锁（0.2.54 现场）：
//
// 壳经 WireShell 注入的 portHook 只存不读，runtime 自己的 rt.port 只读不写——
// 两头断开，/status 恒报 port=0，urlFor 拼出 http://127.0.0.1:0/?t=… 死链：
// 二次双击 exe 唤醒打不开面板、「复制登录链接」复制到死链，用户体感就是
// 「agnes 没在运行」。这条测试锁住 currentPort 的两个读口（/status 的 PortOf
// 与 wake 的 urlFor）都必须拿到壳回填的真值。
func TestPortBridgeCarriesShellBindValue(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGNES_PROXY_DATA", dir)
	t.Setenv("AGNES_API_KEY", "")

	if err := config.Save(dir, config.Default()); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(nil, dir, "test")
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	// 壳 bind 后 Store 进它持有的原子值（WireShell 装的就是这个指针）。
	var shellPort atomic.Int32
	shellPort.Store(8787)
	portHook = &shellPort
	t.Cleanup(func() { portHook = nil })

	if got := rt.currentPort(); got != 8787 {
		t.Fatalf("currentPort 应读壳回填的端口 8787，实际 %d", got)
	}
	// /status 的 PortOf 走同一读口：装配发生在 bind 之前，必须是请求期回调
	// 而不是装配期快照。直接打真实 /status 验证 JSON 里的 port 字段
	//（Host 用环回，admin 的 DNS rebinding 守卫只放行环回）。
	req := httptest.NewRequest("GET", "http://127.0.0.1:8787/status", nil)
	rr := httptest.NewRecorder()
	rt.adm.ServeHTTP(rr, req)
	if !strings.Contains(rr.Body.String(), `"port":8787`) {
		t.Fatalf("/status 应回显 port=8787，实际 %s", rr.Body.String())
	}
	// 壳没注入（单测/源码直跑）时兜底 rt.port，不得 panic。
	portHook = nil
	rt.port.Store(1234)
	if got := rt.currentPort(); got != 1234 {
		t.Fatalf("未注入 portHook 应回退 rt.port=1234，实际 %d", got)
	}
}

// 端口设置入口（v1.64）：面板 → 插件 → 壳落盘 → 插件 config 同步。
// 钉住两件事：壳钩子收到的就是用户输入；插件 config 也同步到同值（否则
// 面板导出配置与实际生效端口对不上）。壳拒收时插件不得留半套修改。
func TestSetPortSyncsShellAndPluginConfig(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("AGNES_PROXY_DATA", dir)
	t.Setenv("AGNES_API_KEY", "")
	if err := config.Save(dir, config.Default()); err != nil {
		t.Fatal(err)
	}
	rt, err := newRuntime(nil, dir, "test")
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	got := 0
	setPortHook = func(p int) error { got = p; return nil }
	t.Cleanup(func() { setPortHook = nil })

	if err := rt.setPort(9123); err != nil {
		t.Fatalf("setPort: %v", err)
	}
	if got != 9123 {
		t.Fatalf("壳钩子应收到 9123，实际 %d", got)
	}
	if disk, _ := config.Load(dir); disk.Port != 9123 {
		t.Fatalf("插件 config 应同步 port=9123，实际 %d", disk.Port)
	}

	// 壳拒收（端口被占 / --port 优先）：插件内存与磁盘都保持原值。
	setPortHook = func(int) error { return errors.New("端口 9124 不可用") }
	if err := rt.setPort(9124); err == nil {
		t.Fatal("壳拒收时 setPort 必须报错")
	}
	if rt.cfg.Port != 9123 {
		t.Fatalf("拒收后内存 port 不得变化，实际 %d", rt.cfg.Port)
	}

	// 越界在插件侧挡掉，不打扰壳；无壳钩子（纯壳/单测）报错而非假装成功。
	if err := rt.setPort(70000); err == nil {
		t.Fatal("越界端口必须拒收")
	}
	setPortHook = nil
	if err := rt.setPort(9000); err == nil {
		t.Fatal("无壳钩子时必须报错")
	}
}
