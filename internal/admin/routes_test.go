package admin

import (
	"net/http"
	"sort"
	"strings"
	"testing"
)

// 分流表锁死（FR-10.6）：管理面的 exact/prefix 由 route() 注册时自动登记，
// cmd 侧读 Routes() 分流。这张清单一旦变化，要么面板少功能、要么业务请求被吞。
//
// 表驱动断言而不是「测几个代表」：wild-work 的教训是漏注册不报错，
// 只有把清单钉死才能在加/删路由时立刻发现。
func TestRoutesTableIsComplete(t *testing.T) {
	s, _, _ := newTestServer(t)
	exact, prefixes := s.Routes()

	wantExact := []string{
		"/", "/favicon.ico", "/help", "/status", "/stats",
		"/login", "/logout", "/wake", "/shutdown", "/restart",
		"/pending/discard",
		"/logs/tail", "/keys", "/keys/move", "/models", "/feedback", "/feedback/dismiss",
		"/settings", "/settings/export", "/settings/import",
		"/settings/autostart", "/settings/password", "/settings/listen",
		"/settings/port",
		"/settings/poll",
	}
	var got []string
	for p := range exact {
		got = append(got, p)
	}
	sort.Strings(got)
	sort.Strings(wantExact) // 比的是集合，不是书写顺序
	if strings.Join(got, " ") != strings.Join(wantExact, " ") {
		t.Fatalf("exact 表变了\n got: %v\nwant: %v", got, wantExact)
	}

	// 带 {id} 的注册成父前缀
	for _, p := range []string{"/static/", "/keys/", "/revive/", "/cooldown/", "/reveal/"} {
		found := false
		for _, q := range prefixes {
			if q == p {
				found = true
			}
		}
		if !found {
			t.Fatalf("prefix 缺 %q，实有 %v", p, prefixes)
		}
	}
	// "/" 绝不能进前缀表：那会把所有转发请求吞进管理面
	for _, q := range prefixes {
		if q == "/" {
			t.Fatalf("prefix 含 \"/\" —— catch-all 会被吞掉")
		}
	}
}

// 注册即登记：任何 mux 上挂过的路径，Routes() 必须认得。
// （route() 是唯一注册入口，这条断言防的是有人绕过它直接调 s.mux.HandleFunc）
func TestEveryRegisteredRouteIsAdvertised(t *testing.T) {
	s, _, _ := newTestServer(t)
	s.route("GET /zzz-probe", func(w http.ResponseWriter, r *http.Request) {})
	exact, prefixes := s.Routes()
	if !exact["/zzz-probe"] {
		t.Fatalf("/zzz-probe 注册了但没进分流表")
	}
	_ = prefixes
}

// 业务路径不该被抢走（这是上一条的真正目的）。
func TestRoutesDoNotSwallowUpstreamPaths(t *testing.T) {
	s, _, _ := newTestServer(t)
	exact, prefixes := s.Routes()
	for _, p := range []string{"/v1/chat/completions", "/v1/models", "/v1/images/generations",
		"/v1/videos", "/agnesapi", "/v1/embeddings"} {
		if exact[p] {
			t.Fatalf("%s 被管理面占了，转发会失效", p)
		}
		for _, q := range prefixes {
			if strings.HasPrefix(p, q) {
				t.Fatalf("%s 命中前缀 %s，转发会失效", p, q)
			}
		}
	}
}
