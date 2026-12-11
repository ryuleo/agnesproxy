// Package admin 是管理面：会话/令牌、Host 守卫、只读状态与运维动作（FR-9/10/13）。
//
// 威胁模型（写在这里而不是注释角落）：本服务只绑 127.0.0.1，但 **DNS rebinding**
// 让浏览器视角变成同源 —— 恶意域名解析到 127.0.0.1 后，页面里的 fetch 就是「同源请求」，
// CORS 与 http.NewCrossOriginProtection() 全都挡不住。唯一有效的防线是校验入站
// Host 头属环回（hostguard.go），外加写方法的 Origin 校验。
package admin

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

// SessionTTL 是会话有效期（FR-13.10：命中即滚动续期）。
const SessionTTL = 12 * time.Hour

// TokenTTL 是一次性令牌的有效期（FR-13.3：托盘唤起后 5 分钟内可兑换）。
const TokenTTL = 5 * time.Minute

// loginLimitPerMin 是按 IP 的登录失败限速（防本机恶意进程爆破令牌 —— 威胁低，
// 但 /cooldown、/reveal 是敏感写面，加个免费的闸门值得）。
const loginLimitPerMin = 10

type tokenRec struct {
	Hash [32]byte
	Exp  time.Time
	// OneShot：兑换一次即作废（一次性令牌，供需要「用后即焚」的调用方/测试）；
	// 唤起路径用 oneShot=false，5 分钟内可重复兑换（浏览器重定向/重试不会把用户卡在登录页）。
	OneShot bool
}

type sessionRec struct {
	Hash      [32]byte
	IssuedAt  time.Time
	ExpiresAt time.Time
	IP        string
	// ViaToken：会话由「唤起令牌」换来（托盘双击 / 系统设置 / 二次启动 / 内部密钥）。
	// 令牌只在本机拿得到，这类会话允许免旧密码重置管理密码（v1.68，与手改
	// config.json 同一信任级）；密码登录换来的会话仍要求旧密码。
	ViaToken bool
}

// Sessions 管令牌与会话。服务端**只存哈希**（FR-9.4：明文只在签发那一刻存在于
// 返回值与浏览器地址栏里，落盘/日志一律看不到）。
type Sessions struct {
	mu     sync.Mutex
	now    func() time.Time
	tokens map[[32]byte]tokenRec
	sess   map[[32]byte]sessionRec
	fails  map[string][]time.Time
	// pwHash 是管理密码摘要（PBKDF2，见 password.go）。空 = 没设密码。
	// 只在「要暴露到局域网」或用户显式要求时才非空：本机自用默认不要密码
	// （FR-13.13 v1.8）——re-auth 挡的只是本机其他进程，而它们本来就能读锁文件。
	pwHash string
}

func NewSessions() *Sessions {
	return &Sessions{
		now:    time.Now,
		tokens: map[[32]byte]tokenRec{},
		sess:   map[[32]byte]sessionRec{},
		fails:  map[string][]time.Time{},
	}
}

func (s *Sessions) SetClock(f func() time.Time) {
	s.mu.Lock()
	s.now = f
	s.mu.Unlock()
}

func hash32(v string) [32]byte { return sha256.Sum256([]byte(v)) }

// IssueToken 签发登录令牌。oneShot=true ⇒ 兑换一次即作废；托盘唤起用 false，
// 5 分钟内可多次兑换（v1.74 起面板不再提供手动粘贴入口，令牌随唤起链接带入）。
func (s *Sessions) IssueToken(oneShot bool) (plain string, ttl time.Duration) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		// crypto/rand 失败属系统级故障，只能拒绝登录而不是继续
		return "", 0
	}
	plain = hex.EncodeToString(b)
	s.mu.Lock()
	defer s.mu.Unlock()
	s.gcLocked()
	s.tokens[hash32(plain)] = tokenRec{Hash: hash32(plain), Exp: s.now().Add(TokenTTL), OneShot: oneShot}
	return plain, TokenTTL
}

// ExchangeToken 用令牌换会话。返回 false = 令牌无效/过期/已用。
func (s *Sessions) ExchangeToken(plain, ip string) (cookie string, ok bool) {
	h := hash32(plain)
	s.mu.Lock()
	defer s.mu.Unlock()
	t, exist := s.tokens[h]
	if !exist || t.Exp.Before(s.now()) {
		return "", false
	}
	if t.OneShot {
		delete(s.tokens, h) // 用后即焚
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", false
	}
	cookie = hex.EncodeToString(b)
	s.sess[hash32(cookie)] = sessionRec{Hash: hash32(cookie), IssuedAt: s.now(), ExpiresAt: s.now().Add(SessionTTL), IP: ip, ViaToken: true}
	return cookie, true
}

// ---- 管理密码（手机/局域网访问用）----

