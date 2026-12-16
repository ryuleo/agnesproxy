//go:build agnes

package agnes

import (
	"net/http/httptest"
	"testing"
	"time"
)

// POST /shutdown 必须真的把停机指令送到壳（0.2.88 回归锁）。
//
// 现场（2026-12-16 换包时踩到）：面板「退出服务」返回 200「正在优雅停机」，
// 进程却纹丝不动——shell.go 把钩子存进 requestStopHook，adminDeps 读的却是
// rt.requestStop，而那个字段全仓没有任何赋值。这里从真实路由一路打到钩子，
// 锁住「路由 → adminDeps → 壳钩子」整条链，而不是只测其中一环。
func TestShutdownRouteReachesShellHook(t *testing.T) {
	old := requestStopHook
	t.Cleanup(func() { requestStopHook = old })

	hit := make(chan struct{}, 1)
	requestStopHook = func() { hit <- struct{}{} }

	dir := t.TempDir()
	rt, err := newRuntime(nil, dir, "test")
	if err != nil {
		t.Fatalf("newRuntime: %v", err)
	}

	req := httptest.NewRequest("POST", "http://127.0.0.1:8787/shutdown", nil)
	req.Host = "127.0.0.1:8787"
	req.Header.Set("Origin", "http://127.0.0.1:8787")
	w := httptest.NewRecorder()
	rt.adm.ServeHTTP(w, req)

	if w.Code != 200 {
		t.Fatalf("POST /shutdown 期望 200，实际 %d: %s", w.Code, w.Body.String())
	}
	// handleShutdown 在 goroutine 里等 80ms 再调停机，留足余量。
	select {
	case <-hit:
	case <-time.After(2 * time.Second):
		t.Fatal("POST /shutdown 没把停机请求送到壳（钩子未被调用）")
	}
}
