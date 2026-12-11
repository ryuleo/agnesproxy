package models

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"agnesproxy/internal/keys"
	"agnesproxy/internal/pool"
)

const envJSON = `{"object":"list","data":[
  {"id":"agnes-video-2.5-flash","object":"model","owned_by":"agnes"},
  {"id":"agnes-2.5-flash","object":"model","owned_by":"agnes"},
  {"id":"agnes-image-2.5-flash","object":"model","owned_by":"agnes"}]}`

func TestParseEntriesEnvelopeSorted(t *testing.T) {
	got := ParseEntries([]byte(envJSON))
	if len(got) != 3 {
		t.Fatalf("want 3 entries, got %d", len(got))
	}
	// 必须按 id 排序 —— 上游回的顺序经常和权限无关，排序后面板 diff 才稳定
	if got[0].ID != "agnes-2.5-flash" || got[2].ID != "agnes-video-2.5-flash" {
		t.Fatalf("not sorted: %v", got)
	}
	if got[0].OwnedBy != "agnes" {
		t.Fatalf("owned_by lost: %+v", got[0])
	}
}

func TestParseEntriesFallbacks(t *testing.T) {
	// 裸数组也认（OpenAI 老网关的变体）
	if got := ParseEntries([]byte(`[{"id":"m2"},{"id":"m1"}]`)); len(got) != 2 || got[0].ID != "m1" {
		t.Fatalf("array fallback: %v", got)
	}
	// 全都不是 ⇒ nil（Fetch 会把原文回显成 Error）
	if got := ParseEntries([]byte(`<html>bad gateway</html>`)); got != nil {
		t.Fatalf("garbage should be nil, got %v", got)
	}
	// 空行/空白 id 要被丢掉
	if got := ParseEntries([]byte(`{"data":[{"id":"  "},{"id":"ok"}]}`)); len(got) != 1 || got[0].ID != "ok" {
		t.Fatalf("blank id should drop: %v", got)
	}
}

func TestTrimErrByRune(t *testing.T) {
	long := strings.Repeat("模", MaxErrRunes+10)
	got := TrimErr(long)
	if got == "" || !strings.HasSuffix(got, "…") {
		t.Fatalf("should truncate with ellipsis")
	}
	if n := len([]rune(strings.TrimSuffix(got, "…"))); n != MaxErrRunes {
		t.Fatalf("want %d runes, got %d", MaxErrRunes, n)
	}
	if got := TrimErr("a\n b\t c "); got != "a b c" {
		t.Fatalf("whitespace: %q", got)
	}
}

func TestFetchGuards(t *testing.T) {
	// 没有 key / 没有 host / 没有 do ⇒ 明确报错，而不是拿 401 去糊弄用户
	for i, tg := range []Target{
		{Label: "x"},
		{Label: "x", Host: "https://h", Secret: "k"},
		{Label: "x", Host: "https://h", Secret: "k", KeyID: "id"}, // do=nil
	} {
		st := Fetch(context.Background(), tg, nil)
		if st.Error == "" {
			t.Fatalf("case %d: want error", i)
		}
	}
}

func TestFetchUpstreamShapes(t *testing.T) {
	ok := DoFunc(func(r *http.Request) (*http.Response, error) {
		return resp(http.StatusOK, envJSON), nil
	})
	st := Fetch(context.Background(), Target{Label: "国际站", Host: "https://apihub.agnes-ai.cn", KeyID: "abc", Secret: "sk-test"}, ok)
	if st.Error != "" || len(st.Entries) != 3 || st.MS < 0 {
		t.Fatalf("ok path: %+v", st)
	}
	if st.Host != "https://apihub.agnes-ai.cn" || st.KeyID != "abc" {
		t.Fatalf("echo fields: %+v", st)
	}

	// 上游 401：原文回显（带截断），用户能看到是哪把号的权限问题
	unauth := DoFunc(func(r *http.Request) (*http.Response, error) {
		if r.Header.Get("Authorization") != "Bearer k" {
			t.Fatalf("Authorization header missing")
		}
		return resp(http.StatusUnauthorized, `{"detail":"无效的 API 密钥"}`), nil
	})
	st = Fetch(context.Background(), Target{Label: "x", Host: "https://h", Secret: "k"}, unauth)
	if !strings.Contains(st.Error, "401") || !strings.Contains(st.Error, "无效的 API 密钥") {
		t.Fatalf("401 passthrough: %q", st.Error)
	}

	// 传输层失败：错误也要上来（不许吞）
	netfail := DoFunc(func(r *http.Request) (*http.Response, error) { return nil, errors.New("dial tcp: refused") })
	st = Fetch(context.Background(), Target{Label: "x", Host: "https://h", Secret: "k"}, netfail)
	if !strings.Contains(st.Error, "dial tcp") {
		t.Fatalf("net error: %q", st.Error)
	}

	// 200 但不是清单：原文回显，不给空白页
	weird := DoFunc(func(r *http.Request) (*http.Response, error) { return resp(http.StatusOK, "<html>hi</html>"), nil })
	st = Fetch(context.Background(), Target{Label: "x", Host: "https://h", Secret: "k"}, weird)
	if !strings.Contains(st.Error, "没解析出模型列表") || !strings.Contains(st.Error, "<html>") {
		t.Fatalf("weird 200: %q", st.Error)
	}
}

// --- Targets ---

type fakeKeys struct{ ks []keys.Key }

func (f fakeKeys) Keys() []keys.Key { return f.ks }

type fakeHealth struct{ ok map[string]bool }

func (f fakeHealth) Healthy(id string, _ pool.Endpoint, _ string) bool { return f.ok[id] }