// SetPasswordHash 换密码摘要。空串 = 清除密码。
// 改密一律 RevokeAll：不清的话，旧平板上那个 cookie 还能继续开工。
func (s *Sessions) SetPasswordHash(h string) {
	s.mu.Lock()
	s.pwHash = h
	s.tokens = map[[32]byte]tokenRec{}
	s.sess = map[[32]byte]sessionRec{}
	s.mu.Unlock()
}

func (s *Sessions) HasPassword() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pwHash != ""
}

// CheckPassword 校验管理密码。面板里「改密码要先验旧密码」用它
// （没有旧密码就不验——那时任何人能改也就等价于没设过）。
func (s *Sessions) CheckPassword(pw string) bool {
	s.mu.Lock()
	h := s.pwHash
	s.mu.Unlock()
	if h == "" {
		return false
	}
	// 比对前 trim 首尾空白：手机上软键盘极容易带出一个尾部空格，而设密码时
	// ValidatePasswordPolicy 本来就禁止空格 —— 两边口径必须一致，否则用户
	// 「输对了却一直被说不正确」（实战：手机经 Tailscale 进面板登录失败）。
	pw = strings.Trim(pw, " \t\r\n")
	if pw == "" {
		return false
	}
	return VerifyPassword(h, pw)
}

// ExchangePassword 用管理密码换会话（手机浏览器唯一的登录方式：
// 手机点不到托盘，拿不到一次性令牌）。与令牌路径共用同一张 session 表。
func (s *Sessions) ExchangePassword(pw, ip string) (cookie string, ok bool) {
	if !s.CheckPassword(pw) {
		return "", false
	}
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", false
	}
	cookie = hex.EncodeToString(b)
	s.mu.Lock()
	s.gcLocked()
	s.sess[hash32(cookie)] = sessionRec{Hash: hash32(cookie), IssuedAt: s.now(), ExpiresAt: s.now().Add(SessionTTL), IP: ip}
	s.mu.Unlock()
	return cookie, true
}

// TokenSession 报这个会话是否由唤起令牌换来（托盘/系统设置/二次启动/内部密钥）。
// 这类会话可在不知道旧密码的情况下重置管理密码——令牌只在本机拿得到，
// 与「本机手改 config.json」同一信任级。密码登录换来的会话返回 false。
func (s *Sessions) TokenSession(cookie string) bool {
	if cookie == "" {
		return false
	}
	h := hash32(cookie)
	s.mu.Lock()
	defer s.mu.Unlock()
	sr, ok := s.sess[h]
	return ok && sr.ExpiresAt.After(s.now()) && sr.ViaToken
}

// Valid 校验会话 cookie；命中即滚动续期。
func (s *Sessions) Valid(cookie, ip string) bool {
	h := hash32(cookie)
	s.mu.Lock()
	defer s.mu.Unlock()
	sr, ok := s.sess[h]
	if !ok || sr.ExpiresAt.Before(s.now()) {
		return false
	}
	// IP 变了不立刻判死（本机换网卡/VPN 很常见），只记录；真正防线是 Host 守卫
	sr.ExpiresAt = s.now().Add(SessionTTL)
	s.sess[h] = sr
	return true
}

func (s *Sessions) Revoke(cookie string) {
	s.mu.Lock()
	delete(s.sess, hash32(cookie))
	s.mu.Unlock()
}

// RevokeAll 让所有会话与令牌失效（改密 / 面板「注销全部设备」）。
func (s *Sessions) RevokeAll() {
	s.mu.Lock()
	s.tokens = map[[32]byte]tokenRec{}
	s.sess = map[[32]byte]sessionRec{}
	s.mu.Unlock()
}

// noteFail 按 IP 限速：返回 false 表示该 IP 这一分钟内失败次数已超。
func (s *Sessions) noteFail(ip string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	kept := s.fails[ip][:0]
	for _, t := range s.fails[ip] {
		if now.Sub(t) < time.Minute {
			kept = append(kept, t)
		}
	}
	if len(kept) >= loginLimitPerMin {
		s.fails[ip] = kept
		return false
	}
	s.fails[ip] = append(kept, now)
	return true
}

func (s *Sessions) clearFail(ip string) {
	s.mu.Lock()
	delete(s.fails, ip)
	s.mu.Unlock()
}

func (s *Sessions) gcLocked() {
	now := s.now()
	for h, t := range s.tokens {
		if t.Exp.Before(now) {
			delete(s.tokens, h)
		}
	}
	for h, sr := range s.sess {
		if sr.ExpiresAt.Before(now) {
			delete(s.sess, h)
		}
	}
}

// ---- cookie 读写 ----

const cookieName = "agnesproxy_session"

