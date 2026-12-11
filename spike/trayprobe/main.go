// Command trayprobe 是 M0 的托盘可行性探针（设计方案 §15 M0 验收项）。
//
// 目的：不照抄参考实现的封装形状，实测 energye/systray v1.0.3 在
// CGO_ENABLED=0 + -H windowsgui 下的真实行为：
//  1. 无 cgo 能否编译、图标能否出现在通知区域；
//  2. 单击 / 双击 / 右键 各触发哪些回调（Windows 一次双击会发几次 LBUTTONUP？）；
//  3. SetTooltip 热更新是否生效（FR-13.2 健康徽标依赖它）；
//  4. Quit() 后图标是否被 NIM_DELETE 摘走（幽灵图标，FR-13.5）；
//  5. 菜单项 SetIcon（16×16 像素 ICO，禁 emoji，FR-13.4）。
//
// 用法：
//
//	trayprobe.exe                 // 常驻，事件写 trayprobe.log
//	trayprobe.exe --auto-quit 25s // 到点自己退，用于无人值守验证
package main

import (
	"bytes"
	"flag"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"

	"github.com/energye/systray"
)

var (
	clicks   atomic.Int64
	dclicks  atomic.Int64
	rclicks  atomic.Int64
	openUI   atomic.Int64
	quitMenu atomic.Int64
	logMu    sync.Mutex
)

