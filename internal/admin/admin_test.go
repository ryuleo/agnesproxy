package admin

import (
	"agnesproxy/internal/models"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"agnesproxy/internal/classify"
	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
)

// hostOf/paidOf 把 keys.Pool 查表适配成 pool.New 要的回调（真实装配见 cmd/agnesproxy）。
func hostOf(kp *keys.Pool) func(string) string {
	return func(id string) string {
		for _, k := range kp.Keys() {
			if k.ID == id {
				return k.Host
			}
		}
		return ""
	}
}

func paidOf(kp *keys.Pool) func(string) bool {
	return func(id string) bool {
		for _, k := range kp.Keys() {
			if k.ID == id {
				return k.Paid
			}
		}
		return false
	}
}

// newReq 构造一个默认环回 Host 的请求。
// httptest.NewRequest 的默认 Host 是 "example.com" —— 那东西会被我们自己的
// Host 守卫判 421，于是每条不相关的测试都会挂在守卫上，看着像守卫坏了。
func newReq(method, target string, body io.Reader) *http.Request {
	r := httptest.NewRequest(method, target, body)
	r.Host = "127.0.0.1:8787"
	return r
}

// login 替测试走完「签令牌 → 兑换 → 拿 cookie」。
func login(t *testing.T, s *Server) string {
	t.Helper()
	plain, _ := s.d.Sess.IssueToken(true)
	cookie, ok := s.d.Sess.ExchangeToken(plain, "127.0.0.1")
	if !ok {
		t.Fatal("测试登录失败：令牌兑换不成功")
	}
	return cookie
}