// sessionCookie 取请求里的会话 cookie；没有返回空串。
func sessionCookie(r *http.Request) string {
	if c, err := r.Cookie(cookieName); err == nil {
		return c.Value
	}
	return ""
}

func (s *Sessions) setCookie(w http.ResponseWriter, value string) {
	http.SetCookie(w, &http.Cookie{
		Name:     cookieName,
		Value:    value,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Expires:  s.now().Add(SessionTTL),
		// Secure 故意不加：本机 http，加了浏览器直接丢掉 cookie（FR-13.10 口径）
	})
}

func (s *Sessions) clearCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{Name: cookieName, Value: "", Path: "/", HttpOnly: true,
		SameSite: http.SameSiteStrictMode, MaxAge: -1, Expires: time.Unix(0, 0)})
}

func (s *Sessions) fromRequest(r *http.Request) (string, bool) {
	c, err := r.Cookie(cookieName)
	if err != nil {
		return "", false
	}
	return c.Value, s.Valid(c.Value, clientIP(r))
}

// clientIP 取不含端口的对端地址。注意：走 HTTP_PROXY 时这里可能是代理地址，
// 本期只绑环回，影响限于日志可读性。
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// ---- Host / Origin 守卫 ----

var loopbackHosts = map[string]bool{"localhost": true, "127.0.0.1": true, "::1": true}

// NormalizeListen 把面板里填的监听地址规整成能直接 net.Listen 的地址。
// 只接受地址本身，不接受 "0.0.0.0:8787" 这种带端口的写法——端口归 --port 管，
// 两处都能改端口就容易出现「配置说 8787、实际在 9000」这种查半天的问题。
func NormalizeListen(s string) (string, error) {
	v := strings.TrimSpace(s)
	switch strings.ToLower(v) {
	case "", "localhost", "127.0.0.1", "::1":
		return "127.0.0.1", nil
	case "0.0.0.0", "::", "*":
		return "0.0.0.0", nil
	}
	if strings.Contains(v, ":") {
		return "", errors.New("只填监听地址，不要带端口（端口用 --port 或配置文件）")
	}
	if net.ParseIP(v) == nil {
		return "", errors.New("不是合法的 IP 地址；本机填 127.0.0.1，局域网填 0.0.0.0")
	}
	return v, nil
}

// hostGuard 是 DNS rebinding 的唯一有效防线（见包头威胁模型）。
//
// 两种模式：
//   - 只服务本机（默认）：只放行环回 Host，其余与空 Host（HTTP/1.0）一律 421。
//     这是唯一能挡 DNS rebinding 的手段（浏览器视角看，恶意域名指到 127.0.0.1
//     后就是同源请求，CORS 与 http.NewCrossOriginProtection 都没用）。
//   - allowRemote（监听到了局域网）：此时必须让手机的 Host（192.168.x.y:8787）通过，
//     防线换成「登录」——而程序在启动时已经强制这种模式必须有管理密码。
func (s *Server) hostGuard(inner http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := r.Host
		if h == "" {
			rejectHost(w, r, "空 Host（HTTP/1.0 或手工构造请求）")
			return
		}
		if !s.allowRemote() {
			host := h
			if hh, _, err := net.SplitHostPort(h); err == nil {
				host = hh
			}
			host = strings.ToLower(strings.Trim(host, "[]"))
			if !loopbackHosts[host] && !strings.HasPrefix(host, "127.") {
				rejectHost(w, r, "拒绝非环回 Host 的请求（疑似 DNS rebinding）: "+host)
				return
			}
		}
		inner.ServeHTTP(w, r)
	})
}

func rejectHost(w http.ResponseWriter, r *http.Request, why string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusMisdirectedRequest) // 421
	_, _ = w.Write([]byte(`{"error":"agnes-proxy host guard","code":"proxy_bad_host","hint":"` + why + `"}`))
}

// originOK：写方法的 Origin 必须为空、属环回、或（局域网模式下）与面板同源。
// 与 Host 守卫互补：Host 挡「域名指过来」，Origin 挡「别人页面上乱发的写请求」。
func (s *Server) originOK(r *http.Request) bool {
	o := r.Header.Get("Origin")
	if o == "" {
		return true // curl / 原生脚本
	}
	u, err := url.Parse(o)
	if err != nil {
		return false
	}
	if s.allowRemote() && strings.EqualFold(u.Host, r.Host) {
		return true // 手机浏览器打开的就是 http://192.168.x.y:8787
	}
	h := strings.ToLower(strings.Trim(u.Hostname(), "[]"))
	return loopbackHosts[h] || strings.HasPrefix(h, "127.")
}

// constantTimeEq 用于内部唤醒密钥比对（不涉密，但顺手写对）。
func constantTimeEq(a, b string) bool {
	return subtle.ConstantTimeCompare([]byte(a), []byte(b)) == 1
}
