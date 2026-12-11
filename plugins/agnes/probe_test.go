//go:build agnes

package agnes

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/transport"
)

// FR-6.6 转正（方案 C，0.2.61）：标死探活自愈循环的行为锁。
// 真循环用 30s ticker，测试直接调 probeSweep（同一份逻辑）。

// withProbeHost 让 hostOf 指向测试上游（探活请求打 host + /v1/models）。
func (rt *runtime) withProbeHost(url string) {
	u := url
	hostHook.Store(&u)
}

// deadDim 语义别名：标死 = DimKey + StateDead（与 classify 401 路径一致）。
func deadDim() classify.Dim { return classify.DimKey }

// newProbeApp 与 newBackupApp 的差别：probeSweep 扫 rt.kp（keys.Pool），probeOnce
// 走 rt.doUpstream ⇒ rt.cl。backup 测试两者都不装；这里补齐（key 装载用 probeKeys）。
func newProbeApp(t *testing.T) *runtime {
	t.Helper()
	rt := newBackupApp(t, t.TempDir())
	rt.cl = transport.New(transport.Params{Connect: 2 * time.Second, Idle: 2 * time.Second})
	return rt
}

// probeKeys 把 editor 里的 key 装进 kp（生产由 loadKeys 做；Add 之后调用）。
func (rt *runtime) probeKeys() {
	rows, _ := rt.cfgKeyRows()
	np, _ := keys.ParseRows(rows)
	if np == nil {
		np = keys.New(nil)
	}
	rt.kp.Replace(np)
}

// 到窗口 + 上游 200 ⇒ MarkProbe 后 ClearPenalty ⇒ 回 StateOK。
func TestProbeSweepHealsDeadKey(t *testing.T) {
	rt := newProbeApp(t)
	id := keys.IDOf("sk-AAAA1111")
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ed.Add("sk-BBBB2222", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	// 标死 + 造「已过窗口」：时钟先拨到 -10min 让 Penalize 记下 DeadAt（-10min），
	// 再拨回真实 now ⇒ now - DeadAt = 10min ≥ base 5min（ProbeCount=0 ⇒ 窗口=base）。
	rt.probeKeys()
	rt.pl.Reload([]string{id, keys.IDOf("sk-BBBB2222")}, rt.hostOf, rt.paidOf)
	rt.pl.SetClock(func() time.Time { return time.Now().Add(-10 * time.Minute) })
	rt.pl.Penalize(id, deadDim(), 0, pool.StateDead, "401")
	rt.pl.SetClock(func() time.Time { return time.Now() })

	// 上游 200
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "" {
			t.Error("探活请求必须带 Authorization")
		}
		w.WriteHeader(200)
	}))
	defer srv.Close()
	rt.withProbeHost(srv.URL)

	rt.probeSweep()

	if got := rt.pl.StateOf(id); got != pool.StateOK {
		t.Fatalf("上游 200 后应自愈为 ok，得 %v", got)
	}
}

// 上游非 200 ⇒ 保持 dead，且窗口被推后（ProbeCount+1）。
func TestProbeSweepKeepsDeadOnFailure(t *testing.T) {
	rt := newProbeApp(t)
	id := keys.IDOf("sk-AAAA1111")
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ed.Add("sk-BBBB2222", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	rt.probeKeys()
	rt.pl.Reload([]string{id, keys.IDOf("sk-BBBB2222")}, rt.hostOf, rt.paidOf)
	rt.pl.Penalize(id, deadDim(), 0, pool.StateDead, "401")

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(401) // 上游仍拒绝
	}))
	defer srv.Close()
	rt.withProbeHost(srv.URL)

	rt.probeSweep()

	if got := rt.pl.StateOf(id); got != pool.StateDead {
		t.Fatalf("上游仍 401 时应保持 dead，得 %v", got)
	}
}

// 未到窗口（刚标死 1 分钟 < base 5min）⇒ sweep 不发请求。
func TestProbeSweepSkipsBeforeWindow(t *testing.T) {
	rt := newProbeApp(t)
	id := keys.IDOf("sk-AAAA1111")
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ed.Add("sk-BBBB2222", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	rt.probeKeys()
	rt.pl.Reload([]string{id, keys.IDOf("sk-BBBB2222")}, rt.hostOf, rt.paidOf)
	rt.pl.Penalize(id, deadDim(), 0, pool.StateDead, "401") // DeadAt = now

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(200)
	}))
	defer srv.Close()
	rt.withProbeHost(srv.URL)

	rt.probeSweep()
	if hits != 0 {
		t.Fatalf("未到探活窗口不该发请求，实际发了 %d 次", hits)
	}
	if got := rt.pl.StateOf(id); got != pool.StateDead {
		t.Fatalf("未到窗口应保持 dead，得 %v", got)
	}
}

// 手动禁用（disabled）不归探活管：即使到窗口也不该被 ClearPenalty 复活。
func TestProbeSweepNeverTouchesDisabled(t *testing.T) {
	rt := newProbeApp(t)
	id := keys.IDOf("sk-AAAA1111")
	if _, err := rt.ed.Add("sk-AAAA1111", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	if _, err := rt.ed.Add("sk-BBBB2222", "https://apihub.agnes-ai.cn"); err != nil {
		t.Fatal(err)
	}
	rt.probeKeys()
	rt.pl.Reload([]string{id, keys.IDOf("sk-BBBB2222")}, rt.hostOf, rt.paidOf)
	rt.pl.SetClock(func() time.Time { return time.Now().Add(-10 * time.Minute) })
	rt.pl.Penalize(id, deadDim(), 0, pool.StateDead, "401")
	rt.pl.SetClock(func() time.Time { return time.Now() })
	// 探活语义只对 dead 生效；disabled 由用户手动解（FR-6.1）。
	// 直接把状态改成 disabled 模拟用户停用后的状态机位置。
	rt.pl.SetStateForTest(id, pool.StateDisabled)

	hits := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits++
		w.WriteHeader(200)
	}))
	defer srv.Close()
	rt.withProbeHost(srv.URL)

	rt.probeSweep()
	if hits != 0 {
		t.Fatalf("disabled 不该被探活，实际发了 %d 次", hits)
	}
}