// doAuthed 带上登录 cookie 发一个请求。
func doAuthed(t *testing.T, s *Server, r *http.Request) *httptest.ResponseRecorder {
	t.Helper()
	r.AddCookie(&http.Cookie{Name: cookieName, Value: login(t, s)})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// 测试组 ⑧（设计方案 §14）：管理面安全。
// 这组的存在理由：本包是唯一能把 key 明文吐出去的口子，也是唯一能被浏览器打到的口子。

// ---- 假依赖 ----

func newTestServer(t *testing.T) (*Server, *pool.Pool, *stats.Engine) {
	s, p, e, _ := newTestServerFile(t)
	return s, p, e
}

// newTestServerFile 额外给一个真实的 key.txt + Editor + 备注表，
// 供「写操作」类测试用。返回的 string 是 key.txt 路径。
func newTestServerFile(t *testing.T) (*Server, *pool.Pool, *stats.Engine, string) {
	s, p, e, k, _ := newTestServerFileNotes(t)
	return s, p, e, k
}

// newTestServerFileNotes 同 newTestServerFile，但把备注表一并交出来
// （FR-9.16 要断言「写进去 / 空串清除 / 不带字段不动」三种语义）。
func newTestServerFileNotes(t *testing.T) (*Server, *pool.Pool, *stats.Engine, string, map[string]string) {
	t.Helper()
	dir := t.TempDir()
	keyPath := filepath.Join(dir, "key.txt")
	if err := os.WriteFile(keyPath, []byte("sk-test-secret-abcdefghij@https://apihub.agnes-ai.com\ncpk-paid-secret-klmnopqrst@https://api.agnes-ai.cn\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	notes := map[string]string{}
	kp := keys.New([]keys.Key{
		{ID: "aaaa111122223333", Secret: "sk-test-secret-abcdefghij", Host: "https://apihub.agnes-ai.com", Line: 1},
		{ID: "bbbb444455556666", Secret: "cpk-paid-secret-klmnopqrst", Host: "https://api.agnes-ai.cn", Paid: true, Line: 2},
	})
	p := pool.New(pool.Config{Soft: 30 * time.Second, Hard: 120 * time.Second, Model: 15 * time.Second, Threshold: 3},
		[]string{"aaaa111122223333", "bbbb444455556666"}, hostOf(kp), paidOf(kp))
	eng := stats.New(&stats.PricingTable{VideoPerSec: map[string]float64{"720P": 0.15}, Src: "test"}, 10)

	var tail []string
	s := New(Deps{
		Keys: kp, Pool: p, Stats: eng, Sess: NewSessions(),
		StatePath: func() string { return filepath.Join(dir, "state.json") },
		Reload:    func() error { return nil },
		Shutdown:  func() {},
		Wake:      func(bool) (string, error) { return "http://127.0.0.1:8787/?t=x", nil },
		LogTail:   func(int) []string { return tail },
		Version:   "test", Port: 8787,
		InFlight:       func() int { return 0 },
		InternalSecret: func() string { return "deadbeef" },
		IndexHTML:      func() []byte { return []byte("<html>panel</html>") },
		Static:         func(n string) ([]byte, bool) { return []byte("body{}"), n == "app.css" },
		Pricing:        &stats.PricingTable{VideoPerSec: map[string]float64{"720P": 0.15}, Src: "test"},
		Editor: keys.NewEditor(
			func() ([]byte, error) { return os.ReadFile(keyPath) },
			func(b []byte) error { return os.WriteFile(keyPath, b, 0o600) },
		),
		// 测试默认开登录：让「未登录 ⇒ 401」的用例真的跑在严格模式上。
		// 默认关（RequireLogin=false）那一档另有 TestDefaultNoLoginMode 专测。
		RequireLogin: func() bool { return true },
		Notes:        func() map[string]string { return notes },
		SetNote: func(id, note string) error {
			// 与 cmd/agnesproxy 的 setNote 同语义：空串 = 删除备注。
			if note == "" {
				delete(notes, id)
			} else {
				notes[id] = note
			}
			return nil
		},
		// 真去改 key.txt：上移/下移是文件行序的操作（FR-3.12），
		// 用假函数存到内存里就测不出「顺序真的落盘了」这件事。
		MoveKey: func(id string, delta int, class string) error {
			return keys.NewEditor(func() ([]byte, error) { return os.ReadFile(keyPath) }, func(b []byte) error { return os.WriteFile(keyPath, b, 0o600) }).Move(id, delta)
		},
		// 拖动排序走绝对位置，同样要真落盘。
		MoveKeyTo: func(id string, to int, class string) error {
			return keys.NewEditor(func() ([]byte, error) { return os.ReadFile(keyPath) }, func(b []byte) error { return os.WriteFile(keyPath, b, 0o600) }).MoveTo(id, to)
		},
	})
	return s, p, eng, keyPath, notes
}

// 三类顺序（FR-3.13）：/keys?class= 返回的是「那一套」的先后，
// 三套各排各的，互不影响。面板三个标签直接照这个画。
func TestKeysListFollowsClassOrder(t *testing.T) {
	s, p, _, _ := newTestServerFile(t)
	p.SetOrders(map[pool.Class][]string{
		pool.ClassChat:  {"aaaa111122223333", "bbbb444455556666"},
		pool.ClassImage: {"bbbb444455556666", "aaaa111122223333"},
	})

	for _, tc := range []struct {
		class string
		want  string
	}{
		{"", "aaaa111122223333"}, // 缺省=chat
		{"chat", "aaaa111122223333"},
		{"images", "bbbb444455556666"}, // 图像列表第一把不同
		{"video", "aaaa111122223333"},  // 没排过 ⇒ 跟随 key.txt 行序
	} {
		w := doAuthed(t, s, newReq(http.MethodGet, "/keys?class="+tc.class, nil))
		if w.Code != 200 {
			t.Fatalf("class=%q 状态码 %d", tc.class, w.Code)
		}
		var body struct {
			Class string `json:"class"`
			Keys  []struct {
				ID string `json:"id"`
			} `json:"keys"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatalf("class=%q 解析失败: %v", tc.class, err)
		}
		if len(body.Keys) != 2 || body.Keys[0].ID != tc.want {
			t.Fatalf("class=%q 首把应为 %s，实际 %+v", tc.class, tc.want, body.Keys)
		}
	}
}

// 写错类别要 400，别静默回落到 chat（否则用户以为改的是视频顺序）。
func TestKeysListRejectsUnknownClass(t *testing.T) {
	s, _, _, _ := newTestServerFile(t)
	w := doAuthed(t, s, newReq(http.MethodGet, "/keys?class=foo", nil))
	if w.Code != http.StatusBadRequest {
		t.Fatalf("状态码 %d, want 400", w.Code)
	}
	if !strings.Contains(w.Body.String(), "proxy_bad_class") {
		t.Fatalf("错误码不对: %s", w.Body.String())
	}
}

// Secret2Host 不存在：上面已用 hostOf 适配器。

// ---- 会话与令牌 ----

func TestSessionCookieFlow(t *testing.T) {
	s := NewSessions()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })

	plain, ttl := s.IssueToken(true)
	if ttl != TokenTTL {
		t.Errorf("一次性令牌 TTL=%v，期望 %v", ttl, TokenTTL)
	}
	cookie, ok := s.ExchangeToken(plain, "127.0.0.1")
	if !ok || cookie == "" {
		t.Fatalf("令牌兑换失败 ok=%v cookie=%q", ok, cookie)
	}
	if !s.Valid(cookie, "127.0.0.1") {
		t.Error("会话 cookie 应有效")
	}
	// 一次性：第二次兑换必须失败
	if _, ok := s.ExchangeToken(plain, "127.0.0.1"); ok {
		t.Error("一次性令牌被重复兑换（FR-13.10 用后即焚失守）")
	}
}

func TestMultiUseTokenSurvivesTwoWindows(t *testing.T) {
	// FR-13.13/13.10：双击时浏览器可能开两个标签，令牌要能兑换两次；
	// 但手动粘贴那条用后即焚。
	s := NewSessions()
	plain, _ := s.IssueToken(false)
	c1, ok1 := s.ExchangeToken(plain, "127.0.0.1")
	c2, ok2 := s.ExchangeToken(plain, "::1")
	if !ok1 || !ok2 {
		t.Fatalf("可重复令牌第二次兑换失败 ok1=%v ok2=%v", ok1, ok2)
	}
	if c1 == c2 {
		t.Error("两次兑换应得到不同会话 cookie（各自独立生命周期）")
	}
	one, _ := s.IssueToken(true)
	if _, ok := s.ExchangeToken(one, "127.0.0.1"); !ok {
		t.Fatal("一次性令牌首次兑换失败")
	}
	if _, ok := s.ExchangeToken(one, "127.0.0.1"); ok {
		t.Error("一次性令牌第二次仍可用")
	}
}

func TestTokenExpiry(t *testing.T) {
	s := NewSessions()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	plain, _ := s.IssueToken(true)
	now = now.Add(TokenTTL + time.Second)
	if _, ok := s.ExchangeToken(plain, "127.0.0.1"); ok {
		t.Error("过期令牌仍可兑换")
	}
}

func TestSessionRollingExpiry(t *testing.T) {
	s := NewSessions()
	now := time.Unix(1_800_000_000, 0)
	s.SetClock(func() time.Time { return now })
	plain, _ := s.IssueToken(true)
	cookie, _ := s.ExchangeToken(plain, "127.0.0.1")
	// 11h59m：仍有效，并且应把过期时间往后推
	now = now.Add(SessionTTL - time.Minute)
	if !s.Valid(cookie, "127.0.0.1") {
		t.Fatal("11h59m 时会话被判过期")
	}
	now = now.Add(2 * time.Minute) // 距首次 12h01m，但距续期仅 2m
	if !s.Valid(cookie, "127.0.0.1") {
		t.Error("滚动续期未生效：12h 是从「上次使用」起算的")
	}
	now = now.Add(SessionTTL + time.Second) // +1s：恰好等于过期时刻仍算有效（Before 而非 !After）
	if s.Valid(cookie, "127.0.0.1") {
		t.Error("闲置超过 TTL 后会话必须失效")
	}
}

func TestRevokeAndRevokeAll(t *testing.T) {
	s := NewSessions()
	a, _ := s.IssueToken(true)
	b, _ := s.IssueToken(true)
	ca, _ := s.ExchangeToken(a, "127.0.0.1")
	cb, _ := s.ExchangeToken(b, "127.0.0.1")
	s.Revoke(ca)
	if s.Valid(ca, "127.0.0.1") {
		t.Error("Revoke 后仍有效")
	}
	if !s.Valid(cb, "127.0.0.1") {
		t.Error("Revoke 单条不应波及其他会话")
	}
	s.RevokeAll()
	if s.Valid(cb, "127.0.0.1") {
		t.Error("RevokeAll 未生效（改管理密码必须让旧 cookie 立即失效，FR-9.x）")
	}
}

func TestLoginRateLimitPerIP(t *testing.T) {
	s := NewSessions()
	for i := 0; i < loginLimitPerMin; i++ {
		if !s.noteFail("1.2.3.4") {
			t.Fatalf("第 %d 次失败就被限了，阈值应为 %d", i+1, loginLimitPerMin)
		}
	}
	if s.noteFail("1.2.3.4") {
		t.Error("超过阈值后应拒绝继续尝试")
	}
	// 别的 IP 不受影响（只绑环回但 DNS rebinding 会伪装 Origin，仍按 IP 分桶）
	if !s.noteFail("5.6.7.8") {
		t.Error("限流串味：不同 IP 应独立计数")
	}
	s.clearFail("1.2.3.4")
	if !s.noteFail("1.2.3.4") {
		t.Error("登录成功后未清零失败计数")
	}
}

func TestTokenHashedNotPlain(t *testing.T) {
	// 服务端只存哈希：就算有人 dump 内存或状态文件，也拼不出可重放的令牌。
	s := NewSessions()
	plain, _ := s.IssueToken(true)
	// 必须在兑换「之前」断言：一次性令牌兑换后即焚，之后查不到是设计如此。
	s.mu.Lock()
	if _, ok := s.tokens[hash32(plain)]; !ok {
		s.mu.Unlock()
		t.Fatal("令牌应以 sha256(明文) 为键落库")
	}
	if _, ok := s.tokens[[32]byte{}]; ok {
		s.mu.Unlock()
		t.Fatal("不该有零值键")
	}
	s.mu.Unlock()
	cookie, _ := s.ExchangeToken(plain, "127.0.0.1")
	s.mu.Lock()
	defer s.mu.Unlock()
	for h := range s.tokens {
		if fmt.Sprintf("%x", h) == plain {
			t.Fatal("令牌以明文为键存储")
		}
	}
	for h := range s.sess {
		if fmt.Sprintf("%x", h) == plain || fmt.Sprintf("%x", h) == cookie {
			t.Fatal("会话以令牌明文为键存储")
		}
	}
}

// ---- Host / Origin 守卫 ----

func TestHostGuard(t *testing.T) {
	s, _, _ := newTestServer(t)
	cases := []struct {
		name string
		host string
		ok   bool
	}{
		{"IPv4 环回", "127.0.0.1:8787", true},
		{"localhost", "localhost:8787", true},
		{"无端口环回", "127.0.0.1", true},
		{"IPv6 环回", "[::1]:8787", true},
		// DNS rebinding：攻击者域名解析到 127.0.0.1，但 Host 头留的是域名 ⇒ 必须拒
		{"rebinding 域名", "evil.example.com", false},
		{"伪造局域网 IP", "192.168.1.7:8787", false},
		{"空 Host（HTTP/1.0）", "", false},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			r := newReq(http.MethodGet, "/status", nil)
			r.Host = c.host
			w := httptest.NewRecorder()
			s.ServeHTTP(w, r)
			if c.ok && w.Code != http.StatusOK {
				t.Errorf("Host=%q 期望 200，实得 %d", c.host, w.Code)
			}
			if !c.ok && w.Code != http.StatusMisdirectedRequest {
				t.Errorf("Host=%q 期望 421，实得 %d", c.host, w.Code)
			}
		})
	}
}

func TestEmptyHostRejected(t *testing.T) {
	s, _, _ := newTestServer(t)
	r := newReq(http.MethodGet, "/status", nil)
	r.Host = ""
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Errorf("空 Host 期望 421，实得 %d", w.Code)
	}
}

func TestOriginGuardOnWrites(t *testing.T) {
	s, _, _ := newTestServer(t)
	// 先登录
	plain, _ := s.d.Sess.IssueToken(true)
	cookie, _ := s.d.Sess.ExchangeToken(plain, "127.0.0.1")

	call := func(origin string) int {
		r := newReq(http.MethodPost, "/shutdown", strings.NewReader("{}"))
		r.Header.Set("Origin", origin)
		r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code
	}
	if got := call("http://127.0.0.1:8787"); got != http.StatusOK {
		t.Errorf("同源写操作期望 200，实得 %d", got)
	}
	// DNS rebinding 的关键一幕：cookie 是真的（同源视角），Origin 是攻击者域
	if got := call("http://evil.example.com"); got != http.StatusForbidden {
		t.Errorf("跨源写操作期望 403，实得 %d（CSRF/重绑定失守）", got)
	}
	if got := call("null"); got != http.StatusForbidden {
		t.Errorf("Origin:null 期望 403，实得 %d", got)
	}
}

// ---- 鉴权分级 ----

func TestReadEndpointsNoAuthButSecretFree(t *testing.T) {
	// FR-13.13：GET /status 与 /stats 本机免登录（面板首屏 + curl 排障）；
	// 代价是这两个响应里绝不能出现明文 key 或令牌。
	s, p, eng := newTestServer(t)
	p.Penalize("aaaa111122223333", classify.DimKey, time.Minute, pool.StateCooldown, "rate_limit")
	eng.Apply(stats.Row{ReqID: "r1", KeyID: "aaaa111122223333", Endpoint: string(pool.EPChat), Class: stats.ECChat, Status: 429, Kind: classify.ErrRateLimit, Ms: 12})

	for _, path := range []string{"/status", "/stats"} {
		r := newReq(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s 免登录期望 200，实得 %d body=%s", path, w.Code, w.Body.String())
		}
		body := w.Body.String()
		for _, secret := range []string{"sk-test-secret-abcdefghij", "cpk-paid-secret-klmnopqrst"} {
			if strings.Contains(body, secret) {
				t.Errorf("%s 泄漏明文 key", path)
			}
		}
	}
}

// TestModelsEndpoint（FR-15）：清单是「本机才能看」的运维信息（网关、选中的 key id、
// 上游原文错误），所以走 auth；未装配回调时回 501 而不是空数组 ——
// 空数组会让面板显示「该站没返回模型」，那是假话。
func TestModelsEndpoint(t *testing.T) {
	var gotFresh bool
	s, _, _ := newTestServer(t)
	s.d.ListModels = func(fresh bool) []models.Station {
		gotFresh = fresh
		return []models.Station{
			{Label: "国际站", Host: "https://apihub.agnes-ai.cn", KeyID: "aaaa111122223333", MS: 12,
				Entries: []models.Entry{{ID: "agnes-2.5-flash"}, {ID: "agnes-video-2.5-flash"}}},
			{Label: "国内站", Host: "https://api.agnes-ai.cn", KeyID: "bbbb444455556666",
				Error: "get_channel_failed"},
		}
	}
	// 未登录 ⇒ 401（上面清单也覆盖，这里再钉一次「GET 也算敏感」）
	r := newReq(http.MethodGet, "/models", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录期望 401，实得 %d", w.Code)
	}

	w = doAuthed(t, s, newReq(http.MethodGet, "/models", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("已登录期望 200，实得 %d body=%s", w.Code, w.Body.String())
	}
	if gotFresh {
		t.Error("默认请求不该要 fresh（面板每 3s 刷一次，要 fresh 等于每 3s 打线上）")
	}
	var view struct {
		Stations []struct {
			Label   string `json:"label"`
			Entries []struct {
				ID string `json:"id"`
			} `json:"entries"`
			Error string `json:"error"`
			KeyID string `json:"key_id"`
		} `json:"stations"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &view); err != nil {
		t.Fatalf("解析失败：%v body=%s", err, w.Body.String())
	}
	if len(view.Stations) != 2 {
		t.Fatalf("期望 2 站，实得 %d", len(view.Stations))
	}
	if len(view.Stations[0].Entries) != 2 {
		t.Errorf("国际站期望 2 模型，实得 %d", len(view.Stations[0].Entries))
	}
	if view.Stations[1].Error == "" {
		t.Error("失败站必须带 error 原文（C-9 不许把它洗成空列表）")
	}
	// key id 是 sha256 前缀、不是秘密，但响应里绝不能混进明文或掩码 key
	body := w.Body.String()
	if strings.Contains(body, "sk-test-secret") || strings.Contains(body, "cpk-paid-secret") || strings.Contains(body, "****") {
		t.Errorf("响应含 key 痕迹：%s", body)
	}

	// fresh=1 必须透传
	doAuthed(t, s, newReq(http.MethodGet, "/models?fresh=1", nil))
	if !gotFresh {
		t.Error("fresh=1 没透传给回调")
	}

	// 未装配 ⇒ 501
	s.d.ListModels = nil
	w = doAuthed(t, s, newReq(http.MethodGet, "/models", nil))
	if w.Code != http.StatusNotImplemented {
		t.Errorf("未装配期望 501，实得 %d", w.Code)
	}
}

func TestWriteEndpointsRequireLogin(t *testing.T) {
	s, _, _ := newTestServer(t)
	// 方法必须写对：用错方法会先被 mux 判 405，那样测的就是路由不是鉴权了。
	cases := []struct{ method, path string }{
		{http.MethodPost, "/revive/aaaa111122223333"},
		{http.MethodPost, "/cooldown/aaaa111122223333"},
		{http.MethodPost, "/shutdown"},
		{http.MethodPost, "/restart"},
		{http.MethodGet, "/logs/tail"},
		{http.MethodGet, "/keys"},
		{http.MethodGet, "/settings"},
		{http.MethodGet, "/models"},
		{http.MethodPost, "/settings/autostart"},
	}
	for _, c := range cases {
		r := newReq(c.method, c.path, strings.NewReader("{}"))
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Errorf("%s %s 未登录期望 401，实得 %d", c.method, c.path, w.Code)
		}
	}
}

func TestRevealRequiresLoginAndAudits(t *testing.T) {
	s, _, _ := newTestServer(t)
	var audited []string
	SetAudit(func(f string, a ...any) { audited = append(audited, fmt.Sprintf(f, a...)) })
	t.Cleanup(func() { SetAudit(nil) })

	r := newReq(http.MethodGet, "/reveal/aaaa111122223333", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("reveal 未登录期望 401，实得 %d（FR-9.5）", w.Code)
	}

	plain, _ := s.d.Sess.IssueToken(true)
	cookie, _ := s.d.Sess.ExchangeToken(plain, "127.0.0.1")
	r = newReq(http.MethodGet, "/reveal/aaaa111122223333", nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("reveal 登录后期望 200，实得 %d", w.Code)
	}
	var got map[string]string
	if err := json.Unmarshal(w.Body.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if got["secret"] != "sk-test-secret-abcdefghij" {
		t.Errorf("reveal 内容不对: %v", got)
	}
	// 审计：每次 reveal 必须留痕（面板不缓存明文，但谁看过要记得下来）
	found := false
	for _, a := range audited {
		if strings.Contains(a, "reveal") && strings.Contains(a, "aaaa111122223333") {
			found = true
		}
	}
	if !found {
		t.Errorf("reveal 未记审计日志，实得 %v", audited)
	}
}

func TestWakeRequiresInternalSecret(t *testing.T) {
	s, _, _ := newTestServer(t)
	// 未登录 + 无内部密钥 ⇒ 拒
	r := newReq(http.MethodPost, "/wake", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("/wake 无凭据期望 401，实得 %d", w.Code)
	}
	// 带内部密钥 ⇒ 通过（它是唤醒接口，不是数据接口）
	r = newReq(http.MethodPost, "/wake", nil)
	r.Header.Set("X-Internal-Auth", "deadbeef")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("/wake 带内部密钥期望 200，实得 %d body=%s", w.Code, w.Body.String())
	}
	// 错密钥
	r = newReq(http.MethodPost, "/wake", nil)
	r.Header.Set("X-Internal-Auth", "nope")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Errorf("/wake 错密钥期望 401，实得 %d", w.Code)
	}
}

// ---- 运维动作语义 ----

func TestCooldownEndpointDimsAreScoped(t *testing.T) {
	// FR-6.5 的正解：冒烟直接改内存池，且能按维度指定。
	s, p, _ := newTestServer(t)
	login(t, s)
	call := func(body string) *httptest.ResponseRecorder {
		r := newReq(http.MethodPost, "/cooldown/aaaa111122223333", strings.NewReader(body))
		r.Header.Set("Origin", "http://127.0.0.1:8787")
		return doAuthed(t, s, r)
	}
	w := call(`{"dim":"key_endpoint","reason":"rate_limit","seconds":30,"endpoint":"images"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("cooldown 期望 200，实得 %d body=%s", w.Code, w.Body.String())
	}
	if !p.Healthy("aaaa111122223333", pool.EPChat, "") {
		t.Error("key_endpoint 冷却不应影响 chat 端点")
	}
	if p.Healthy("aaaa111122223333", pool.EPImages, "") {
		t.Error("images 端点应已进冷却")
	}
	// quota 默认维度 = 整把 key
	w = call(`{"reason":"quota","seconds":60}`)
	if w.Code != http.StatusOK {
		t.Fatalf("quota cooldown 期望 200，实得 %d", w.Code)
	}
	if p.Healthy("aaaa111122223333", pool.EPChat, "") {
		t.Error("quota 应把整把 key 冻住")
	}
	// seconds=0 ⇒ 清空
	w = call(`{"seconds":0}`)
	if w.Code != http.StatusOK {
		t.Fatalf("清零期望 200，实得 %d", w.Code)
	}
	if !p.Healthy("aaaa111122223333", pool.EPChat, "") {
		t.Error("seconds=0 应清空全部惩罚")
	}
}

func TestCooldownRejectsUnknownKindAndDim(t *testing.T) {
	// 冒烟工具最怕「打错字但返回 200」：那会把测试结论变成假绿。
	s, _, _ := newTestServer(t)
	login(t, s)
	for _, body := range []string{
		`{"reason":"not_a_kind","seconds":30}`,
		`{"dim":"key_key","reason":"quota","seconds":30}`,
		`{"reason":"quota","seconds":-5}`,
	} {
		r := newReq(http.MethodPost, "/cooldown/aaaa111122223333", strings.NewReader(body))
		r.Header.Set("Origin", "http://127.0.0.1:8787")
		w := doAuthed(t, s, r)
		if w.Code != http.StatusBadRequest {
			t.Errorf("body=%s 期望 400，实得 %d body=%s", body, w.Code, w.Body.String())
		}
	}
}

func TestReviveClearsDead(t *testing.T) {
	s, p, _ := newTestServer(t)
	login(t, s)
	p.Penalize("aaaa111122223333", classify.DimKey, time.Hour, pool.StateDead, "auth_invalid")
	if p.Healthy("aaaa111122223333", pool.EPChat, "") {
		t.Fatal("前置条件：应为 dead")
	}
	r := newReq(http.MethodPost, "/revive/aaaa111122223333", nil)
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	w := doAuthed(t, s, r)
	if w.Code != http.StatusOK {
		t.Fatalf("revive 期望 200，实得 %d", w.Code)
	}
	if !p.Healthy("aaaa111122223333", pool.EPChat, "") {
		t.Error("revive 后仍不可用")
	}
	// 未知 id ⇒ 404（不能静默 200，否则面板按钮坏了没人知道）
	r = newReq(http.MethodPost, "/revive/nope1234567890ab", nil)
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	if w := doAuthed(t, s, r); w.Code != http.StatusNotFound {
		t.Errorf("未知 id 期望 404，实得 %d", w.Code)
	}
}

func TestShutdownIsAsyncAndResponds(t *testing.T) {
	// 先回响应再停机：否则客户端只看到一个中断的连接，面板会显示「请求失败」
	// 而进程其实已经在退了 —— 这是最难排查的一类假故障。
	s, _, _ := newTestServer(t)
	login(t, s)
	done := make(chan struct{})
	s.d.Shutdown = func() { close(done) }
	r := newReq(http.MethodPost, "/shutdown", nil)
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	w := doAuthed(t, s, r)
	if w.Code != http.StatusOK {
		t.Fatalf("shutdown 期望 200，实得 %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), "ok") {
		t.Error("响应体未写出就停机了")
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("Shutdown 回调未被调用")
	}
}

func TestRestartIsAsync(t *testing.T) {
	// /restart 必须跟 /shutdown 一样「先回响应再动作」；v1.67 起重启是纯重启，
	// 响应不再带 update_pending（自动安装 .new 的能力已移除）。
	s, _, _ := newTestServer(t)
	login(t, s)
	done := make(chan struct{})
	s.d.Restart = func() { close(done) }
	r := newReq(http.MethodPost, "/restart", nil)
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	w := doAuthed(t, s, r)
	if w.Code != http.StatusOK {
		t.Fatalf("restart 期望 200，实得 %d", w.Code)
	}
	if strings.Contains(w.Body.String(), "update_pending") {
		t.Errorf("重启已与升级拆开，响应不应再带 update_pending，实得 %s", w.Body.String())
	}
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Error("Restart 回调未被调用")
	}
}

func TestLoginEndpointBehaviour(t *testing.T) {
	s, _, _ := newTestServer(t)
	plain, _ := s.d.Sess.IssueToken(true)

	post := func(body string) *httptest.ResponseRecorder {
		r := newReq(http.MethodPost, "/login", strings.NewReader(body))
		r.Header.Set("Origin", "http://127.0.0.1:8787")
		r.RemoteAddr = "127.0.0.1:5000"
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}
	if w := post(`{"token":"wrong"}`); w.Code != http.StatusUnauthorized {
		t.Errorf("错令牌期望 401，实得 %d", w.Code)
	}
	w := post(`{"token":"` + plain + `"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("正确令牌期望 200，实得 %d body=%s", w.Code, w.Body.String())
	}
	var ck *http.Cookie
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			ck = c
		}
	}
	if ck == nil {
		t.Fatal("未下发会话 cookie")
	}
	if !ck.HttpOnly {
		t.Error("会话 cookie 必须 HttpOnly（FR-13.10）")
	}
	if ck.SameSite != http.SameSiteStrictMode {
		t.Errorf("SameSite=%v，期望 Strict", ck.SameSite)
	}
	if !s.d.Sess.Valid(ck.Value, "127.0.0.1") {
		t.Error("下发的 cookie 立刻不可用")
	}
	// ?t= 形式（面板首屏自动登录）
	p2, _ := s.d.Sess.IssueToken(false)
	r := newReq(http.MethodPost, "/login?t="+p2, strings.NewReader("{}"))
	r.Header.Set("Origin", "http://127.0.0.1:8787")
	r.RemoteAddr = "127.0.0.1:5001"
	if w := httptest.NewRecorder(); func() bool { s.ServeHTTP(w, r); return w.Code == http.StatusOK }() == false {
		t.Error("?t= 形式的登录应可用")
	}
}

// ---- 静态资源与缓存 ----

func TestPanelNoCacheHeader(t *testing.T) {
	// FR-4.11：内嵌面板必须 no-cache。漏了这行 ⇒ 改了 UI 拷过去后面板还是旧的，
	// 而排查方向会被带去「代码没生效」。
	s, _, _ := newTestServer(t)
	for _, path := range []string{"/", "/static/app.css"} {
		r := newReq(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("%s 期望 200，实得 %d", path, w.Code)
		}
		cc := w.Header().Get("Cache-Control")
		if !strings.Contains(cc, "no-cache") {
			t.Errorf("%s Cache-Control=%q，缺 no-cache", path, cc)
		}
	}
}

// ---- 统计响应脱敏兜底 ----

func TestStatsRedactsAccidentalSecret(t *testing.T) {
	// 上游 reason 里可能带 key（某些网关的错误信息会回显 Authorization）。
	// 统计侧已截断+清洗，这里验管理面出口再兜一层：/stats 里不许出现明文。
	s, _, eng := newTestServer(t)
	eng.Apply(stats.Row{
		ReqID: "r1", KeyID: "aaaa111122223333", Endpoint: string(pool.EPChat), Class: stats.ECChat,
		Status: 401, Kind: classify.ErrAuthInvalid, Ms: 5,
		Note: "invalid api key: sk-test-secret-abcdefghij",
	})
	r := newReq(http.MethodGet, "/stats", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if strings.Contains(w.Body.String(), "sk-test-secret-abcdefghij") {
		t.Error("/stats 泄漏明文 key（FR-12）")
	}
}

// ---- helpers 见文件头 ----

// ---- key.txt 写操作（FR-9.4）----

// FR-9.16（用户 m06659）：备注就是 key 的显示名，必须能清空。
// 旧实现 `Note string` + `!= ""` 判据 ⇒ 前端 prompt 留空根本删不掉备注，
// 名字一旦写错就只能换个名字盖上去，永远回不到「显示掩码串」。
func TestKeyPatchClearsNoteWithEmptyString(t *testing.T) {
	s, _, _, keyPath, notes := newTestServerFileNotes(t)
	cookie := login(t, s)
	// 注意：测试池里 key 的 id（aaaa…）与 key.txt 文件行的 id（IDOf）不同源，
	// 备注按 PATCH 目标 id 记账 —— 这里断言的就是 Deps.SetNote 实际收到什么。
	id := keys.IDOf("sk-test-secret-abcdefghij")
	masked := keys.Mask("sk-test-secret-abcdefghij")
	patch := func(body string) {
		t.Helper()
		r := newReq(http.MethodPatch, "/keys/"+id, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		if w.Code != http.StatusOK {
			t.Fatalf("PATCH %s 应 200，实得 %d %s", body, w.Code, w.Body.String())
		}
	}

	patch(`{"secret":"` + masked + `","note":"主力号"}`)
	if notes[id] != "主力号" {
		t.Fatalf("备注没写进去：%q", notes[id])
	}
	patch(`{"secret":"` + masked + `","note":""}`)
	if got, ok := notes[id]; ok {
		t.Fatalf("空串必须清除备注，实得 %q（还存在=%v）", got, ok)
	}
	// 未带 note 字段的 PATCH 不得动备注（null = 未改动）
	patch(`{"secret":"` + masked + `","note":"备用号"}`)
	patch(`{"secret":"` + masked + `"}`)
	if notes[id] != "备用号" {
		t.Fatalf("PATCH 不带 note 把备注改掉了：%q", notes[id])
	}
	if _, err := os.Stat(keyPath); err != nil {
		t.Fatal(err)
	}
}

// 这条是 FR-9.4 的核心回归锁：面板表单里没被编辑的字段回传的是脱敏串，
// 若把它当真实 key 写回文件，用户一次「改备注」就会把所有可用密钥洗成废值。
func TestKeyPatchWithMaskedSecretLeavesFileUntouched(t *testing.T) {
	s, _, _, keyPath := newTestServerFile(t)
	before, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	cookie := login(t, s)
	id := keys.IDOf("sk-test-secret-abcdefghij")
	masked := keys.Mask("sk-test-secret-abcdefghij")

	r := newReq(http.MethodPatch, "/keys/"+id, strings.NewReader(
		`{"secret":"`+masked+`","host":"","note":"新备注"}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("PATCH 应成功（脱敏串=未改动），实得 %d %s", w.Code, w.Body.String())
	}
	after, err := os.ReadFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	if string(before) != string(after) {
		t.Fatalf("只改备注不得改动 key.txt 一个字节\nbefore=%q\nafter =%q", before, after)
	}
	if !strings.Contains(string(after), "sk-test-secret-abcdefghij") {
		t.Fatal("真实 key 必须原样保留")
	}
}

func TestKeyCrudLifecycle(t *testing.T) {
	s, _, _, keyPath := newTestServerFile(t)
	cookie := login(t, s)
	authed := func(method, path, body string) *httptest.ResponseRecorder {
		r := newReq(method, path, strings.NewReader(body))
		r.Header.Set("Content-Type", "application/json")
		r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w
	}

	// 新增
	w := authed(http.MethodPost, "/keys", `{"secret":"sk-brand-new-key-0001","host":"https://apihub.agnes-ai.cn"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("新增应成功，实得 %d %s", w.Code, w.Body.String())
	}
	var addResp struct {
		ID string `json:"id"`
	}
	json.Unmarshal(w.Body.Bytes(), &addResp)
	if addResp.ID != keys.IDOf("sk-brand-new-key-0001") {
		t.Fatalf("应回报新 key 的 id，实得 %q", addResp.ID)
	}
	if !strings.Contains(readFile(t, keyPath), "sk-brand-new-key-0001") {
		t.Fatal("新增的 key 应落到文件里")
	}

	// 脱敏串不得用于新增
	w = authed(http.MethodPost, "/keys", `{"secret":"sk-abcdefgh****ij"}`)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("用脱敏串新增应 400，实得 %d", w.Code)
	}

	// 改网关
	w = authed(http.MethodPatch, "/keys/"+addResp.ID, `{"secret":"`+keys.Mask("sk-brand-new-key-0001")+`","host":"apihub.agnes-ai.cn"}`)
	if w.Code != http.StatusOK {
		t.Fatalf("改网关应成功，实得 %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(readFile(t, keyPath), "sk-brand-new-key-0001@https://apihub.agnes-ai.cn") {
		t.Fatalf("网关应被改写且 key 本体保留:\n%s", readFile(t, keyPath))
	}

	// 停用 / 启用
	if w = authed(http.MethodPatch, "/keys/"+addResp.ID, `{"enabled":false}`); w.Code != http.StatusOK {
		t.Fatalf("停用应成功，实得 %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(readFile(t, keyPath), "# sk-brand-new-key-0001") {
		t.Fatal("停用应表现为注释掉该行")
	}
	if w = authed(http.MethodPatch, "/keys/"+addResp.ID, `{"enabled":true}`); w.Code != http.StatusOK {
		t.Fatalf("启用应成功，实得 %d", w.Code)
	}

	// 删除 + 再次删除应 404（不许静默成功）
	if w = authed(http.MethodDelete, "/keys/"+addResp.ID, ``); w.Code != http.StatusOK {
		t.Fatalf("删除应成功，实得 %d %s", w.Code, w.Body.String())
	}
	if w = authed(http.MethodDelete, "/keys/"+addResp.ID, ``); w.Code != http.StatusNotFound {
		t.Fatalf("重复删除应 404，实得 %d", w.Code)
	}
}

func TestKeyWriteNeedsEditorAndLogin(t *testing.T) {
	s, _, _ := newTestServer(t) // 无 Editor
	r := newReq(http.MethodPost, "/keys", strings.NewReader(`{"secret":"sk-x"}`))
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("未登录应 401（鉴权先于能力检查），实得 %d", w.Code)
	}

	s2, _, _, _ := newTestServerFile(t)
	r2 := newReq(http.MethodPost, "/keys", strings.NewReader(`{"secret":"sk-x"}`))
	r2.Header.Set("Content-Type", "application/json")
	r2.AddCookie(&http.Cookie{Name: cookieName, Value: login(t, s2)})
	w2 := httptest.NewRecorder()
	sFree := New(Deps{Sess: NewSessions()}) // 只有一个会话表，别的一概没有
	_ = sFree
	s2.d.Editor = nil
	s2.ServeHTTP(w2, r2)
	if w2.Code != http.StatusNotImplemented {
		t.Fatalf("没有写入口时读写接口应 501（面板显示只读），实得 %d", w2.Code)
	}
}

func readFile(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// TestDefaultNoLoginMode 锁 FR-13.13 v1.8 的默认档：本机自用不要登录。
//
// 分档的目的是把「防什么」说清楚：Host 守卫挡 DNS rebinding、Origin 守卫挡
// 跨站写，这两条与登录无关、始终生效；登录层挡的只是「本机其他进程」，
// 而本机进程本来就能读锁文件里的唤醒密钥。所以默认关掉它换来的是少一次摩擦。
//
// v1.50 修订（用户 bug 报告：本机档无密码 ⇒ reveal 的会话永远取不到 ⇒ 死路）：
// /reveal 在免登录档降级为与其它管理接口同一边界——/settings/export 含全部
// 明文本就免登录可达，reveal 只吐一条被锁死没有真实安全增益。暴露档 /
// 有密码 / 显式 require_login 时维持必须会话（TestStrictModesRevealStillNeedsSession）。
func TestDefaultNoLoginMode(t *testing.T) {
	s, _, _, _ := newTestServerFile(t)
	s.d.RequireLogin = func() bool { return false }

	// 写操作免登录
	for _, tc := range []struct{ method, path string }{
		{http.MethodPost, "/shutdown"},
		{http.MethodGet, "/keys"},
		{http.MethodGet, "/settings"},
		{http.MethodGet, "/logs/tail"},
	} {
		w := httptest.NewRecorder()
		s.ServeHTTP(w, newReq(tc.method, tc.path, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("%s %s 免登录档应 200，实得 %d", tc.method, tc.path, w.Code)
		}
	}

	// /status 要告诉面板「不用登录」，否则前端会在 401 时弹一个没用的登录框
	w := httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/status", nil))
	var st statusView
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if st.LoginRequired {
		t.Fatal("RequireLogin=false 时 /status 的 login_required 应为 false")
	}

	// v1.50 修订：免登录档 /reveal 放行（本机档边界，与 export 对齐）
	w = httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/reveal/aaaa111122223333", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("免登录档下 /reveal 应 200（v1.50 修订），实得 %d", w.Code)
	}
	// 有会话的照样 200（局域网档/托盘唤起的既有路径不变）
	r := newReq(http.MethodGet, "/reveal/aaaa111122223333", nil)
	r.AddCookie(&http.Cookie{Name: cookieName, Value: login(t, s)})
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("登录后 /reveal 应 200，实得 %d", w.Code)
	}

	// 跨站写仍被 Origin 守卫挡住（免登录不等于免 Origin）
	r2 := newReq(http.MethodPost, "/shutdown", nil)
	r2.Header.Set("Origin", "http://evil.example")
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r2)
	if w.Code != http.StatusForbidden {
		t.Fatalf("免登录档下跨站写仍应 403，实得 %d", w.Code)
	}
}

// TestStrictModesRevealStillNeedsSession 锁 v1.50 修订的另一面：
// 局域网档 / 设了密码 / 显式 require_login 下，reveal 无会话仍然 401（零松动）。
func TestStrictModesRevealStillNeedsSession(t *testing.T) {
	s, _, _, _ := newTestServerFile(t)
	s.d.RequireLogin = func() bool { return false }
	s.d.Sess.SetPasswordHash("x") // 有密码 ⇒ needLogin=true（局域网档语义）
	w := httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/reveal/aaaa111122223333", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("有密码时无会话 /reveal 仍应 401，实得 %d", w.Code)
	}
	s2, _, _, _ := newTestServerFile(t)
	s2.d.RequireLogin = func() bool { return true } // 显式开关
	w = httptest.NewRecorder()
	s2.ServeHTTP(w, newReq(http.MethodGet, "/reveal/aaaa111122223333", nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("显式 require_login 下 /reveal 仍应 401，实得 %d", w.Code)
	}
}

// TestStrictLoginModeReportsFlag 锁另一档：开了登录，/status 要如实上报。
func TestStrictLoginModeReportsFlag(t *testing.T) {
	s, _, _ := newTestServer(t) // helper 默认 RequireLogin=true
	w := httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/status", nil))
	var st statusView
	if err := json.Unmarshal(w.Body.Bytes(), &st); err != nil {
		t.Fatal(err)
	}
	if !st.LoginRequired {
		t.Fatal("RequireLogin=true 时 /status 的 login_required 应为 true")
	}
}

// ---- 手机访问：监听 + 管理密码（FR-13.13 v1.8）----
//
// 这组测试回答的是同一个问题：把面板摆到局域网上之前，程序有没有替用户
// 把「没有密码的面板」这条最危险的路堵死。默认值必须安全（本机免登录、
// 局域网强制登录），而两条路都不能靠面板自己自觉，得在这里钉住。

// newLANServer 给一条最小依赖：会话 + 可写监听/密码 + 可切换 exposed。
// 只用不碰 key 池的接口（/settings、/login），避免为了测网络模式把整池都搭起来。
func newLANServer(t *testing.T) (*Server, *Sessions, *bool, *string) {
	t.Helper()
	sess := NewSessions()
	exposed := false
	listen := "127.0.0.1"
	s := New(Deps{
		Sess:     sess,
		Shutdown: func() {},
		Exposed:  func() bool { return exposed },
		Listen:   func() string { return listen },
		SetListen: func(a string) error {
			listen = a
			return nil
		},
		SetPassword: func(pw string) error {
			if pw == "" {
				sess.SetPasswordHash("")
				return nil
			}
			h, err := HashPassword(pw)
			if err != nil {
				return err
			}
			sess.SetPasswordHash(h)
			return nil
		},
		LocalIP: func() string { return "192.168.1.9" },
	})
	return s, sess, &exposed, &listen
}

// post 发一个 JSON POST；cookie 为空表示不带会话。
func post(t *testing.T, s *Server, path, js, cookie string) *httptest.ResponseRecorder {
	t.Helper()
	r := newReq(http.MethodPost, path, strings.NewReader(js))
	r.Header.Set("Content-Type", "application/json")
	if cookie != "" {
		r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	}
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	return w
}

// loginPw 走手机那条路：用管理密码换会话 cookie。
func loginPw(t *testing.T, s *Server, pw string) string {
	t.Helper()
	w := post(t, s, "/login", `{"password":`+strconv.Quote(pw)+`}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("密码登录失败: %d %s", w.Code, w.Body.String())
	}
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName && c.Value != "" {
			return c.Value
		}
	}
	t.Fatal("密码登录成功但没给会话 cookie")
	return ""
}

func codeOf(t *testing.T, w *httptest.ResponseRecorder) string {
	t.Helper()
	var m map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &m)
	c, _ := m["code"].(string)
	if c == "" {
		c, _ = m["error"].(string)
	}
	return c
}

func TestPasswordPolicyRejectsWeakAndAcceptsStrong(t *testing.T) {
	s, sess, _, _ := newLANServer(t)

	w := post(t, s, "/settings/password", `{"password":"short"}`, "")
	if w.Code != http.StatusBadRequest || codeOf(t, w) != "proxy_weak_password" {
		t.Fatalf("弱密码应被 400 拒绝，得到 %d %s", w.Code, w.Body.String())
	}
	if sess.HasPassword() {
		t.Fatal("弱密码被拒绝后不应留下密码")
	}

	w = post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("合法密码应被接受，得到 %d %s", w.Code, w.Body.String())
	}
	if !sess.HasPassword() {
		t.Fatal("设置成功后 HasPassword 应为 true")
	}
	if sess.CheckPassword("test-Password-2026") != true {
		t.Fatal("设置后应立即能用该密码校验通过（手机登录靠它）")
	}
}

func TestPasswordChangeNeedsOldPasswordAndClearWorks(t *testing.T) {
	s, sess, _, _ := newLANServer(t)
	if w := post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("首次设密码失败: %d", w.Code)
	}
	// 设了密码之后 needLogin() 为真 ⇒ 后续写操作都要会话。
	// 这里刻意用**密码登录**换会话：令牌会话（托盘/系统设置）按 v1.68 允许
	// 免旧密码重置，属另一条独立路径（TestTokenSessionCanResetPasswordWithoutOld）。
	cookie, ok := sess.ExchangePassword("test-Password-2026", "127.0.0.1")
	if !ok {
		t.Fatal("密码登录换会话失败")
	}

	w := post(t, s, "/settings/password", `{"old":"wrong-password","password":"test-Password-2027"}`, cookie)
	if w.Code != http.StatusUnauthorized || codeOf(t, w) != "proxy_bad_password" {
		t.Fatalf("旧密码不对应 401，得到 %d %s", w.Code, w.Body.String())
	}
	if !sess.CheckPassword("test-Password-2026") {
		t.Fatal("旧密码校验失败时不得改动密码")
	}

	w = post(t, s, "/settings/password", `{"old":"test-Password-2026","password":"test-Password-2027"}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("带正确旧密码改密码应成功，得到 %d %s", w.Code, w.Body.String())
	}
	if !sess.CheckPassword("test-Password-2027") || sess.CheckPassword("test-Password-2026") {
		t.Fatal("改密码后旧密码必须失效（否则等于没改）")
	}
	// 改密码作废旧会话，但响应里必须给当前浏览器续一个新会话，
	// 否则用户会看到自己刚改完密码就被登出（还得再输一次）。
	cookie = renewedCookie(t, w, cookie)

	w = post(t, s, "/settings/password", `{"old":"test-Password-2027","password":""}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("清除密码应成功，得到 %d %s", w.Code, w.Body.String())
	}
	if sess.HasPassword() {
		t.Fatal("清除后 HasPassword 应为 false")
	}
}

func TestCannotClearPasswordWhileExposed(t *testing.T) {
	s, sess, exposed, _ := newLANServer(t)
	// 顺序很重要：暴露之前先设密码。
	// 反过来的话（先暴露再设密码）needLogin() 已经为真，而那时还没有密码可登 ⇒ 死锁；
	// 真实世界靠 --set-password 或面板的「先设密码再改监听」引导解决。
	if w := post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d %s", w.Code, w.Body.String())
	}
	*exposed = true
	cookie := loginPw(t, s, "test-Password-2026")

	w := post(t, s, "/settings/password", `{"old":"test-Password-2026","password":""}`, cookie)
	if w.Code != http.StatusBadRequest || codeOf(t, w) != "proxy_password_required" {
		t.Fatalf("暴露状态下清除密码必须被拒，得到 %d %s", w.Code, w.Body.String())
	}
	if !sess.HasPassword() {
		t.Fatal("被拒的清除请求不得生效")
	}
}

// renewedCookie 取响应里新签的会话 cookie；没有就返回旧值（让测试在断言处再失败一次，
// 而不是在这里 panic）。
func renewedCookie(t *testing.T, w *httptest.ResponseRecorder, old string) string {
	t.Helper()
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName && c.Value != "" {
			return c.Value
		}
	}
	t.Error("改密码的响应里没有续期的新会话 cookie")
	return old
}

func TestListenChangeRequiresPasswordFirst(t *testing.T) {
	s, _, _, listen := newLANServer(t)

	w := post(t, s, "/settings/listen", `{"listen":"0.0.0.0"}`, "")
	if w.Code != http.StatusBadRequest || codeOf(t, w) != "proxy_password_required" {
		t.Fatalf("无密码时改监听应被拒，得到 %d %s", w.Code, w.Body.String())
	}
	if *listen != "127.0.0.1" {
		t.Fatal("被拒的监听改动不得落盘")
	}

	if w := post(t, s, "/settings/listen", `{"listen":"not-an-ip"}`, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("非法地址应 400，得到 %d", w.Code)
	}
	if w := post(t, s, "/settings/listen", `{"listen":"127.0.0.1:8787"}`, ""); w.Code != http.StatusBadRequest {
		t.Fatalf("带端口的地址应 400，得到 %d", w.Code)
	}

	if w := post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}
	cookie := login(t, s)

	w = post(t, s, "/settings/listen", `{"listen":"0.0.0.0"}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("有密码后应允许监听 0.0.0.0，得到 %d %s", w.Code, w.Body.String())
	}
	if *listen != "0.0.0.0" {
		t.Fatalf("监听应已更新，实际 %q", *listen)
	}
	var ok map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &ok)
	if ok["restart_required"] != true {
		t.Error("改监听必须告诉面板「要重启才生效」，否则用户会以为即时生效")
	}

	// 收回本机：永远允许（clear 反向的一面）。
	if w := post(t, s, "/settings/listen", `{"listen":"127.0.0.1"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("收回 127.0.0.1 应总是允许，得到 %d %s", w.Code, w.Body.String())
	}
}

// 端口设置（v1.64）：端口归壳的 bind 职责，admin 只做参数校验 + 落盘转交，
// 并像监听地址一样告诉面板「要不要重启」。非法范围必须当场拒收——重启时
// 子进程 bind 失败即退出，旧进程已停，一次手滑就能把服务带走。
func TestPortSetting(t *testing.T) {
	cur := 8787
	saved := 0
	var saveErr error
	s := New(Deps{
		Sess:     NewSessions(),
		Shutdown: func() {},
		PortOf:   func() int { return cur },
		SetPort: func(p int) error {
			if saveErr != nil {
				return saveErr
			}
			saved = p
			return nil
		},
	})
	for _, body := range []string{`{"port":0}`, `{"port":-1}`, `{"port":65536}`} {
		if w := post(t, s, "/settings/port", body, ""); w.Code != http.StatusBadRequest || codeOf(t, w) != "proxy_bad_port" {
			t.Fatalf("%s 应 400 proxy_bad_port，得到 %d %s", body, w.Code, w.Body.String())
		}
	}
	w := post(t, s, "/settings/port", `{"port":9123}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("合法端口应保存成功，得到 %d %s", w.Code, w.Body.String())
	}
	if saved != 9123 {
		t.Fatalf("SetPort 应收到 9123，实际 %d", saved)
	}
	var resp map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if resp["restart_required"] != true {
		t.Error("改端口必须告诉面板「要重启才生效」，否则用户会以为即时生效")
	}
	// 与当前端口相同：保存成功但不需要重启。
	w = post(t, s, "/settings/port", `{"port":8787}`, "")
	_ = json.Unmarshal(w.Body.Bytes(), &resp)
	if w.Code != http.StatusOK || resp["restart_required"] != false {
		t.Fatalf("端口未变化应 200 且 restart_required=false，得到 %d %s", w.Code, w.Body.String())
	}
	// 壳侧校验失败（端口被占/命令行优先）要冒泡成可读的 400。
	saveErr = fmt.Errorf("端口 9124 不可用")
	if w := post(t, s, "/settings/port", `{"port":9124}`, ""); w.Code != http.StatusBadRequest || codeOf(t, w) != "proxy_port_failed" {
		t.Fatalf("落盘失败应 400 proxy_port_failed，得到 %d %s", w.Code, w.Body.String())
	}
	// 旧装配方未接 SetPort：501，而不是假装保存成功。
	s2 := New(Deps{Sess: NewSessions(), Shutdown: func() {}})
	if w := post(t, s2, "/settings/port", `{"port":9123}`, ""); w.Code != http.StatusNotImplemented {
		t.Fatalf("未装配 SetPort 应 501，得到 %d", w.Code)
	}
}

// v1.68 本机重置密码：令牌唤起的会话（托盘 / 右键「系统设置」）可免旧密码；
// 密码登录换来的会话仍必须验旧密码——远程零松动。
func TestTokenSessionCanResetPasswordWithoutOld(t *testing.T) {
	sess := NewSessions()
	s := New(Deps{
		Sess:     sess,
		Shutdown: func() {},
		SetPassword: func(pw string) error {
			h, err := HashPassword(pw)
			if err != nil {
				return err
			}
			sess.SetPasswordHash(h)
			return nil
		},
	})
	h, _ := HashPassword("old-Password-1")
	sess.SetPasswordHash(h)

	tok, _ := sess.IssueToken(false)
	tokenCookie, ok := sess.ExchangeToken(tok, "127.0.0.1")
	if !ok {
		t.Fatal("令牌兑换失败")
	}
	w := post(t, s, "/settings/password", `{"old":"wrong-old","password":"new-Password-2"}`, tokenCookie)
	if w.Code != http.StatusOK {
		t.Fatalf("令牌会话应可免旧密码重置，得到 %d %s", w.Code, w.Body.String())
	}
	if !sess.CheckPassword("new-Password-2") {
		t.Fatal("新密码未生效")
	}

	pwCookie, ok := sess.ExchangePassword("new-Password-2", "127.0.0.1")
	if !ok {
		t.Fatal("密码登录失败")
	}
	w = post(t, s, "/settings/password", `{"old":"wrong-old","password":"another-Pass-3"}`, pwCookie)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("密码会话旧密码错应 401，得到 %d %s", w.Code, w.Body.String())
	}
}

func TestExposedModeRelaxesHostGuardButNotWithoutPassword(t *testing.T) {
	s, _, exposed, _ := newLANServer(t)

	// 默认（本机模式）：局域网 Host 一律 421 —— 这是 DNS rebinding 的唯一防线。
	r := httptest.NewRequest(http.MethodGet, "/settings", nil)
	r.Host = "192.168.1.9:8787"
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("本机模式下非环回 Host 应 421，得到 %d", w.Code)
	}

	// 暴露模式：手机必须能用自己的 IP 打开面板（防线换成登录）。
	if w := post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}
	*exposed = true
	cookie := loginPw(t, s, "test-Password-2026")

	r = httptest.NewRequest(http.MethodGet, "/settings", nil)
	r.Host = "192.168.1.9:8787"
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("暴露模式下局域网 Host 应放行，得到 %d %s", w.Code, w.Body.String())
	}
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body["has_password"] != true || body["local_ip"] != "192.168.1.9" {
		t.Errorf("面板要靠 has_password/local_ip 提示手机地址，实际 %v", body)
	}

	// 但空 Host（HTTP/1.0、手工构造）在任何模式下都拒：那种请求不可能来自浏览器。
	r = httptest.NewRequest(http.MethodGet, "/settings", nil)
	r.Host = ""
	w = httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusMisdirectedRequest {
		t.Fatalf("空 Host 应始终 421，得到 %d", w.Code)
	}
}

