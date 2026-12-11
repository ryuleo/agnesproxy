package main

import (
	"strings"
	"testing"

	"agnesproxy/internal/admin"
)

// 分流表的回归锁（FR-10.6）。
//
// 真 bug 现场：0.2.17 加了 `GET /models` 之后，面板点「模型」拿到的却是
// Cloudflare 403 页 —— 路由注册进了 admin 的 mux，但 cmd 这边的 exact 表是
// **手抄的**，漏了 /models ⇒ 请求被当业务请求转发给上游。
// 现在表由 admin 注册时自动登记，这条测试锁的是「抄表」这个动作永远不再回来。
func TestAdminOwnsCoversModelsRoute(t *testing.T) {
	s := admin.New(admin.Deps{})
	exact, prefixes := s.Routes()
	owns := adminOwns(exact, prefixes)

	for _, p := range []string{"/models", "/keys", "/keys/move", "/status", "/stats",
		"/", "/favicon.ico", "/help", "/restart", "/settings/export",
		"/reveal/abc", "/cooldown/abc", "/static/app.js", "/settings/autostart"} {
		if !owns(p) {
			t.Fatalf("%s 应归管理面，却被转给上游（分流表漏项）", p)
		}
	}
	// 反方向：上游的正常路径绝不能被抢走
	for _, p := range []string{"/v1/chat/completions", "/v1/models", "/v1/images/generations",
		"/v1/videos", "/agnesapi", "/v1/embeddings", "/v1/audio/transcriptions"} {
		if owns(p) {
			t.Fatalf("%s 被管理面抢走了，转发会失效", p)
		}
	}
	// 前缀表里不许出现 "/"（会把 catch-all 全吞掉）
	for _, pre := range prefixes {
		if pre == "/" {
			t.Fatalf(`prefix 含 "/"，catch-all 失效`)
		}
		if !strings.HasSuffix(pre, "/") {
			t.Fatalf("prefix %q 应当以 / 结尾，否则 /keysx 这类路径会被误吞", pre)
		}
	}
}
