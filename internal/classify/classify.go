// Package classify 把上游响应翻译成分类型的错误，供 pool 决定「换 key / 冷却哪一维 / 是否重试」。
//
// 判据分层（SRS 文档头要求）：本包的 status→Kind 映射全部标【官方文档】，
// 来源 wiki.agnes-ai.cn/zh-Hans/docs/code（2026-10-29 抓取），表体已固化进 SRS FR-3.2 附表。
// body 文案只用于填 reason 与极少数兜底（尺寸类 500），**不作主判据** ——
// Agnes 的参数校验封套是 {"detail":"..."} 而非 OpenAI 的 {"error":{...}}，
// 且文案随上游改版会变，依赖文案的分类器会静默失效。
package classify

import (
	"net/http"
	"strconv"
	"strings"
	"time"
)

// Kind 是错误类型。0 值 ErrNone 表示成功/无需处理。
type Kind int

const (
	ErrNone           Kind = iota
	ErrAuthInvalid         // 401 key 无效/过期/缺 Authorization ⇒ 标死
	ErrAuthScope           // 403 无模型权限 / IP·地区·来源被安全规则拦 ⇒ 不罚（v1.6 改判，D-12）
	ErrRateLimit           // 429 超 RPM ⇒ (key,端点类) 软冷却
	ErrQuota               // 402 余额或配额不足 ⇒ key 硬冷却 5h（D-14）
	ErrUpstream5xx         // 500/502/503/504/520/522/524 上游临时异常 ⇒ 不换 key（放大失败）
	ErrParam500            // 500 且 body 命中尺寸约束词：图须 16 倍数、视频须 64 倍数 ⇒ 调用方参数错
	ErrBadRequest          // 400/405/413/415/422/431 参数/方法/体积 ⇒ 透传，不罚
	ErrConflict            // 409 重复提交 ⇒ 不重试（官方「避免短时间内重复提交」）
	ErrClientGone          // 499 客户端提前断开 ⇒ 不罚任何一维
	ErrRouteConfig         // 404 / 503 且 body 命中模型名 ⇒ 调用方配置错，不换 key（D-13）
	ErrContentBlocked      // 内容审核拦截 ⇒ 不罚 key【推断，OQ-14 未定官方码】
	ErrNetwork             // 408 与传输层错误 ⇒ 幂等 GET 可重试；非幂等不自动重试（FR-3.4）
)

// Dim 是冷却作用的维度。
type Dim int

const (
	DimNone Dim = iota
	DimKey      // 整把 key
	DimKeyEndpoint
	DimKeyModel
)

func (k Kind) String() string {
	switch k {
	case ErrNone:
		return "none"
	case ErrAuthInvalid:
		return "auth_invalid"
	case ErrAuthScope:
		return "auth_scope"
	case ErrRateLimit:
		return "rate_limit"
	case ErrQuota:
		return "quota"
	case ErrUpstream5xx:
		return "upstream_5xx"
	case ErrParam500:
		return "param_500"
	case ErrBadRequest:
		return "bad_request"
	case ErrConflict:
		return "conflict"
	case ErrClientGone:
		return "client_gone"
	case ErrRouteConfig:
		return "route_config_error"
	case ErrContentBlocked:
		return "content_blocked"
	case ErrNetwork:
		return "network"
	}
	return "unknown"
}

// ByName 把 kind 名反解回 Kind（给 POST /cooldown 用：面板与冒烟脚本传的是字符串）。
// 未知名必须返回 false —— 调用方一旦把错别字静默当成 rate_limit，冒烟结果就假绿了。
func ByName(s string) (Kind, bool) {
	for k := Kind(0); k <= ErrNetwork; k++ {
		if k.String() == s {
			return k, true
		}
	}
	return ErrNone, false
}

// Rotatable 回答「能不能换下一把 key」。
// ErrUpstream5xx 刻意不在内：同一波 5xx 往往整池皆 5xx，换 key 把 1 次失败放大成 N 次
// （参考实现 2026-10-20 亦将其除名）。**注意跨 host 例外**：本池同时含国内/国际网关，
// A 站 5xx 时打 B 站可能是有效的（OQ-15），本版本先不换。
func (k Kind) Rotatable() bool {
	switch k {
	case ErrRateLimit, ErrQuota, ErrAuthInvalid, ErrAuthScope, ErrConflict:
		return true
	default:
		return false
	}
}

// CooldownDim 回答「罚哪一维」——由 SRS FR-3.11 决定，不由实现顺手决定。
func (k Kind) CooldownDim() Dim {
	switch k {
	case ErrRateLimit:
		return DimKeyEndpoint
	case ErrQuota, ErrContentBlocked:
		return DimKey
	case ErrAuthInvalid:
		return DimKey // 但走 Dead 而非冷却
	case ErrAuthScope, ErrParam500:
		return DimKeyModel
	default:
		return DimNone
	}
}

