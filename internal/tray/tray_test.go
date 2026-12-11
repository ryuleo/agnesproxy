package tray

import (
	"strings"
	"sync"
	"testing"
	"time"
)

// 只测纯逻辑部分。Run/Quit 需要真实的 Win32 通知区域，
// 放手工 AC 与 --selftest 去验（M0 已实测过一遍：图标、双击、右键菜单、优雅退出）。

func TestTooltipText(t *testing.T) {
	cases := []struct {
		name string
		h    Health
		want []string // 必须全部出现
		not  []string // 必须都不出现
	}{
		{"正常", Health{Healthy: 3, Total: 4, Today: 42}, []string{"健康 key 3/4", "今日 42 次"}, nil},
		{"全挂", Health{Healthy: 0, Total: 4, Today: 7}, []string{"全部 key 不可用", "0/4", "今日 7 次"}, []string{"健康 key"}},
		{"空池", Health{Healthy: 0, Total: 0}, []string{"未加载到可用 key", "「添加」"}, []string{"健康 key"}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := TooltipText(c.h)
			for _, w := range c.want {
				if !strings.Contains(got, w) {
					t.Errorf("TooltipText(%+v)=%q 应包含 %q", c.h, got, w)
				}
			}
			for _, n := range c.not {
				if strings.Contains(got, n) {
					t.Errorf("TooltipText(%+v)=%q 不应包含 %q", c.h, got, n)
				}
			}
			// tooltip 是 Win32 szTip，过长会被截断，也会把图标区域撑得很难看。
			if len([]rune(got)) > 64 {
				t.Errorf("tooltip 过长（%d runes）：%q", len([]rune(got)), got)
			}
		})
	}
}

func TestAllDown(t *testing.T) {
	if AllDown(Health{Healthy: 1, Total: 1}) {
		t.Error("有健康 key 时不该判全挂")
	}
	for _, h := range []Health{{Healthy: 0, Total: 4}, {Healthy: 0, Total: 0}} {
		if !AllDown(h) {
			t.Errorf("%+v 应判全挂（要换警示图标）", h)
		}
	}
}

func TestMenuSpecIsFixedSet(t *testing.T) {
	spec := MenuSpec()
	if len(spec) != 5 {
		t.Fatalf("菜单必须恰好五项（SRS FR-13 验收），实际 %d 项：%v", len(spec), spec)
	}
	want := []string{MenuOpen, MenuSettings, MenuLogs, MenuRestart, MenuQuit}
	for i := range want {
		if spec[i] != want[i] {
			t.Errorf("第 %d 项应为 %q，实际 %q", i+1, want[i], spec[i])
		}
	}
	// 系统设置是唯一允许「进面板设置」的入口；除此之外不再出现配置类菜单项。
	for _, s := range spec {
		if s == MenuSettings {
			continue
		}
		for _, bad := range []string{"设置", "配置", "端口", "自启", "关于", "日志级别"} {
			if strings.Contains(s, bad) {
				t.Errorf("菜单项 %q 不该出现（配置进面板）", s)
			}
		}
	}
}

func TestMenuSpecHasNoEmoji(t *testing.T) {
	// Win32 菜单走 GDI，emoji 会变成豆腐块：只允许可打印 ASCII 与常用汉字。
	for _, s := range MenuSpec() {
		for _, r := range s {
			if r < 0x20 || (r > 0x7e && r < 0x4e00) {
				t.Errorf("菜单项 %q 含有不适合 GDI 菜单的字符 U+%04X", s, r)
			}
		}
	}
}

func TestDebouncerMergesDoubleClick(t *testing.T) {
	var mu sync.Mutex
	fires := 0
	d := NewDebouncer(40*time.Millisecond, func() {
		mu.Lock()
		fires++
		mu.Unlock()
	})

	// 模拟 M0 实测的一次双击：OnClick、OnDClick、OnClick 在 ~230ms 内到达。
	if d.Trigger() {
		t.Error("第一次点击不该被判定为合并")
	}
	if !d.Trigger() {
		t.Error("第二次点击（窗口内）应判定为合并")
	}
	if !d.Trigger() {
		t.Error("第三次点击（窗口内）应判定为合并")
	}

	time.Sleep(120 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if fires != 1 {
		t.Fatalf("一次双击必须只开一个面板，实际触发 %d 次", fires)
	}
}

func TestDebouncerSeparateClicksFireSeparately(t *testing.T) {
	var mu sync.Mutex
	fires := 0
	d := NewDebouncer(30*time.Millisecond, func() {
		mu.Lock()
		fires++
		mu.Unlock()
	})
	d.Trigger()
	time.Sleep(80 * time.Millisecond)
	d.Trigger()
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if fires != 2 {
		t.Fatalf("两次间隔超过窗口的点击应各触发一次，实际 %d 次", fires)
	}
}

func TestDebouncerWindowRestartsOnEachClick(t *testing.T) {
	var mu sync.Mutex
	fires := 0
	d := NewDebouncer(60*time.Millisecond, func() {
		mu.Lock()
		fires++
		mu.Unlock()
	})
	d.Trigger()
	time.Sleep(40 * time.Millisecond)
	d.Trigger() // 落在窗口内 ⇒ 重新计时
	time.Sleep(40 * time.Millisecond)

	mu.Lock()
	got := fires
	mu.Unlock()
	if got != 0 {
		t.Fatalf("窗口应从最后一次点击重新计时，此时不该触发，实际 %d 次", got)
	}
	time.Sleep(60 * time.Millisecond)
	mu.Lock()
	defer mu.Unlock()
	if fires != 1 {
		t.Fatalf("应恰好触发一次，实际 %d 次", fires)
	}
}

func TestDebouncerCancelSuppressesPendingFire(t *testing.T) {
	var mu sync.Mutex
	fires := 0
	d := NewDebouncer(30*time.Millisecond, func() {
		mu.Lock()
		fires++
		mu.Unlock()
	})
	d.Trigger()
	d.Cancel() // 用户已经在菜单里点了「退出」
	time.Sleep(80 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if fires != 0 {
		t.Fatalf("Cancel 后不该再触发，实际 %d 次", fires)
	}
}

func TestDebouncerDefaultWindowAndNilFire(t *testing.T) {
	d := NewDebouncer(0, nil)
	if d.window != DClickDebounce {
		t.Errorf("window<=0 应回落到 DClickDebounce，实际 %v", d.window)
	}
	d.Trigger() // fire 为 nil 也不能 panic
	d.SetClock(nil)
	time.Sleep(10 * time.Millisecond)
}

func TestQuitWithoutRunIsSafe(t *testing.T) {
	ResetForTest()
	defer ResetForTest()
	// Run 从未执行（托盘不可用的降级路径）：Quit 必须安全返回，不能阻塞也不能 panic。
	if !Quit(20 * time.Millisecond) {
		t.Error("没有活动托盘时 Quit 应立刻返回 true")
	}
}
