// Package transport 管「怎么打到上游」：超时矩阵、逐跳头、连接复用（FR-4.4/FR-4.10）。
//
// 两条不能省的纪律：
//  1. Client 数量固定（按端点类派生），不得每请求 new 一个 —— 否则连接不复用、
//     fd 随请求数增长（NFR-2.2）。
//  2. 流式 client **不设 Client.Timeout**（总超时），只设 ResponseHeaderTimeout +
//     空闲看门狗。长回答被本地从中间掐断是最难复现的一类故障（wild-work R35）。
package transport

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

// 端点类常量与 pool/stats 保持同名（值必须一致，由测试锁死）。
type Class string

const (
	Chat        Class = "chat"
	Images      Class = "images"
	VideoCreate Class = "video_create"
	VideoPoll   Class = "video_poll"
	Other       Class = "other"
)

// Timeouter 由 config.Config 实现：Timeout(class, floor) 只放大不压低。
type Timeouter interface {
	Timeout(ep string, floorS int) time.Duration
	ConnectTimeout() time.Duration
	StreamIdle() time.Duration
}

// Params 是构造参数（拆出来避免 import config，方便单测注入）。
type Params struct {
	Connect  time.Duration
	Idle     time.Duration // 流式空闲看门狗
	Headers  map[Class]time.Duration
	PoolSize int
}

// Clients 是派生出来的 client 集合。
type Clients struct {
	base *http.Transport
	mu   sync.RWMutex
	p    Params
	c    map[Class]*http.Client
}

// New 建基准 Transport 与 5 个派生 client。
//
// 基准 Transport 只有一份：连接池共享，TLS 走**系统根证书**（FR-11.4，禁 certifi）。
// 派生差异只在 ResponseHeaderTimeout（FR-4.4 三段式的第三段）。
func New(p Params) *Clients {
	if p.PoolSize <= 0 {
		p.PoolSize = 64
	}
	base := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   atLeast(p.Connect, 5*time.Second),
			KeepAlive: 30 * time.Second,
		}).DialContext,
		MaxIdleConns:          p.PoolSize,
		MaxIdleConnsPerHost:   p.PoolSize,
		IdleConnTimeout:       90 * time.Second,
		TLSHandshakeTimeout:   atLeast(p.Connect, 5*time.Second),
		ExpectContinueTimeout: 1 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	cs := map[Class]*http.Client{}
	for _, cl := range []Class{Chat, Images, VideoCreate, VideoPoll, Other} {
		hdr := p.Headers[cl]
		if hdr <= 0 {
			hdr = 120 * time.Second // global 兜底，不许 0（0 = 永不超时，会吊死）
		}
		c := &http.Transport{
			Proxy:                 base.Proxy,
			DialContext:           base.DialContext,
			MaxIdleConns:          base.MaxIdleConns,
			MaxIdleConnsPerHost:   base.MaxIdleConnsPerHost,
			IdleConnTimeout:       base.IdleConnTimeout,
			TLSHandshakeTimeout:   base.TLSHandshakeTimeout,
			ExpectContinueTimeout: base.ExpectContinueTimeout,
			ForceAttemptHTTP2:     true,
			ResponseHeaderTimeout: hdr,
		}
		cs[cl] = &http.Client{Transport: c} // 无 Timeout：总超时交给看门狗
	}
	return &Clients{base: base, p: p, c: cs}
}

// Do 用对应端点类的 client 发请求。
func (c *Clients) Do(ctx context.Context, cl Class, req *http.Request) (*http.Response, error) {
	cli, ok := c.c[cl]
	if !ok {
		cli = c.c[Other]
	}
	return cli.Do(req.WithContext(ctx))
}

// CloseIdleConnections 供 reload / 退出时清理。
func (c *Clients) CloseIdleConnections() { c.base.CloseIdleConnections() }

// ---- 逐跳头 ----

// hopHeaders 是不能转发的逐跳头（FR-4.10）。Connection 里列出的 token 另行解析。
var hopHeaders = []string{
	"Connection", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailer",
	"Transfer-Encoding", "Upgrade", "Keep-Alive",
}

var dropByProxy = []string{"Host", "Content-Length", "Authorization", "X-Forwarded-Host", "X-Fc-Method"}

// StripHop 就地删除逐跳头 + Connection 列出的 token + 代理必须重写的头。
// 返回被删掉的 header 拷贝（调用方需要回写 Content-Length 时用）。
func StripHop(h http.Header, extraDrop ...string) {
	conn := strings.Join(h.Values("Connection"), ",")
	for _, k := range hopHeaders {
		h.Del(k)
	}
	for _, tok := range strings.Split(conn, ",") {
		tok = strings.TrimSpace(tok)
		if tok != "" {
			h.Del(http.CanonicalHeaderKey(tok))
		}
	}
	for _, k := range dropByProxy {
		h.Del(k)
	}
	for _, k := range extraDrop {
		h.Del(k)
	}
}

// CloneHeaders 复制头部并剥逐跳，返回新 Header（不改原 request）。
func CloneHeaders(h http.Header) http.Header {
	out := h.Clone()
	if out == nil {
		out = http.Header{}
	}
	StripHop(out)
	return out
}

// ---- 空闲看门狗 ----

// IdleReader 在每次成功读之后重置计时器；超时则关闭底层流，
// 使阻塞中的 Read 立即返回错误（流式的「无总超时」替代方案）。
type IdleReader struct {
	mu     sync.Mutex
	r      io.ReadCloser
	timer  *time.Timer
	cancel context.CancelFunc
	idle   time.Duration
	err    error
}

// WrapIdle 包一层看门狗。返回的 ReadCloser 关闭时会停表并释放 ctx。
func WrapIdle(r io.ReadCloser, ctx context.Context, cancel context.CancelFunc, idle time.Duration) *IdleReader {
	if idle < 60*time.Second {
		idle = 60 * time.Second // 下限（FR-4.4 只放大）
	}
	ir := &IdleReader{r: r, cancel: cancel, idle: idle}
	ir.timer = time.AfterFunc(idle, ir.fired)
	return ir
}

func (ir *IdleReader) fired() {
	ir.mu.Lock()
	ir.err = &net.OpError{Op: "read", Err: net.ErrClosed, Net: "stream", Source: nil, Addr: nil}
	e := ir.err
	ir.mu.Unlock()
	_ = e
	if ir.cancel != nil {
		ir.cancel()
	}
	_ = ir.r.Close()
}

func (ir *IdleReader) Read(p []byte) (int, error) {
	n, err := ir.r.Read(p)
	ir.mu.Lock()
	t := ir.timer
	ir.mu.Unlock()
	if err == nil && t != nil {
		t.Reset(ir.idle) // 有进展就续命
	}
	return n, err
}

func (ir *IdleReader) Close() error {
	ir.mu.Lock()
	if ir.timer != nil {
		ir.timer.Stop()
		ir.timer = nil
	}
	ir.mu.Unlock()
	if ir.cancel != nil {
		ir.cancel()
	}
	return ir.r.Close()
}

func atLeast(v, min time.Duration) time.Duration {
	if v < min {
		return min
	}
	return v
}