func TestTargetsPicksHealthyPerStation(t *testing.T) {
	kp := fakeKeys{ks: []keys.Key{
		{ID: "cn-cool", Host: "https://api.agnes-ai.cn", Secret: "k1"},
		{ID: "cn-ok", Host: "https://api.agnes-ai.cn", Secret: "k2"},
		{ID: "intl-ok", Host: "https://apihub.agnes-ai.cn", Secret: "k3"},
	}}
	h := fakeHealth{ok: map[string]bool{"cn-ok": true, "intl-ok": true}}
	got := Targets(kp, h)
	if len(got) != 2 {
		t.Fatalf("want 2 stations, got %+v", got)
	}
	by := map[string]Target{}
	for _, tg := range got {
		by[tg.Label] = tg
	}
	if by["国内站"].KeyID != "cn-ok" {
		t.Fatalf("should prefer healthy cn key: %+v", by["国内站"])
	}
	if by["国际站"].KeyID != "intl-ok" || by["国际站"].Secret != "k3" {
		t.Fatalf("intl: %+v", by["国际站"])
	}
}

func TestTargetsSkipsDisabledAndFallsBackToCooled(t *testing.T) {
	// 健康的那把被停用了 ⇒ 不准拿停用的号去问（用户注释掉的号 ≠ 意见征求同意）
	// 只剩冷却的 ⇒ 仍拿第一把，让上游自己说为什么
	kp := fakeKeys{ks: []keys.Key{
		{ID: "a-ok-but-disabled", Host: "https://api.agnes-ai.cn", Secret: "k1", Disabled: true},
		{ID: "a-cool", Host: "https://api.agnes-ai.cn", Secret: "k2"},
	}}
	h := fakeHealth{ok: map[string]bool{"a-ok-but-disabled": true}}
	got := Targets(kp, h)
	if len(got) != 1 || got[0].KeyID != "a-cool" {
		t.Fatalf("want cooled fallback, got %+v", got)
	}

	// 全部停用 ⇒ 不发请求（Secret 空 ⇒ Aggregator 回「没有可用的 key」）
	kp2 := fakeKeys{ks: []keys.Key{{ID: "d", Host: "https://api.agnes-ai.cn", Secret: "k", Disabled: true}}}
	got = Targets(kp2, h)
	if len(got) != 1 || got[0].Secret != "" {
		t.Fatalf("all disabled should yield empty secret: %+v", got)
	}
}

// --- Aggregator ---

func TestAggregatorCachesPerStation(t *testing.T) {
	// 各站是**并发**问的（一个站挂了不拖慢另一个），所以这张计数表必须加锁 ——
	// 不加锁这里会被 -race 抓到（第一版就是这么炸的，正好证明并发分支真的在跑）。
	var cmu sync.Mutex
	calls := map[string]int{}
	do := DoFunc(func(r *http.Request) (*http.Response, error) {
		cmu.Lock()
		calls[r.URL.Host]++
		cmu.Unlock()
		return resp(http.StatusOK, envJSON), nil
	})
	agg := NewAggregator()
	tg := []Target{
		{Label: "国际站", Host: "https://apihub.agnes-ai.cn", KeyID: "k", Secret: "sk"},
		{Label: "国内站", Host: "https://api.agnes-ai.cn", KeyID: "j", Secret: "cp"},
	}
	for i := 0; i < 3; i++ {
		out := agg.Get(context.Background(), tg, do, false)
		if len(out) != 2 || out[0].Error != "" {
			t.Fatalf("round %d: %+v", i, out)
		}
	}
	if calls["apihub.agnes-ai.cn"] != 1 || calls["api.agnes-ai.cn"] != 1 {
		t.Fatalf("cache should absorb repeats: %v", calls)
	}

	// fresh=true 绕开缓存
	agg.Get(context.Background(), tg, do, true)
	if calls["apihub.agnes-ai.cn"] != 2 {
		t.Fatalf("fresh should refetch: %v", calls)
	}

	// 优先号变了（key 冷却换了把号）⇒ 指纹变化触发重取
	tg[0].KeyID = "k2"
	agg.Get(context.Background(), tg, do, false)
	if calls["apihub.agnes-ai.cn"] != 3 {
		t.Fatalf("sig change should refetch: %v", calls)
	}

	// TTL 过期也会重取
	agg.Drop()
	agg.Get(context.Background(), tg, do, false)
	if calls["apihub.agnes-ai.cn"] != 4 {
		t.Fatalf("Drop should clear cache: %v", calls)
	}
}

func TestAggregatorEmptySecretIsError(t *testing.T) {
	agg := NewAggregator()
	out := agg.Get(context.Background(), []Target{{Label: "国内站"}}, nil, false)
	if len(out) != 1 || out[0].Error == "" || !strings.Contains(out[0].Error, "没有可用的 key") {
		t.Fatalf("want friendly error, got %+v", out)
	}
}

func TestAggregatorStaleAfterTTL(t *testing.T) {
	// 时间相关逻辑只用 Drop/fresh 控制；这里锁 TTL 常量语义：60s 内复用
	if CacheTTL != 60*time.Second {
		t.Fatalf("CacheTTL changed: %v — 检查面板提示文案是否同步", CacheTTL)
	}
}

func TestTargetsNilLister(t *testing.T) {
	if got := Targets(nil, nil); got != nil {
		t.Fatalf("nil lister should give nil, got %+v", got)
	}
}

// resp 是测试假上游的便捷构造。
func resp(code int, body string) *http.Response {
	return &http.Response{
		StatusCode: code,
		Body:       io.NopCloser(strings.NewReader(body)),
		Header:     http.Header{},
	}
}

var _ = fmt.Sprintf // keep fmt imported for future debugging helpers
