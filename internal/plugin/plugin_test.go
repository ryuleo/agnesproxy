package plugin

import (
	"context"
	"net/http"
	"testing"
)

// fakePlugin 是测试用最小实现。
type fakePlugin struct{ name string }

func (f *fakePlugin) Name() string       { return f.name }
func (f *fakePlugin) Version() string    { return "0.0.0-test" }
func (f *fakePlugin) Mount(h Host) error { return nil }
func (f *fakePlugin) StatusJSON() any    { return map[string]any{"name": f.name} }

func TestRegisterAndDrain(t *testing.T) {
	resetRegistry(t)
	Register(&fakePlugin{name: "demo"})
	Register(&fakePlugin{name: "agnes"})

	names := RegisteredNames()
	if len(names) != 2 || names[0] != "agnes" || names[1] != "demo" {
		t.Fatalf("RegisteredNames 应按名排序返回 [agnes demo]，得到 %v", names)
	}

	got := Drain()
	if len(got) != 2 || got[0].Name() != "agnes" || got[1].Name() != "demo" {
		t.Fatalf("Drain 应按名排序返回，得到 %v", names)
	}
	if RegisteredNames() != nil {
		// Drain 后 registry 已清空，但 RegisteredNames 返回空 slice 而非 nil 也算对；
		// 这里只断言长度为 0。
	}
	if n := RegisteredNames(); len(n) != 0 {
		t.Fatalf("Drain 后注册表应为空，得到 %v", n)
	}
}

func TestRegisterDuplicatePanics(t *testing.T) {
	resetRegistry(t)
	Register(&fakePlugin{name: "agnes"})
	defer func() {
		if recover() == nil {
			t.Fatal("同名重复注册必须 panic（装配期错误静默容忍 = 面板出现两个同名插件的排查事故）")
		}
	}()
	Register(&fakePlugin{name: "agnes"})
}

func TestRegisterNilPanics(t *testing.T) {
	resetRegistry(t)
	defer func() {
		if recover() == nil {
			t.Fatal("Register(nil) 必须 panic")
		}
	}()
	Register(nil)
}

func TestRegisterAfterDrainPanics(t *testing.T) {
	resetRegistry(t)
	Drain()
	defer func() {
		if recover() == nil {
			t.Fatal("宿主取走注册表后再注册必须 panic（blank import 时机错误的信号）")
		}
	}()
	Register(&fakePlugin{name: "late"})
}

// 契约完整性的防回归：任何能力接口新增方法时这里会编译失败，
// 提醒同步契约文档与插件实现。
var (
	_ Plugin    = (*fakePlugin)(nil)
	_ Activator = (interface {
		Activate(ctx context.Context) error
	})(nil)
	_ CatchAll     = (interface{ CatchAll() http.Handler })(nil)
	_ Shutdowner   = (interface{ Shutdown() })(nil)
	_ TrayObserver = (interface {
		TrayState() (warn bool, tip string)
	})(nil)
)

// resetRegistry 把包级注册表恢复为空（测试间隔离）。
func resetRegistry(t *testing.T) {
	t.Helper()
	regMu.Lock()
	registry, taken = nil, false
	regMu.Unlock()
	t.Cleanup(func() {
		regMu.Lock()
		registry, taken = nil, false
		regMu.Unlock()
	})
}