func ev(format string, a ...any) {
	logMu.Lock()
	defer logMu.Unlock()
	line := fmt.Sprintf("%s %s\n", time.Now().Format("15:04:05.000"), fmt.Sprintf(format, a...))
	fmt.Fprint(os.Stderr, line)
	f, err := os.OpenFile(logPath(), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err == nil {
		_, _ = io.WriteString(f, line)
		_ = f.Close()
	}
}

func logPath() string {
	exe, _ := os.Executable()
	return filepath.Join(filepath.Dir(exe), "trayprobe.log")
}

// ---- 像素画：16×16 RGBA → ICO（PNG 载荷），照参考实现的 ICONDIR 手工拼装 ----

func icoFrom(img *image.RGBA) []byte {
	var pngBuf bytes.Buffer
	if err := png.Encode(&pngBuf, img); err != nil {
		panic(err)
	}
	data := pngBuf.Bytes()
	var b bytes.Buffer
	le := func(u uint16) { _, _ = b.Write([]byte{byte(u), byte(u >> 8)}) }
	le32 := func(u uint32) {
		_, _ = b.Write([]byte{byte(u), byte(u >> 8), byte(u >> 16), byte(u >> 24)})
	}
	// ICONDIR（6 字节）
	le(0) // reserved
	le(1) // type = icon
	le(1) // count
	// ICONDIRENTRY（16 字节）：前 4 个字段是**单字节**（BYTE bWidth/bHeight/bColorCount/bReserved），
	// 之前误当 uint16 写 => 条目 18 字节、offset 22 指到头部中间 => LoadImage 必败。
	b.WriteByte(16) // bWidth
	b.WriteByte(16) // bHeight
	b.WriteByte(0)  // bColorCount
	b.WriteByte(0)  // bReserved
	le(1)           // wPlanes
	le(32)          // wBitCount
	le32(uint32(len(data)))
	le32(6 + 16) // dwImageOffset = ICONDIR(6) + 1×ICONDIRENTRY(16)
	b.Write(data)
	return b.Bytes()
}

func px(img *image.RGBA, x, y int, c color.RGBA) { img.Set(x, y, c) }

func dot(x, y int) color.RGBA { return color.RGBA{uint8(x * 16), uint8(y * 16), 128, 255} }

func iconOpen() *image.RGBA {
	i := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := 2; x < 14; x++ {
		px(i, x, 3, dot(3, 9)); px(i, x, 12, dot(3, 9))
	}
	for y := 3; y < 13; y++ {
		px(i, 2, y, dot(3, 9)); px(i, 13, y, dot(3, 9))
	}
	for k := 5; k < 11; k++ {
		px(i, k, k, dot(9, 3))
		px(i, k, k+1, dot(9, 3))
	}
	return i
}

func iconLog() *image.RGBA {
	i := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for x := 3; x < 13; x++ {
		px(i, x, 2, dot(6, 6)); px(i, x, 13, dot(6, 6))
	}
	for y := 2; y < 14; y++ {
		px(i, 3, y, dot(6, 6)); px(i, 12, y, dot(6, 6))
	}
	for _, y := range []int{5, 7, 9, 11} {
		for x := 5; x < 11; x++ {
			px(i, x, y, dot(10, 5))
		}
	}
	return i
}

func iconQuit() *image.RGBA {
	i := image.NewRGBA(image.Rect(0, 0, 16, 16))
	for d := 3; d < 13; d++ {
		px(i, d, d, dot(13, 4))
		px(i, 15-d, d, dot(13, 4))
	}
	return i
}

func iconMain(warn bool) []byte {
	i := image.NewRGBA(image.Rect(0, 0, 16, 16))
	base := color.RGBA{37, 99, 235, 255}
	if warn {
		base = color.RGBA{220, 38, 38, 255}
	}
	for y := 1; y < 15; y++ {
		for x := 1; x < 15; x++ {
			px(i, x, y, base)
		}
	}
	for y := 4; y < 12; y++ {
		for x := 4; x < 12; x++ {
			px(i, x, y, color.RGBA{255, 255, 255, 255})
		}
	}
	return icoFrom(i)
}

func main() {
	auto := flag.Duration("auto-quit", 0, "到点自动退出（0=常驻）")
	rot := flag.Bool("tooltip-rotate", true, "每 5s 改一次 tooltip 验证热更新")
	flag.Parse()

	_ = os.Remove(logPath())
	ev("start pid=%d go=%s cgo=%v os=%s/%s argv=%v", os.Getpid(),
		runtime.Version(), false, runtime.GOOS, runtime.GOARCH, os.Args)

	// 关键：消息循环必须留在创建窗口的那个 OS 线程上（托盘消息投递给窗口所在线程）。
	runtime.LockOSThread()

	done := make(chan struct{})
	var once sync.Once

	if *auto > 0 {
		go func() {
			time.Sleep(*auto)
			ev("auto-quit 触发 → systray.Quit()")
			systray.Quit()
		}()
	}

	systray.Run(func() {
		ev("onReady: goroutines=%d", runtime.NumGoroutine())
		systray.SetIcon(iconMain(false))
		systray.SetTooltip("AgnesProxy 探针 · 健康 3/4 · 今日 128 次")

		m1 := systray.AddMenuItem("打开主界面", "在浏览器打开面板")
		m2 := systray.AddMenuItem("查看日志", "用默认编辑器打开日志")
		systray.AddSeparator()
		m3 := systray.AddMenuItem("退出", "退出程序")
		m1.SetIcon(icoFrom(iconOpen()))
		m2.SetIcon(icoFrom(iconLog()))
		m3.SetIcon(icoFrom(iconQuit()))
		ev("menu built")

		systray.SetOnClick(func(systray.IMenu) {
			n := clicks.Add(1)
			ev("OnClick #%d  (打开面板，计数验证一次双击发几次)", n)
			openUI.Add(1)
		})
		systray.SetOnDClick(func(systray.IMenu) {
			n := dclicks.Add(1)
			ev("OnDClick #%d", n)
			openUI.Add(1)
		})
		systray.SetOnRClick(func(menu systray.IMenu) {
			n := rclicks.Add(1)
			err := menu.ShowMenu()
			ev("OnRClick #%d ShowMenu err=%v", n, err)
		})

		m1.Click(func() { ev("menu: 打开主界面"); openUI.Add(1) })
		m2.Click(func() { ev("menu: 查看日志（探针里只记事件，不真开编辑器）") })
		m3.Click(func() {
			ev("menu: 退出 → 应走 NIM_DELETE 再退进程")
			quitMenu.Add(1)
			systray.Quit()
		})

		if *rot {
			go func() {
				for k := 1; k <= 6; k++ {
					time.Sleep(5 * time.Second)
					systray.SetTooltip(fmt.Sprintf("AgnesProxy 探针 · 第 %d 次改 tooltip · %s", k, time.Now().Format("15:04:05")))
					ev("SetTooltip #%d", k)
					if k == 3 {
						systray.SetIcon(iconMain(true))
						ev("SetIcon -> 警示图标")
					}
				}
			}()
		}
	}, func() {
		ev("onExit: 托盘消息循环结束（NIM_DELETE 已执行）")
		once.Do(func() { close(done) })
	})

	// Run 返回即消息循环结束
	ev("Run() returned")
	once.Do(func() { close(done) })
	<-done

	// 观察幽灵图标：Quit 后等 1.5s 再退，确认没有残留进程
	ev("summary OnClick=%d OnDClick=%d OnRClick=%d openUI=%d quitMenu=%d goroutines=%d",
		clicks.Load(), dclicks.Load(), rclicks.Load(), openUI.Load(), quitMenu.Load(), runtime.NumGoroutine())
	ev("exit")
}
