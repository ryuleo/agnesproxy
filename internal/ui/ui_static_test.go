package ui

import (
	"io/fs"
	"strings"
	"testing"
	"testing/fstest"
)

// 组 ⑩：面板静态检查（FR-9.11）。
//
// 这个测试的价值全在「负例」那一半：正例（真实资源零问题）只保证当前代码没退化，
// 负例才证明检查器本身还活着——否则规则写错时会永远「通过」。

func panelFS(t *testing.T) fs.FS {
	t.Helper()
	sub, err := fs.Sub(Files(), staticRoot)
	if err != nil {
		t.Fatalf("fs.Sub(static): %v", err)
	}
	return sub
}

func TestStaticCheckEmbeddedIsClean(t *testing.T) {
	if problems := CheckStatic(panelFS(t)); len(problems) > 0 {
		t.Fatalf("内嵌面板资源未通过静态检查：\n  - %s", strings.Join(problems, "\n  - "))
	}
}

// 负例：把每种退化各造一份最小资源对，检查器必须报出来。
func TestStaticCheckDetectsDegradations(t *testing.T) {
	goodHTML := `<!DOCTYPE html><html><body><div id="a"></div></body></html>`
	goodJS := `'use strict';
var ROUTES = { status: '/status', keys: '/keys' };
function el(id) { return null; }
function api(url, opt) { return null; }
function renderA() { el('a'); }
function isMasked(v) { return v.indexOf('****') >= 0; }
function useMask(row) { return isMasked(row.masked); }
`

	cases := []struct {
		name    string
		html    string
		js      string
		wantSub string
	}{
		{"重复顶层函数名", goodHTML, goodJS + "function renderA() {}\n", "顶层声明重名"},
		{"未登记的 fetch 路径", goodHTML, goodJS + "function go(){ return api('/stats'); }\n", "未登记的路由字面量"},
		{"ROUTES 值重复", goodHTML, strings.Replace(goodJS, "keys: '/keys'", "keys: '/status'", 1), "ROUTES 值重复"},
		{"缺少 ROUTES", goodHTML, strings.Replace(goodJS, "var ROUTES = { status: '/status', keys: '/keys' };", "", 1), "找不到 `var ROUTES"},
		{"index.html 缺 id", `<!DOCTYPE html><html><body></body></html>`, goodJS, `缺少 id="a"`},
		{"丢脱敏契约", goodHTML, strings.Replace(goodJS, "'****'", "'WXYZ'", 1), "没有 `****` 记号"},
		{"isMasked 定义了不调用", goodHTML, `'use strict';
var ROUTES = { status: '/status' };
function isMasked(v) { return v.indexOf('****') >= 0; }
`, "没有调用它"},
		{"外部资源", `<html><head><script src="//cdn.example.com/x.js"></script></head><body><div id="a"></div></body></html>`, goodJS, "引用了外部资源"},
		{"禁用 eval", goodHTML, goodJS + "function bad(s){ return eval(s); }\n", "禁止 eval"},
		// v0.2.58 收窄：localStorage 整词禁扫改为「setItem 疑似凭证」组合——
		// 显示偏好（模型隐藏名单）合法，凭证仍禁。两个用例分别锁两面。
		{"禁用 localStorage 写凭证", goodHTML, goodJS + "function bad(t){ localStorage.setItem('auth_token', t); }\n", "疑似写入凭证"},
		{"禁用 localStorage 写凭证2", goodHTML, goodJS + "function bad(){ localStorage.setItem('session', window.token); }\n", "疑似写入凭证"},
		{"禁用 alert", goodHTML, goodJS + "function bad(){ alert('hi'); }\n", "出现 alert()"},
		{"绝对 URL", goodHTML, goodJS + "function bad(){ return fetch('https://api.agnes-ai.cn/v1/chat/completions'); }\n", "绝对 http(s) URL"},
		{"调用未定义的函数", goodHTML, goodJS + "function bad(){ setKeyClass('chat'); }\n", "未定义的函数 setKeyClass"},
	}

	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			problems := CheckStatic(fstest.MapFS{
				"index.html": {Data: []byte(c.html)},
				"app.js":     {Data: []byte(c.js)},
				"style.css":  {Data: []byte("body{}")},
			})
			if len(problems) == 0 {
				t.Fatalf("检查器漏报：%s（这类退化会带进交付）", c.name)
			}
			joined := strings.Join(problems, "\n")
			if !strings.Contains(joined, c.wantSub) {
				t.Fatalf("检查器报错了但没说到点上\nwant substring: %s\ngot:\n%s", c.wantSub, joined)
			}
		})
	}
}

// 字符串里的 `repeat(…)`/`minmax(…)` 是 CSS 值，不是函数调用。
// 不拿真实资源跑一遍的话，这条规则一上就会把构建卡死。
func TestDeclaredCallsIgnoresStringsAndGlobals(t *testing.T) {
	js := `'use strict';
var ROUTES = { status: '/status' };
function el(id) { return document.getElementById(id); }
function api(u) { return fetch(u, { method: 'POST' }); }
function grid() { return 'repeat(auto-fill, minmax(200px, 1fr))'; }
function xf() { return 'translate(2, 3)'; }
function timer() { return setTimeout(function () { el('a'); }, 10); }
function isMasked(v) { return v.indexOf('****') >= 0; }
function useMask(r) { return isMasked(r.masked); }
`
	problems := CheckStatic(fstest.MapFS{
		"index.html": {Data: []byte(`<!DOCTYPE html><html><body><div id="a"></div></body></html>`)},
		"app.js":     {Data: []byte(js)},
		"style.css":  {Data: []byte("body{}")},
	})
	for _, p := range problems {
		if strings.Contains(p, "未定义的函数") {
			t.Fatalf("误报：%s", p)
		}
	}
}

func TestStaticCheckReportsMissingAssets(t *testing.T) {
	problems := CheckStatic(fstest.MapFS{})
	joined := strings.Join(problems, "\n")
	for _, want := range []string{"index.html", "app.js", "style.css"} {
		if !strings.Contains(joined, want) {
			t.Errorf("空资源集应报缺少 %s，实际：\n%s", want, joined)
		}
	}
}

func TestEmbeddedAssetsAndIcons(t *testing.T) {
	if len(Index()) < 200 || !strings.Contains(string(Index()), "<html") {
		t.Errorf("Index() 不像一个页面：%d 字节", len(Index()))
	}
	for _, name := range []string{"index.html", "app.js", "style.css", "icon.png"} {
		b, ok := Static(name)
		if !ok || len(b) == 0 {
			t.Errorf("Static(%q) 取不到内容", name)
		}
	}
	// 越权路径必须拒绝：面板资源名走用户输入（/static/{name}），这是第一道闸。
	for _, bad := range []string{"", "..", "../embed.go", "sub/dir", "a b", ".hidden"} {
		if _, ok := Static(bad); ok {
			t.Errorf("Static(%q) 应该被拒绝", bad)
		}
	}
	for _, ic := range []struct {
		name string
		data []byte
	}{{"tray.ico", Icon()}, {"tray_warn.ico", WarnIcon()}} {
		if len(ic.data) < 1024 {
			t.Fatalf("%s 只有 %d 字节：genicon 产物没提交？", ic.name, len(ic.data))
		}
		if len(ic.data) < 6 || ic.data[0] != 0 || ic.data[1] != 0 || ic.data[2] != 1 || ic.data[3] != 0 {
			t.Errorf("%s 头部不是 ICONDIR（type=1）", ic.name)
		}
	}
}