func TestPasswordLoginIssuesSession(t *testing.T) {
	s, _, _, _ := newLANServer(t)
	if w := post(t, s, "/settings/password", `{"password":"test-Password-2026"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}

	// 手机唯一能走的路：密码换 cookie。
	w := post(t, s, "/login", `{"password":"test-Password-2026"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("密码登录应成功，得到 %d %s", w.Code, w.Body.String())
	}
	var cookie string
	for _, c := range w.Result().Cookies() {
		if c.Name == cookieName {
			cookie = c.Value
		}
	}
	if cookie == "" {
		t.Fatal("密码登录必须下发会话 cookie")
	}

	w = post(t, s, "/login", `{"password":"wrong-password"}`, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，得到 %d", w.Code)
	}
}

// 测试组 ⑩-b（v1.24 / FR-13.17）：手机登录三连修。
// 起因是实战「密码输入一直不行，要不就突然回退，要不一直显示不正确」——
// 三条根因各自有回归锁，缺一条都会让用户在手机上反复重打。

func TestLoginAcceptsSoftKeyboardSpaces(t *testing.T) {
	s, _, _, _ := newLANServer(t)
	pw := "test-Password-2026"
	if w := post(t, s, "/settings/password", `{"password":"`+pw+`"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}
	// 手机软键盘最容易带出的是尾部空格（有些输入法回车前自动补一个）。
	// 设密码时 ValidatePasswordPolicy 禁止空格，比对就必须同样 trim，
	// 否则「用户输对了却一直被说不正确」。
	for _, v := range []string{pw + " ", " " + pw, pw + "\n", "\t" + pw + " "} {
		w := post(t, s, "/login", `{"password":`+jsonString(v)+`}`, "")
		if w.Code != http.StatusOK {
			t.Fatalf("首尾空白不该影响登录（%q）: %d %s", v, w.Code, w.Body.String())
		}
	}
	// 但全空白不能当成密码。
	if w := post(t, s, "/login", `{"password":"   "}`, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("纯空白不应通过，得到 %d", w.Code)
	}
}

func TestLoginFailureHintDistinguishesMode(t *testing.T) {
	s, _, _, _ := newLANServer(t)
	pw := "test-Password-2026"
	if w := post(t, s, "/settings/password", `{"password":"`+pw+`"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}
	w := post(t, s, "/login", `{"password":"wrong-password"}`, "")
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("错误密码应 401，得到 %d", w.Code)
	}
	if got := errOf(t, w); got.code != "proxy_bad_password" || !strings.Contains(got.hint, "密码") {
		t.Errorf("密码档失败要说清是密码不对，得到 %q / %q", got.code, got.hint)
	}
	// 令牌档（本机唤起失败）仍是另一句话 —— 提示里带「双击托盘」只对这台机器有意义。
	w = post(t, s, "/login", `{"token":"deadbeef"}`, "")
	if got := errOf(t, w); got.code != "proxy_bad_token" || !strings.Contains(got.hint, "托盘") {
		t.Errorf("令牌档失败应保持原提示，得到 %d %q / %q", w.Code, got.code, got.hint)
	}
}

func TestLoginAuditsAttempts(t *testing.T) {
	s, _, _, _ := newLANServer(t)
	pw := "test-Password-2026"
	if w := post(t, s, "/settings/password", `{"password":"`+pw+`"}`, ""); w.Code != http.StatusOK {
		t.Fatalf("设密码失败: %d", w.Code)
	}
	var lines []string
	s.d.Audit = func(msg string) { lines = append(lines, msg) }

	post(t, s, "/login", `{"password":"wrong-password"}`, "")
	w := post(t, s, "/login", `{"password":"`+pw+`"}`, "")
	if w.Code != http.StatusOK {
		t.Fatalf("正确密码应登录成功: %d %s", w.Code, w.Body.String())
	}
	// 面板暴露到本机之外以后，「手机上不去」是远程问题：日志里没有方式与来源 IP，
	// 就只能靠用户描述「输入一直不行」来猜。
	if len(lines) != 2 || !strings.Contains(lines[0], "登录失败") || !strings.Contains(lines[0], "方式=密码") ||
		!strings.Contains(lines[1], "登录成功") || !strings.Contains(lines[1], "ip=") {
		t.Errorf("登录事件不完整，得到 %#v", lines)
	}
	// 限流也必须有痕迹（用户被自己 10 次失败挡在门外时，日志是唯一的解释）。
	for i := 0; i < loginLimitPerMin; i++ {
		post(t, s, "/login", `{"password":"nope"}`, "")
	}
	w = post(t, s, "/login", `{"password":"nope"}`, "")
	if w.Code != http.StatusTooManyRequests {
		t.Fatalf("超过阈值应 429，得到 %d", w.Code)
	}
	if !strings.Contains(lines[len(lines)-1], "登录被限流") {
		t.Errorf("限流应记一行，得到 %#v", lines[len(lines)-3:])
	}
}

type apiErr struct{ code, hint string }

func errOf(t *testing.T, w *httptest.ResponseRecorder) apiErr {
	t.Helper()
	var v struct {
		Error string `json:"error"`
		Hint  string `json:"hint"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatalf("解不开错误体: %v（%s）", err, w.Body.String())
	}
	return apiErr{v.Error, v.Hint}
}

func jsonString(v string) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// 测试组 ⑥（v1.10）：key 排序接口 —— 顺序就是优先级，必须真写进 key.txt 的行序。
func TestKeyMoveWritesFileOrder(t *testing.T) {
	s, _, _, keyPath := newTestServerFile(t)
	cookie := login(t, s)

	orderOf := func() []string {
		ed := keys.NewEditor(func() ([]byte, error) { return os.ReadFile(keyPath) }, func(b []byte) error { return os.WriteFile(keyPath, b, 0o600) })
		oo, err := ed.Order()
		if err != nil {
			t.Fatalf("Order: %v", err)
		}
		return oo
	}
	first, second := orderOf()[0], orderOf()[1]

	w := post(t, s, "/keys/move", `{"id":"`+second+`","dir":"up"}`, cookie)
	if w.Code != http.StatusOK {
		t.Fatalf("上移应成功，得到 %d %s", w.Code, w.Body.String())
	}
	if got := orderOf()[0]; got != second {
		t.Fatalf("上移后第二把应到首位，得 %s（want %s）", got, second)
	}
	// 下移要能回来，否则面板的↓是个死按钮。
	if w := post(t, s, "/keys/move", `{"id":"`+second+`","dir":"down"}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("下移应成功，得到 %d %s", w.Code, w.Body.String())
	}
	if got := orderOf()[0]; got != first {
		t.Fatalf("下移后应恢复原位，得 %s（want %s）", got, first)
	}

	// 已经在最上面了：报错，别静默成功（否则用户点半天以为排好了）。
	if w := post(t, s, "/keys/move", `{"id":"`+first+`","dir":"up"}`, cookie); w.Code != http.StatusBadRequest ||
		codeOf(t, w) != "proxy_move_failed" {
		t.Fatalf("到顶了应报错，得到 %d %s", w.Code, w.Body.String())
	}
	// 不存在的 id、非法的 dir、空 body：一律 400，不能让服务端 500。
	if w := post(t, s, "/keys/move", `{"id":"0000000000000000","dir":"up"}`, cookie); w.Code != http.StatusBadRequest {
		t.Errorf("未知 id 应回 400，得到 %d", w.Code)
	}
	if w := post(t, s, "/keys/move", `{"id":"`+first+`","dir":"sideways"}`, cookie); w.Code != http.StatusBadRequest {
		t.Errorf("非法 dir 应回 400，得到 %d", w.Code)
	}
	if w := post(t, s, "/keys/move", `{`, cookie); w.Code != http.StatusBadRequest {
		t.Errorf("坏 JSON 应回 400，得到 %d", w.Code)
	}
	// 未登录必须挡在门外：这是写操作。
	if w := post(t, s, "/keys/move", `{"id":"`+first+`","dir":"up"}`, ""); w.Code != http.StatusUnauthorized {
		t.Errorf("未登录调整顺序应 401，得到 %d", w.Code)
	}

	// 拖动排序：{id,to} 直接落到第 to 位（0 = 最优先），此时忽略 dir。
	last := orderOf()[len(orderOf())-1]
	if w := post(t, s, "/keys/move", `{"id":"`+last+`","to":0}`, cookie); w.Code != http.StatusOK {
		t.Fatalf("拖到首位应成功，得到 %d %s", w.Code, w.Body.String())
	}
	if got := orderOf()[0]; got != last {
		t.Fatalf("拖动后应到首位，得 %s（want %s）", got, last)
	}
	// 越界的 to（面板根据屏幕位置算下标，并发删 key 时可能算过头）：
	// 夹到合法范围即可，不能报错 —— 用户手一松就失败会很莫明。
	if w := post(t, s, "/keys/move", `{"id":"`+last+`","to":99}`, cookie); w.Code != http.StatusOK {
		t.Errorf("越界 to 应夹回末位而不是报错，得到 %d %s", w.Code, w.Body.String())
	}
	if got := orderOf()[len(orderOf())-1]; got != last {
		t.Errorf("越界 to 应落到末位，得 %s（want %s）", got, last)
	}
	if w := post(t, s, "/keys/move", `{"id":"`+last+`","to":-5}`, cookie); w.Code != http.StatusOK {
		t.Errorf("负数 to 应夹到首位而不是报错，得到 %d %s", w.Code, w.Body.String())
	}
	if got := orderOf()[0]; got != last {
		t.Errorf("负数 to 应落到首位，得 %s（want %s）", got, last)
	}
	if w := post(t, s, "/keys/move", `{"id":"0000000000000000","to":0}`, cookie); w.Code != http.StatusBadRequest {
		t.Errorf("未知 id + to 应回 400，得到 %d", w.Code)
	}
}

// 接入说明页是**给 agent 读**的，所以在登录模式上也必须能免登录拿走
// （agent 手里没有面板的会话）；代价是它绝不能出现任何 key 片段。
func TestHelpIsPublicAndLeaksNoSecret(t *testing.T) {
	s, _, _, _ := newTestServerFile(t)
	r := newReq(http.MethodGet, "/help", nil)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("/help 应免登录可读（登录模式下也是），得到 %d %s", w.Code, w.Body.String())
	}
	body := w.Body.String()
	// 得真的教人怎么接：base_url 与代理会覆盖 Authorization 这两条必须写清。
	for _, want := range []string{"/v1", "api_key", "sk-proxy", "Authorization", "/v1/images/generations", "video_id"} {
		if !strings.Contains(body, want) {
			t.Errorf("/help 应说明 %q", want)
		}
	}
	// 秘密一个都不能有：完整 key、key 掩码、内部密钥。
	for _, bad := range []string{"sk-test-secret-abcdefghij", "cpk-paid-secret-klmnopqrst", "deadbeef"} {
		if strings.Contains(body, bad) {
			t.Errorf("/help 泄露了 %q", bad)
		}
	}
	if strings.Contains(body, "****") {
		t.Error("/help 连掩码都不该出现（掩码也是 key 的片段）")
	}
}

