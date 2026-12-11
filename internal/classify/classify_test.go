package classify

import (
	"net/http"
	"testing"
	"time"
)

// 测试组 ③：分类器表驱动，13 个官方码全断言（SRS FR-3.2 附表）+ 回归锁。

func code(t *testing.T, status int, body string) Result {
	t.Helper()
	return Classify(status, http.Header{}, []byte(body))
}

// 官方码 → Kind 全表（【官方文档】wiki.agnes-ai.cn/zh-Hans/docs/code）。
func TestOfficialCodes(t *testing.T) {
	cases := []struct {
		name   string
		status int
		body   string
		want   Kind
	}{
		{"400 参数无效", 400, `{"detail":"prompt is required"}`, ErrBadRequest},
		{"401 key 无效", 401, `{"error":{"message":"Invalid API key"}}`, ErrAuthInvalid},
		{"402 配额不足", 402, `{"error":{"message":"Insufficient credits"}}`, ErrQuota},
		{"403 无模型权限", 403, `{"error":{"message":"no permission"}}`, ErrAuthScope},
		{"403 地区拦截", 403, `{"error":{"message":"IP address is restricted"}}`, ErrAuthScope},
		{"404 路径错", 404, `{"error":{"message":"Not Found"}}`, ErrRouteConfig},
		{"405 方法错", 405, `method not allowed`, ErrBadRequest},
		{"408 超时", 408, `request timeout`, ErrNetwork},
		{"409 重复提交", 409, `{"error":{"message":"task is processing"}}`, ErrConflict},
		{"413 体过大", 413, `payload too large`, ErrBadRequest},
		{"415 格式错", 415, `unsupported media type`, ErrBadRequest},
		{"422 参数越界", 422, `{"detail":"seed out of range"}`, ErrBadRequest},
		{"429 超 RPM", 429, `{"error":{"message":"Too many requests"}}`, ErrRateLimit},
		{"499 断开", 499, `client closed request`, ErrClientGone},
		{"500 尺寸 16 倍数", 500, `{"detail":"image size must be multiple of 16"}`, ErrParam500},
		{"500 尺寸 64 倍数", 500, `width must be 64`, ErrParam500},
		{"500 上游临时异常", 500, `{"error":{"message":"internal error"}}`, ErrUpstream5xx},
		{"502 网络层", 502, `bad gateway`, ErrUpstream5xx},
		{"503 模型名错", 503, `{"error":{"message":"model gpt-x not found"}}`, ErrRouteConfig},
		{"503 服务不可用", 503, `{"error":{"message":"service temporarily unavailable"}}`, ErrUpstream5xx},
		{"504 网关超时", 504, `gateway timeout`, ErrUpstream5xx},
		{"522 上游超时", 522, `connection timed out`, ErrUpstream5xx},
	}
	for _, c := range cases {
		if got := code(t, c.status, c.body).Kind; got != c.want {
			t.Errorf("%s: got %v want %v", c.name, got, c.want)
		}
	}
}

// Agnes 校验失败封套 {"detail":...} 与 OpenAI 封套 {"error":{...}} 必须同码同果 ——
// 分类器只认状态码，不认封套（设计方案 §4.3）。
func TestEnvelopeShapesEquivalent(t *testing.T) {
	a := code(t, 400, `{"detail":"size must be 720P"}`)
	b := code(t, 400, `{"error":{"message":"size must be 720P"}}`)
	if a.Kind != b.Kind || a.Kind != ErrBadRequest {
		t.Errorf("两种封套同码不同果: %v vs %v", a.Kind, b.Kind)
	}
}

// 回归锁一：429 body 里带 quota 词也必须仍是 RateLimit（D-14 的反面教训：
// 曾设想「429+额度词→硬冷却」，官方口径 402 才是额度）。
func Test429WithQuotaWordStaysRateLimit(t *testing.T) {
	r := code(t, 429, `{"error":{"message":"quota exceeded, wait 1 minute"}}`)
	if r.Kind != ErrRateLimit {
		t.Fatalf("429 被额度词带偏成 %v", r.Kind)
	}
	if r.Duration != 0 || r.HasDur {
		t.Errorf("无 Retry-After 不得伪造时长: %+v", r)
	}
}

// 回归锁二（D-12）：403 绝不产生 dead —— 标死维度的唯一来源是 401。
func Test403NeverDead(t *testing.T) {
	r := code(t, 403, `{"error":{"message":"permission denied"}}`)
	if r.Kind.CooldownDim() == DimKey && r.Kind == ErrAuthInvalid {
		t.Error("403 被当成 401 标死了")
	}
	if r.Kind.CooldownDim() == DimKey {
		t.Errorf("403 的冷却维是 %v，不允许整 key 罚（会废掉能跑其它模型的 key）", r.Kind.CooldownDim())
	}
}

// 回归锁三（D-13）：404 不换 key —— 调用方配置错，换谁都是 404。
func Test404NotRotatable(t *testing.T) {
	if code(t, 404, `not found`).Kind.Rotatable() {
		t.Error("404 竟然可换 key（v1.5 的 wild-work 口径已作废）")
	}
}

// 回归锁四：409 不重试、5xx 不换 key（放大失败）。
func TestRotatableSet(t *testing.T) {
	rot := map[Kind]bool{
		ErrRateLimit: true, ErrQuota: true, ErrAuthInvalid: true,
		ErrAuthScope: true, ErrConflict: true,
	}
	for k := Kind(0); k <= ErrNetwork; k++ {
		if k.Rotatable() != rot[k] {
			t.Errorf("%v.Rotatable()=%v want %v", k, k.Rotatable(), rot[k])
		}
	}
}

// Retry-After 两种官方写法都要吃：秒数与 HTTP-date。
func TestRetryAfter(t *testing.T) {
	h := http.Header{}
	h.Set("Retry-After", "30")
	r := Classify(429, h, nil)
	if !r.HasDur || r.Duration != 30*time.Second {
		t.Errorf("秒数形式没吃到: %+v", r)
	}
	h.Set("Retry-After", "Wed, 21 Oct 2099 07:28:00 GMT")
	if r := Classify(429, h, nil); !r.HasDur {
		t.Errorf("HTTP-date 形式没吃到: %+v", r)
	}
}

func TestContentBlockedIsFallbackOnly(t *testing.T) {
	// 4xx 兜底路径才认审核词；识别不到归 BadRequest，行为等价
	if got := code(t, 400, `{"error":{"message":"violates content policy"}}`).Kind; got != ErrContentBlocked {
		t.Errorf("审核词兜底失效: %v", got)
	}
	if got := code(t, 401, `violates content policy`).Kind; got != ErrAuthInvalid {
		t.Error("兜底词不得覆盖状态码主判据")
	}
}
