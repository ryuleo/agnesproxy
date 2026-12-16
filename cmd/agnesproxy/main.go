// AgnesProxy 入口：双击即用 —— 没有用户级命令行开关。
//
// 端口/监听地址/管理密码/开机自启全部走面板与托盘（v1.68 撤参数）；
// 这里只保留内部装配位：--selftest（发布门禁）、--takeover/--no-open
// （重启子进程）、--autostart（注册表自启命令）。
package main

import (
	"errors"
	"flag"
	"fmt"
	"log"
	"os"
	"path/filepath"

	"agnesproxy/internal/platform"
)

// version 由 build.ps1 用 -ldflags "-X main.version=..." 注入；默认值给源码直跑用。
var version = "0.1.0-dev"

func main() { os.Exit(run(os.Args[1:])) }

func run(args []string) int {
	// 崩溃取证必须赶在任何业务代码之前：启动早期（flag 解析、插件装配、bind）
	// 的 panic 一样会带走进程，而那些恰恰最难复现。装不上不致命——退回
	// 「只有 stderr」的老行为，服务照常起（有崩溃文件更好，起不来最糟）。
	crashPath, _ := platform.InstallCrashOutput(
		filepath.Join(platform.DataDir(platform.ExePath()), "logs"))

	fs := flag.NewFlagSet("agnesproxy", flag.ContinueOnError)
	fs.SetOutput(os.Stderr)
	var (
		opt         options
		selftest    bool
		showVersion bool
		noOpen      bool
	)
	fs.BoolVar(&showVersion, "version", false, "显示版本后退出")
	fs.BoolVar(&selftest, "selftest", false, "自检：起服务→转发一次→写 logs/selftest.json→退出")
	fs.BoolVar(&opt.Autostart, "autostart", false, "由开机自启拉起（不弹面板）")
	fs.BoolVar(&opt.Takeover, "takeover", false, "由「重启服务」拉起：等旧实例退出后接管（内部用）")
	fs.BoolVar(&noOpen, "no-open", false, "启动后不自动打开面板（内部用）")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), "AgnesProxy %s —— Agnes API 本地代理\n\n双击运行即可；配置、密码、端口都在面板/托盘里。\n\n内部参数（一般不用）：\n", version)
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	// 交互式双击（既不是开机自启、也不是内部 --no-open）就顺手把面板打开：
	// 否则用户双击后「什么都没发生」，还得自己到任务栏 ^ 溢出区里找图标
	// （Windows 10 默认把新图标收进溢出区，实测见 FR-13.14）。
	// 自启拉起时不能开面板——开机弹浏览器是最烦人的那种行为。
	if !noOpen && !opt.Autostart {
		opt.Open = true
	}
	if showVersion {
		fmt.Println("agnesproxy " + version)
		return 0
	}
	if selftest {
		return runSelftest(version)
	}

	a, err := newApp(opt, version)
	if err != nil {
		var running *platform.ErrAlreadyRunning
		if errors.As(err, &running) {
			// FR-6.7/13.7：已有实例在跑 ⇒ 唤醒它的浏览器面板，自己退 0。
			// 这是「二次双击 exe」的体验核心：绝不出现第二个进程抢数据目录。
			if u, werr := platform.WakePeer(running.Peer); werr == nil {
				if aerr := platform.OpenURL(u); aerr != nil {
					fmt.Fprintf(os.Stderr, "已在运行（pid=%d），请手动访问 %s\n", running.Peer.PID, u)
				}
			} else {
				fmt.Fprintf(os.Stderr, "检测到已有实例（pid=%d port=%d）但无法唤醒: %v\n",
					running.Peer.PID, running.Peer.Port, werr)
				// 唤醒失败仍不是本进程该做的事：绝不去抢锁，
				// 否则两个进程会同时写 state.json（后写覆盖先写）。
			}
			return 0
		}
		// FR-11.6：bind 失败/数据目录不可用必须致命，且要让人看见
		//（-H windowsgui 下没有控制台，只写 stderr 等于没写）。
		fatal("AgnesProxy 启动失败", err)
		return 1
	}

	if err := a.serve(); err != nil {
		fatal("AgnesProxy 监听失败", err)
		return 1
	}
	// 崩溃文件路径进日常日志：真出意外时用户/我们都能一眼找到堆栈，
	// 不必再去翻数据目录猜文件名。
	if crashPath != "" {
		log.Printf("崩溃输出: %s（未捕获 panic 会写这里）", crashPath)
	}
	if opt.Autostart {
		log.Printf("由开机自启拉起（--autostart），不弹通知")
	} else {
		log.Printf("提示：双击托盘图标可打开面板；右键菜单可查看日志或退出")
	}
	return a.Run()
}

// fatal 把错误同时送到控制台（若有）与弹框，然后返回。
func fatal(title string, err error) {
	// 输出被重定向（脚本、构建门禁、CI）就别弹模态框：没人会点那个 OK，
	// 整个构建会卡在那里。写进管道，调用方一定看得到。
	if platform.StdRedirected() {
		fmt.Fprintf(os.Stderr, "%s: %v\n", title, err)
		return
	}
	if platform.AttachConsole() {
		// 有控制台就写在控制台，不再弹模态框。
		fmt.Fprintf(os.Stderr, "%s: %v\n", title, err)
		return
	}
	platform.ErrorBox(title, err.Error())
}
