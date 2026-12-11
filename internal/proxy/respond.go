package proxy

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
)

// ConfigError 是装配/配置层面的错误（不是上游错误，不该被重试或换 key）。
// 以前想放 transport 包，但它语义上是 proxy 的装配问题，就留在这里。
type ConfigError struct{ Msg string }

func (e *ConfigError) Error() string { return "proxy 配置错误: " + e.Msg }

// proxyErrorBody 是本地错误的统一封套。code 给面板/脚本做机器判定，
// hint 给人看（写进面板失败日志与日志文件）。代理自己的错误码都以
// proxy_ 开头，与上游错误码天然区分（C-9：上游错误绝不包装成这个形状）。
type proxyErrorBody struct {
	Error string `json:"error"`
	Code  string `json:"code"`
	Hint  string `json:"hint,omitempty"`
}

func writeProxyError(w http.ResponseWriter, status int, code, hint string, retryable bool) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	if retryable {
		// 本地排队超时这类过一会儿就能好的，给个软指引
		w.Header().Set("Retry-After", "2")
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(proxyErrorBody{
		Error: "agnes-proxy local error", Code: code, Hint: hint,
	})
}

// readBody 读请求体并限长。返回 tooBig=true 时已经写过响应。
func (h *Handler) readBody(w http.ResponseWriter, r *http.Request) (body []byte, tooBig bool) {
	max := h.d.MaxBody
	if max <= 0 {
		max = 32 << 20
	}
	if r.Body == nil {
		return nil, false
	}
	defer r.Body.Close()
	// LimitReader 多读 1 字节：拿得到就知道是真超限，而不是刚好等于上限。
	buf, err := io.ReadAll(io.LimitReader(r.Body, max+1))
	if err != nil {
		writeProxyError(w, http.StatusBadRequest, "proxy_body_read_error",
			"读请求体失败: "+err.Error(), false)
		return nil, true
	}
	if int64(len(buf)) > max {
		writeProxyError(w, http.StatusRequestEntityTooLarge, "proxy_body_too_large",
			fmt.Sprintf("请求体超过上限 %d 字节（FR-4.8）", max), false)
		return nil, true
	}
	return buf, false
}
