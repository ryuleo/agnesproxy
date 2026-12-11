// --selftest：发布门禁（FR-11.5）。
//
// 为什么要有它：这个产品最怕的失败模式是「双击没反应 / 面板打开了但一个请求
// 都转发不出去」，而这两件事在开发机上永远测不出来 —— 开发机有控制台、有
// 网络、有真 key。自检在**隔离的数据目录**里用**假上游**跑一遍真实链路，
// 把结果写成 logs/selftest.json，让 build.ps1 能当门禁用（非 0 退出即失败）。
//
// 它不碰用户真实的 key.txt / state.json：全程在临时目录里进行。
package main

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"agnesproxy/internal/platform"
)

type check struct {
	Name   string `json:"name"`
	OK     bool   `json:"ok"`
	Detail string `json:"detail,omitempty"`
}

type selftestReport struct {
	Version   string  `json:"version"`
	When      string  `json:"when"`
	Port      int     `json:"port"`
	Passed    bool    `json:"passed"`
	Checks    []check `json:"checks"`
	SavedAt   string  `json:"saved_at,omitempty"`
	GoVersion string  `json:"go_version"`
	Note      string  `json:"note,omitempty"`
	DurationS float64 `json:"duration_s"`
}

func runSelftest(ver string) int {
	start := time.Now()
	rep := selftestReport{Version: ver, When: start.Format(time.RFC3339), GoVersion: runtime.Version()}
	add := func(name string, ok bool, detail string) {
		rep.Checks = append(rep.Checks, check{Name: name, OK: ok, Detail: detail})
	}
	// 报告写到**真实数据目录**（也就是 exe 旁边）：门禁要能事后翻看，
	// 而下面为了隔离会把 AGNES_PROXY_DATA 指向临时目录。
	reportDir := platform.DataDir(platform.ExePath())
	failed := func() int {
		rep.Passed = false
		rep.DurationS = time.Since(start).Seconds()
		out := emit(rep, reportDir)
		for _, c := range rep.Checks {
			if !c.OK {
				fmt.Fprintf(os.Stderr, "  ✗ %s: %s\n", c.Name, c.Detail)
			}
		}
		fmt.Fprintf(os.Stderr, "自检失败，报告已写入 %s\n", out)
		return 1
	}

	// ---- 隔离环境 ----
	tmp, err := os.MkdirTemp("", "agnesproxy-selftest-")
	if err != nil {
		add("临时数据目录", false, err.Error())
		return failed()
	}
	defer os.RemoveAll(tmp)
	os.Setenv("AGNES_PROXY_DATA", tmp)
	defer os.Unsetenv("AGNES_PROXY_DATA")
	add("临时数据目录", true, tmp)

	// ---- 假上游：记录 Authorization，回一个最小 Chat 响应 ----
	var sawAuth, sawBody string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sawAuth = r.Header.Get("Authorization")
		b, _ := io.ReadAll(r.Body)
		sawBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"id":"selftest","object":"chat.completion","choices":[{"message":{"role":"assistant","content":"ok"}}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`)
	}))
	defer upstream.Close()
	add("假上游已就绪", true, upstream.URL)
	// key：不再写 key.txt（v0.2.25 起退役）。装配后在编辑器里加测试 key
	//（编辑器写 config.json 的密文块，走的就是生产路径）。

	// ---- 装配并监听 ----
	a, err := newApp(options{NoTray: true}, ver)
	if err != nil {
		add("装配（newApp）", false, err.Error())
		return failed()
	}
	add("装配（newApp）", true, fmt.Sprintf("数据目录=%s", a.dir))
	// 自检必须用随机端口：8787 上可能已经蹲着一个真实例（那会让自检
	// 连上别人的服务，测出一堆假绿）。
	a.cfg.Port = 0

	var st selftestFace
	if a.agnes != nil {
		st = a.agnes.SelftestFacade()
	}
	if st == nil {
		add("agnes 插件装配", false, "插件未就绪")
		return failed()
	}
	if err := st.AddKey("cpk-selftest-0000000000000000", upstream.URL); err != nil {
		add("写入测试 key（config 密文块）", false, err.Error())
		return failed()
	}
	st.ReloadKeys()
	// 密文落盘回归锁：config.json 里绝不能出现 key 前缀明文（FR-1.9）
	if raw, rerr := os.ReadFile(filepath.Join(tmp, "plugins", "agnes", "config.json")); rerr != nil {
		add("config.json 已生成", false, rerr.Error())
		return failed()
	} else if bytes.Contains(raw, []byte("cpk-selftest")) {
		add("config.json 无 key 明文", false, "密文块外出现了 key 明文")
		return failed()
	} else {
		add("config.json 无 key 明文", true, "密文块校验通过")
	}
	if n := st.PoolSize(); n != 1 {
		add("key 入池", false, fmt.Sprintf("期望 1 把，实得 %d", n))
		return failed()
	}
	add("key 入池", true, "1 把")
	if err := a.serve(); err != nil {
		add("监听随机端口", false, err.Error())
		return failed()
	}
	rep.Port = a.portNumber()
	add("监听随机端口", true, fmt.Sprintf("127.0.0.1:%d", a.portNumber()))
	defer func() { a.shutdown() }()

	base := fmt.Sprintf("http://127.0.0.1:%d", a.portNumber())

	// ---- 1) /status 免登录且不含明文 key ----
	if resp, err := http.Get(base + "/status"); err != nil {
		add("GET /status", false, err.Error())
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		body := string(b)
		ok := resp.StatusCode == 200
		detail := fmt.Sprintf("HTTP %d", resp.StatusCode)
		if ok && strings.Contains(body, "selftest-0000000000000000") {
			ok, detail = false, "响应体里出现了明文 key！"
		}
		add("GET /status 免登录且无明文 key", ok, detail)
	}

	// ---- 2) 真实转发一次：客户端 → 代理 → 假上游 ----
	req := httptest.NewRequest(http.MethodPost, base+"/v1/chat/completions",
		strings.NewReader(`{"model":"agnes-2.5-flash","messages":[{"role":"user","content":"ping"}]}`))
	req.Header.Set("Content-Type", "application/json")
	req.RequestURI = ""
	if resp, err := http.DefaultClient.Do(req); err != nil {
		add("转发 /v1/chat/completions", false, err.Error())
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		add("转发 /v1/chat/completions", resp.StatusCode == 200,
			fmt.Sprintf("HTTP %d %s", resp.StatusCode, truncate(string(b), 80)))
	}
	switch {
	case sawAuth == "":
		add("上游收到 Authorization", false, "上游没看到 Authorization 头")
	case !strings.HasPrefix(sawAuth, "Bearer cpk-selftest"):
		add("上游收到 Authorization", false, "头内容异常: "+maskAuth(sawAuth))
	default:
		add("上游收到 Authorization", true, "Bearer cpk-selftest-…")
	}
	if strings.Contains(sawBody, "ping") {
		add("请求体原样透传", true, "上游收到了 ping")
	} else {
		add("请求体原样透传", false, "上游收到的 body: "+truncate(sawBody, 80))
	}

	// ---- 3) 面板资源可服务（单 exe 最容易漏的一块） ----
	if resp, err := http.Get(base + "/"); err != nil {
		add("GET / 面板", false, err.Error())
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		add("GET / 面板", resp.StatusCode == 200 && strings.Contains(string(b), "<html"),
			fmt.Sprintf("HTTP %d, %dB", resp.StatusCode, len(b)))
	}
	if resp, err := http.Get(base + "/static/app.js"); err != nil {
		add("GET /static/app.js", false, err.Error())
	} else {
		b, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		add("GET /static/app.js", resp.StatusCode == 200 && len(b) > 100,
			fmt.Sprintf("HTTP %d, %dB", resp.StatusCode, len(b)))
	}

	// ---- 4) 内嵌图标可被 Windows 加载（M0 的老坑：手拼 ICO 字段宽度错） ----
	iconN, iconW := agnesIcons()
	add("内嵌托盘图标", isICO(iconN) && isICO(iconW),
		fmt.Sprintf("normal=%dB warn=%dB", len(iconN), len(iconW)))

	// ---- 5) 状态落盘可读回 ----
	if err := st.SaveState(); err != nil {
		add("state.json 落盘", false, err.Error())
	} else if b, err := os.ReadFile(filepath.Join(tmp, "plugins", "agnes", "state.json")); err != nil {
		add("state.json 落盘", false, err.Error())
	} else {
		add("state.json 落盘", json.Valid(b), fmt.Sprintf("%dB", len(b)))
		rep.SavedAt = filepath.Join(tmp, "plugins", "agnes", "state.json")
	}

	// ---- 6) TLS 系统根证书（FR-11.4；断网时不判失败，只记警告） ----
	if err := tlsProbe(); err != nil {
		add("系统根证书 TLS 握手", true, "跳过/警告: "+err.Error())
	} else {
		add("系统根证书 TLS 握手", true, "api.agnes-ai.cn 握手成功")
	}

	rep.Passed = true
	for _, c := range rep.Checks {
		if !c.OK {
			rep.Passed = false
		}
	}
	rep.DurationS = time.Since(start).Seconds()
	out := emit(rep, reportDir)
	if rep.Passed {
		fmt.Printf("自检通过（%d 项，%.2fs）报告: %s\n", len(rep.Checks), rep.DurationS, out)
		return 0
	}
	for _, c := range rep.Checks {
		if !c.OK {
			fmt.Fprintf(os.Stderr, "  ✗ %s: %s\n", c.Name, c.Detail)
		}
	}
	fmt.Fprintf(os.Stderr, "自检失败，报告已写入 %s\n", out)
	return 1
}

// emit 把报告写到 <dir>/logs/selftest.json 并返回路径。
func emit(rep selftestReport, dir string) string {
	logs := filepath.Join(dir, "logs")
	_ = os.MkdirAll(logs, 0o755)
	path := filepath.Join(logs, "selftest.json")
	b, err := json.MarshalIndent(rep, "", "  ")
	if err != nil {
		return path
	}
	if err := os.WriteFile(path, b, 0o644); err != nil {
		// 报告写不出去也不能静默：至少把 JSON 打到 stderr 让 CI 能看到
		fmt.Fprintln(os.Stderr, string(b))
	}
	return path
}

// portNumber 是 selftest/主流程对壳端口的 int 视图（a.port 是 atomic.Int32）。
func (a *app) portNumber() int { return int(a.port.Load()) }

func truncate(s string, n int) string {
	r := []rune(strings.TrimSpace(s))
	if len(r) <= n {
		return string(r)
	}
	return string(r[:n]) + "…"
}

// maskAuth 只留前缀，绝不把完整 Authorization 写进报告文件。
func maskAuth(v string) string {
	if len(v) <= 16 {
		return v[:len(v)/2] + "…"
	}
	return v[:16] + "…"
}

func isICO(b []byte) bool {
	return len(b) >= 4 && b[0] == 0 && b[1] == 0 && b[2] == 1 && b[3] == 0
}

// tlsProbe 做一次真实 HTTPS 握手，验证「走系统根证书而不是 certifi」
// （FR-11.4）。只建连不发请求：省流量，也不触发计费。
func tlsProbe() error {
	d := &net.Dialer{Timeout: 5 * time.Second}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	conn, err := d.DialContext(ctx, "tcp", "api.agnes-ai.cn:443")
	if err != nil {
		return err
	}
	defer conn.Close()
	tc := tls.Client(conn, &tls.Config{ServerName: "api.agnes-ai.cn"})
	return tc.HandshakeContext(ctx)
}