// 兜底用文案标记（【官方文档】的 500/503 首因）。仅用于细分与 reason。
var (
	sizeMarkers = []string{
		"must be 16", "must be 64", "multiple of 16", "multiple of 64",
		"size must be", "尺寸", "倍数",
	}
	modelMarkers = []string{
		"model", "模型", "not found", "unsupported model",
	}
)

// Result 是分类结果，含 reason 与建议冷却时长。
type Result struct {
	Kind     Kind
	Reason   string        // 面向人的短说明（不含明文 key）
	Duration time.Duration // 0 = 用配置默认
	HasDur   bool          // 上游给了 Retry-After
}

// Classify 只吃 status/headers/body，**状态码是唯一主判据**。
func Classify(status int, hdr http.Header, body []byte) Result {
	low := strings.ToLower(string(body))
	switch {
	case status == http.StatusTooManyRequests: // 429 —— 先于额度词
		r := Result{Kind: ErrRateLimit, Reason: "rate limited (RPM)"}
		if d, ok := retryAfter(hdr); ok {
			r.Duration, r.HasDur = d, true
			r.Reason = "rate limited, retry after " + d.String()
		}
		return r
	case status == http.StatusPaymentRequired: // 402
		return Result{Kind: ErrQuota, Reason: firstLine(low, "quota/credits insufficient")}
	case status == http.StatusUnauthorized: // 401
		return Result{Kind: ErrAuthInvalid, Reason: firstLine(low, "invalid api key")}
	case status == http.StatusForbidden: // 403 —— 不标死（D-12）
		return Result{Kind: ErrAuthScope, Reason: firstLine(low, "permission denied / source blocked")}
	case status == http.StatusConflict: // 409 —— 不重试
		return Result{Kind: ErrConflict, Reason: firstLine(low, "duplicate submission")}
	case status == 499: // 客户端断开（非标准，上游网关可能回）
		return Result{Kind: ErrClientGone, Reason: "client closed"}
	case status == http.StatusNotFound: // 404 —— 调用方配置错（D-13）
		return Result{Kind: ErrRouteConfig, Reason: firstLine(low, "bad path / base url / model name")}
	case status >= 500:
		if hasAny(low, sizeMarkers) {
			return Result{Kind: ErrParam500, Reason: firstLine(low, "size must be 16/64 multiple")}
		}
		// 503 官方首因「模型名称不正确」
		if (status == http.StatusServiceUnavailable || status == http.StatusNotImplemented) &&
			hasAny(low, modelMarkers) && !strings.Contains(low, "temporarily") {
			return Result{Kind: ErrRouteConfig, Reason: firstLine(low, "model name incorrect")}
		}
		return Result{Kind: ErrUpstream5xx, Reason: firstLine(low, "upstream error")}
	case status == http.StatusRequestTimeout: // 408 —— 必须放在 >=500 之前（504 归 upstream_5xx，SRS FR-3.2）
		return Result{Kind: ErrNetwork, Reason: firstLine(low, "timeout")}
	case status >= 400: // 400/405/413/415/422/431
		if isContentBlocked(low) {
			return Result{Kind: ErrContentBlocked, Reason: firstLine(low, "content blocked")}
		}
		return Result{Kind: ErrBadRequest, Reason: firstLine(low, "bad request")}
	default:
		return Result{Kind: ErrNone}
	}
}

// FromTransport 处理连不上/TLS/读超时等没有状态码的情况。
func FromTransport(err error) Result {
	if err == nil {
		return Result{}
	}
	return Result{Kind: ErrNetwork, Reason: err.Error()}
}

func retryAfter(hdr http.Header) (time.Duration, bool) {
	v := strings.TrimSpace(hdr.Get("Retry-After"))
	if v == "" {
		return 0, false
	}
	if secs, err := strconv.Atoi(v); err == nil && secs >= 0 {
		return time.Duration(secs) * time.Second, true
	}
	if t, err := http.ParseTime(v); err == nil {
		if d := time.Until(t); d > 0 {
			return d, true
		}
	}
	return 0, false
}

// isContentBlocked 是【推断】：官方错误码表未单列审核类。OQ-14 实测前不作分类依据，
// 只在 4xx 兜底路径里顺手识别，识别不到就归 bad_request，行为等价。
func isContentBlocked(low string) bool {
	for _, m := range []string{"content policy", "sensitive", "审核", "违规", "moderation"} {
		if strings.Contains(low, m) {
			return true
		}
	}
	return false
}

func hasAny(s string, marks []string) bool {
	for _, m := range marks {
		if strings.Contains(s, m) {
			return true
		}
	}
	return false
}

func firstLine(s, def string) string {
	s = strings.TrimSpace(s)
	if i := strings.IndexByte(s, '\n'); i > 0 {
		s = s[:i]
	}
	if len(s) > 200 {
		s = s[:200] + "…"
	}
	if s == "" {
		return def
	}
	return s
}
