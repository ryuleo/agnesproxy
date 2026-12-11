// Package models 拉上游的模型清单（FR-15）。
//
// 为什么要单独一个包：面板得让用户看见「这把 key 到底能调哪些模型名」。
// 此前线上实测踩过 —— 脚本里写死 agnes-2.0-flash，上游回 get_channel_failed
// 「模型暂时不可用」，代理按 C-9 原文透传，用户看到的是一句看不懂的话。
// 有清单在手，模型名是不是打错，一眼就能判。
//
// 三条纪律：
//  1. **不碰选号器**：这里只用 pool.Healthy 查健康，绝不调 pool.Pick ——
//     Pick 会刷 LastUsed，把面板点一下「刷新」变成对 LRU 的污染（真实流量
//     的轮换顺序会被观察行为改掉，这类 bug 最难查）。
//  2. **两个站分开取**：国内站 api.agnes-ai.cn 与国际站 apihub.agnes-ai.cn
//     互不相通（母本注释写死），一把 key 只能问出自己那个站的清单。
//  3. **失败也上面板**：某站取不到就把错误原文（脱敏、截断）回给前端，
//     不吞 —— 吞掉之后用户只会看到「空的」，分不清是没 key 还是没权限。
package models

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"
)

// MaxErrRunes 是回显给面板的上游错误长度上限（超了截断，附「…】」。
// 上游封套有时把整个请求体抄回来，不截断会把一张卡撑爆。
const MaxErrRunes = 200

// Entry 是一个模型。上游回的是 OpenAI 封套 {"data":[{"id","object","owned_by"}]}。
type Entry struct {
	ID      string `json:"id"`
	OwnedBy string `json:"owned_by,omitempty"`
}

// Station 是一个网关的取数结果。Error 非空表示这个站没取到。
type Station struct {
	Label   string  `json:"label"` // 国内站 / 国际站
	Host    string  `json:"host"`
	KeyID   string  `json:"key_id,omitempty"` // 用哪把号问的（id 不是秘密）
	MS      int64   `json:"ms"`
	Entries []Entry `json:"entries"`
	Error   string  `json:"error,omitempty"`
}

// CatalogEntry 是一个站的清单落盘历史（FR-15.7）。只有模型名与时刻，
// 无 key 痕迹（对齐 FR-15.5）。
type CatalogEntry struct {
	Models    []string  `json:"models"`
	FetchedAt time.Time `json:"fetched_at"`
}

// DoFunc 发一次上游请求。由调用方注入（cmd/agnesproxy 拿 transport.Clients 适配），
// 本包因此不依赖 transport，单测可以直接塞一个 httptest.Client。
type DoFunc func(req *http.Request) (*http.Response, error)

// Target 是「拿这把 key 问这个站」。
type Target struct {
	Label  string
	Host   string
	KeyID  string
	Secret string
}

// Fetch 问一个站的 /v1/models。
//
// 不带 Authorization 上游也回 200（实测），但那样问出来的清单和 key 的
// 实际权限无关 —— 用户要的是「这把号能用哪些」，所以必须带 key。
func Fetch(ctx context.Context, t Target, do DoFunc) Station {
	st := Station{Label: t.Label, Host: t.Host, KeyID: t.KeyID}
	if do == nil || t.Host == "" || t.Secret == "" {
		st.Error = "没有可用的 key"
		return st
	}
	start := time.Now()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(t.Host, "/")+"/v1/models", nil)
	if err != nil {
		st.Error = "请求构造失败: " + err.Error()
		return st
	}
	req.Header.Set("Authorization", "Bearer "+t.Secret)
	resp, err := do(req)
	if err != nil {
		st.Error = TrimErr(err.Error())
		st.MS = time.Since(start).Milliseconds()
		return st
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20)) // 1MB 兜底：清单再长也到不了
	st.MS = time.Since(start).Milliseconds()
	if resp.StatusCode != http.StatusOK {
		st.Error = fmt.Sprintf("%d %s", resp.StatusCode, TrimErr(string(body)))
		return st
	}
	st.Entries = ParseEntries(body)
	if len(st.Entries) == 0 {
		// 200 但没解析出东西：把原文前段回显，否则无从下手
		st.Error = "返回 200 但没解析出模型列表：" + TrimErr(string(body))
	}
	return st
}

// ParseEntries 解 OpenAI 封套；不是封套就按「一行一个模型名」兜底。
//
// 兜底不是偷懒：上游改格式（或中间夹了个返回 HTML 的破代理）时，
// 宁可列出看得见的内容，也不要给一个空白页。
func ParseEntries(body []byte) []Entry {
	var env struct {
		Data []Entry `json:"data"`
	}
	if err := json.Unmarshal(body, &env); err == nil && len(env.Data) > 0 {
		out := make([]Entry, 0, len(env.Data))
		for _, e := range env.Data {
			if e.ID = strings.TrimSpace(e.ID); e.ID != "" {
				out = append(out, e)
			}
		}
		sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
		return out
	}
	var arr []Entry
	if err := json.Unmarshal(body, &arr); err == nil && len(arr) > 0 {
		sort.Slice(arr, func(i, j int) bool { return arr[i].ID < arr[j].ID })
		return arr
	}
	return nil
}

// TrimErr 压掉换行并按 rune 截断（中文错误按字节切会切出乱码）。
func TrimErr(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	r := []rune(s)
	if len(r) > MaxErrRunes {
		return string(r[:MaxErrRunes]) + "…"
	}
	return s
}