// 停用的 key 必须留在面板列表里并标记 disabled（m04387）。
// 回归锁：parse 曾把 `#` 行整行丢掉 ⇒ 点「停用」后那张卡片凭空消失，
// 用户以为 key 被删了，也没有「启用」按钮可以把它救回来。
func TestDisabledKeyStaysVisible(t *testing.T) {
	s, _, _, keyPath := newTestServerFile(t)
	cookie := login(t, s)
	id := keys.IDOf("sk-test-secret-abcdefghij")

	r := newReq(http.MethodPatch, "/keys/"+id, strings.NewReader(`{"enabled":false}`))
	r.Header.Set("Content-Type", "application/json")
	r.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	if w.Code != http.StatusOK {
		t.Fatalf("停用应成功，实得 %d %s", w.Code, w.Body.String())
	}
	if !strings.Contains(readFile(t, keyPath), "# sk-test-secret-abcdefghij") {
		t.Fatalf("停用应注释掉该行:\n%s", readFile(t, keyPath))
	}

	// 模拟 app.loadKeys()：重新解析 key.txt 并原地替换池内容。
	np, err := parseRowsFile(keyPath)
	if err != nil {
		t.Fatal(err)
	}
	s.d.Keys.Replace(np)

	w = doAuthed(t, s, newReq(http.MethodGet, "/keys", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("/keys 应 200，实得 %d", w.Code)
	}
	var body struct {
		Keys []struct {
			ID       string `json:"id"`
			Station  string `json:"station"`
			State    string `json:"state"`
			Disabled bool   `json:"disabled_in_file"`
			Line     int    `json:"line"`
			Total    int    `json:"total"`
		} `json:"keys"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatal(err)
	}
	if len(body.Keys) != 2 {
		t.Fatalf("停用后仍应列出 2 把，实得 %d", len(body.Keys))
	}
	var got *struct {
		ID       string `json:"id"`
		Station  string `json:"station"`
		State    string `json:"state"`
		Disabled bool   `json:"disabled_in_file"`
		Line     int    `json:"line"`
		Total    int    `json:"total"`
	}
	for i := range body.Keys {
		if body.Keys[i].ID == id {
			got = &body.Keys[i]
		}
	}
	if got == nil {
		t.Fatal("停用的 key 不该从列表里消失")
	}
	if !got.Disabled {
		t.Fatal("停用的 key 必须标 disabled_in_file，前端才能灰显")
	}
	if got.State != "disabled" {
		t.Fatalf("状态应回 disabled（前端据此显示「启用」按钮），实得 %q", got.State)
	}
	if got.Line != 1 {
		t.Fatalf("行号应指向被注释的那行，实得 %d", got.Line)
	}
	if got.Station == "" {
		t.Fatal("停用的 key 也要能看出是哪个站")
	}
}

// 冷却要给出「什么时候恢复」（用户 m06014/m06024）：/keys 必须带 free_at，
// 而且只能命中当前 class——视频在冷却不该让文本行也显示恢复时间。
func TestKeysShowRecoveryTimePerClass(t *testing.T) {
	s, p, _, _ := newTestServerFile(t)
	// 用夹具里那把免费 key 的 id（池是按 keys.New 给的 id 建的，不是 sha256 重算的）
	id := "aaaa111122223333"

	p.ApplyResult(id, classify.Result{Kind: classify.ErrRateLimit, Reason: "ep=images 429"}, pool.EPImages, "")

	get := func(class string) (string, string) {
		w := doAuthed(t, s, newReq(http.MethodGet, "/keys?class="+class, nil))
		if w.Code != http.StatusOK {
			t.Fatalf("/keys?class=%s 应 200，实得 %d %s", class, w.Code, w.Body.String())
		}
		var body struct {
			Keys []struct {
				ID     string `json:"id"`
				FreeAt string `json:"free_at"`
				State  string `json:"state"`
			} `json:"keys"`
		}
		if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
			t.Fatal(err)
		}
		for _, k := range body.Keys {
			if k.ID == id {
				return k.FreeAt, k.State
			}
		}
		t.Fatalf("列表里没有 %s", id)
		return "", ""
	}

	at, state := get("images")
	if at == "" {
		t.Error("images 类在冷却，free_at 却为空 ⇒ 面板只能显示「冷却中」让人干等")
	}
	if u, err := time.Parse(time.RFC3339, at); err != nil {
		t.Errorf("free_at 不是 RFC3339：%q %v", at, err)
	} else if d := time.Until(u); d <= 0 || d > 31*time.Second {
		t.Errorf("free_at 剩余时间不合理：%v（soft=30s）", d)
	}
	if state != "ok" {
		t.Errorf("端点类冷却不该把整 key 打成 %s（面板靠 free_at 出「图像冷却」标签）", state)
	}
	if at2, _ := get("chat"); at2 != "" {
		t.Errorf("文本通道没冷却，free_at 却给了 %q", at2)
	}
}

// FR-7.5 + FR-8.15：/status 必须把「执行中 / 排队中」拆开报，并带上待结算视频数。
// 以前只给一个 in_flight（执行+排队之和，能超过上限），面板拿它除上限上色，
// 闸门没满也会报「挤爆」；而视频建单后请求就结束、轮询只活几十毫秒，
// 「有几单在生成」这件事在旧字段里根本看不见。
func TestStatusSplitsConcurrencyAndReportsPendingVideo(t *testing.T) {
	s, _, eng, _ := newTestServerFile(t)
	s.d.InFlight = func() int { return 7 }
	s.d.Active = func() int { return 4 }
	s.d.Queued = func() int { return 3 }
	s.d.ConcurrencyLimit = func() int { return 64 }
	eng.Apply(stats.Row{KeyID: "aaaa111122223333", Class: stats.ECVideoCreate,
		Model: "agnes-video-2.5-flash", Status: 200, TaskID: "vid-1", ReqSeconds: 5, SizeTier: "720P"})

	w := httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", w.Code, w.Body.String())
	}
	var v struct {
		InFlight   int `json:"in_flight"`
		Active     int `json:"in_flight_active"`
		Queued     int `json:"in_flight_queued"`
		ConcLimit  int `json:"concurrency_limit"`
		Pending    int `json:"pending_video"`
		ActivePeak int `json:"in_flight_active_peak"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.InFlight != 7 || v.Active != 4 || v.Queued != 3 {
		t.Errorf("三段计数没拆开：total=%d active=%d queued=%d", v.InFlight, v.Active, v.Queued)
	}
	if v.Pending != 1 {
		t.Errorf("待结算视频应为 1，实得 %d", v.Pending)
	}
	if v.ConcLimit != 64 {
		t.Errorf("上限应回显 64，实得 %d", v.ConcLimit)
	}
}

// 没装 Active/Queued 回调（测试、selftest 常只装部分依赖）时不得 panic，
// 且要把全部并发当「执行中」、排队 0 —— 宁可不显示排队，也不报个假的 0 执行。
func TestStatusWithoutConcurrencyHooksFallsBack(t *testing.T) {
	s, _, _, _ := newTestServerFile(t)
	s.d.InFlight = func() int { return 2 }
	s.d.Active, s.d.Queued = nil, nil
	w := httptest.NewRecorder()
	s.ServeHTTP(w, newReq(http.MethodGet, "/status", nil))
	if w.Code != http.StatusOK {
		t.Fatalf("status=%d", w.Code)
	}
	var v struct {
		InFlight int `json:"in_flight"`
		Active   int `json:"in_flight_active"`
		Queued   int `json:"in_flight_queued"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil {
		t.Fatal(err)
	}
	if v.InFlight != 2 || v.Active != 2 || v.Queued != 0 {
		t.Errorf(`缺回调时应回落成 active=in_flight、queued=0，实得 total=%d active=%d queued=%d`, v.InFlight, v.Active, v.Queued)
	}
}

// parseRowsFile 测试辅助：文件行集合 → 池（key.txt 已退役，行集合来自解密块；测试沿用文件形态最直观）。
func parseRowsFile(path string) (*keys.Pool, error) {
	b, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	return keys.ParseRows(b)
}

// FR-14.4：/wake 的第二合法调用方——已登录的面板（「复制登录链接」按钮）。
// 此前只认内部密钥，浏览器面板永远拿不到 ⇒ 按钮自 0.2.28 起从未工作过。
// v1.69 起 /wake 只服务「第二进程唤醒」，会话调用方随按钮一起删除。
func TestWakeRejectsPanelSession(t *testing.T) {
	s, _, _ := newTestServer(t)
	cookie := login(t, s)
	req := newReq(http.MethodPost, "/wake", nil)
	req.AddCookie(&http.Cookie{Name: cookieName, Value: cookie})
	w := httptest.NewRecorder()
	s.ServeHTTP(w, req)
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("会话不能调用 /wake（按钮已删），期望 401，实得 %d body=%s", w.Code, w.Body.String())
	}
}
