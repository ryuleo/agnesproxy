package proxy

import (
	"regexp"
	"strings"

	"agnesproxy/internal/pool"
	"agnesproxy/internal/stats"
	"agnesproxy/internal/transport"
)

// KindOf 把端点路径翻译成端点类（FR-4.4 超时矩阵、FR-3.11 冷却维度、FR-8.2 统计
// 共用这一个判据 —— 三处各写一套必然漂移）。
//
// 判据要点：**查询请求不带 /v1**（官方 `GET /agnesapi?video_id=…`），
// 所以不能只看前缀；漏判会让查询吃 120s global 而不是 30s，
// 且 429 会被错罚到 video_create 维度上。
func KindOf(method, path string, query map[string]string) pool.Endpoint {
	if isVideoPoll(method, path, query) {
		return pool.EPVideoPoll
	}
	p := strings.ToLower(path)
	switch {
	case strings.Contains(p, "/chat/completions"), strings.HasSuffix(p, "/completions"),
		strings.Contains(p, "/messages"), strings.Contains(p, "/responses"):
		return pool.EPChat
	case strings.Contains(p, "/images"), strings.Contains(p, "/images/edits"),
		strings.Contains(p, "/images/generations"):
		return pool.EPImages
	case strings.Contains(p, "/videos"), strings.Contains(p, "/video/"):
		// 查询分支已在上面走掉，这里只剩「建任务」
		return pool.EPVideoCreate
	default:
		return pool.EPOther
	}
}

// isVideoPoll 认官方查询形态：GET /agnesapi?video_id=… （或 GET /v1/videos/{id}）。
func isVideoPoll(method, path string, query map[string]string) bool {
	if strings.ToUpper(method) != "GET" && method != "" {
		return false
	}
	p := strings.ToLower(path)
	if p == "/agnesapi" {
		_, ok := query["video_id"]
		return ok
	}
	if strings.HasPrefix(p, "/v1/videos/") || strings.HasPrefix(p, "/v1/video/") {
		return true
	}
	return false
}

// StatsClass 把 pool 的端点类映射到 stats 的口径（两侧常量值必须一致，由测试锁死）。
func StatsClass(ep pool.Endpoint) stats.EndpointClass {
	return stats.EndpointClass(ep)
}

// TransportClass 同理映射到 transport 的超时档。
func TransportClass(ep pool.Endpoint) transport.Class {
	return transport.Class(ep)
}

var (
	reSeconds = regexp.MustCompile(`"seconds"\s*:\s*"?(\d+(?:\.\d+)?)"?`)
	reSize    = regexp.MustCompile(`"(?:size|resolution)"\s*:\s*"([^"]+)"`)
	reModel   = regexp.MustCompile(`"model"\s*:\s*"([^"]+)"`)
	reN       = regexp.MustCompile(`"n"\s*:\s*(\d+)`)
)

// ExtractOutput 从**请求体**取产出量口径（FR-8.6① / FR-8.7）。
// 只用于统计与预算，不改 body（C-1 透传零改写）；解析不出来就返回零值，
// 调用方不得据此记 0。
type Output struct {
	Model      string
	ReqSeconds int
	SizeTier   string
	Images     int
}

func ExtractOutput(body []byte) Output {
	var o Output
	if len(body) == 0 {
		return o
	}
	if m := reSeconds.FindSubmatch(body); m != nil {
		o.ReqSeconds = atoi(string(m[1]))
	}
	if m := reSize.FindSubmatch(body); m != nil {
		o.SizeTier = strings.ToUpper(string(m[1]))
	}
	if m := reModel.FindSubmatch(body); m != nil {
		o.Model = string(m[1])
	}
	if m := reN.FindSubmatch(body); m != nil {
		o.Images = atoi(string(m[1]))
	}
	// 张数不在这里兜 1：无 n 的默认张数属【未实证】（OQ-19），
	// proxy 改从**响应**的 data[] 长度数实际出图（更准，也不会把 chat 记成 1 张）。
	return o
}

// Result 是从**上游响应体**取到的产出与任务标识。
type Result struct {
	TaskID     string // video_id 优先（官方查询用它），否则 id / task_id
	RetSeconds int    // 返回秒（官方示例可与请求秒不等）
	SizeTier   string
	URLCount   int    // 响应里出现了几次 "url": —— images 端点当张数用，视频不得当张数
	Status     string // 视频任务状态（completed / …）
	HasURL     bool   // 顶层 url 存在 —— 官方终态判据（FR-4.12：internal_status 不可靠）
	URL        string // 顶层 url 全文（FR-14.0 门面缓存给调用方拿视频）
}

var (
	reTaskID = regexp.MustCompile(`"(?:video_id|task_id|id)"\s*:\s*"([^"]+)"`)
	reStatus = regexp.MustCompile(`"status"\s*:\s*"([^"]+)"`)
	reURLStr = regexp.MustCompile(`"url"\s*:\s*"([^"]+)"`)
	reURL    = regexp.MustCompile(`"url"\s*:\s*"http`)
)

// ExtractResult 解析响应体。解不出来就返回零值（调用方不得据此记 0）。
// 故意不用 struct 反序列化：catch-all 透传要吃的端点形状不一，
// 强类型解码会随上游加字段而变形；正则取字段 + 零改写更贴 C-1。
func ExtractResult(body []byte) Result {
	var r Result
	if len(body) == 0 {
		return r
	}
	if m := reURLStr.FindSubmatch(body); m != nil {
		r.URL = string(m[1])
	}
	// video_id 优先于 id/task_id：官方查询接口认的是 video_id
	if m := regexp.MustCompile(`"video_id"\s*:\s*"([^"]+)"`).FindSubmatch(body); m != nil {
		r.TaskID = string(m[1])
	} else if m := reTaskID.FindSubmatch(body); m != nil {
		r.TaskID = string(m[1])
	}
	if m := reSeconds.FindSubmatch(body); m != nil {
		r.RetSeconds = atoi(string(m[1]))
	}
	if m := reSize.FindSubmatch(body); m != nil {
		r.SizeTier = strings.ToUpper(string(m[1]))
	}
	if m := reStatus.FindSubmatch(body); m != nil {
		r.Status = strings.ToLower(string(m[1]))
	}
	r.HasURL = reURL.Match(body)
	// 张数：数 "url": / "b64_json": 出现次数（OpenAI 形态的 data[] 每项恰一个）。
	// 语义上叫 URLCount 而非 Images：视频响应也有 url，调用方必须只在 images 端点用它计数。
	if n := countOccurrences(body, `"url"`); n > 0 {
		r.URLCount = n
	} else if n := countOccurrences(body, `"b64_json"`); n > 0 {
		r.URLCount = n
	}
	return r
}

func countOccurrences(body []byte, token string) int {
	return strings.Count(string(body), token)
}

// Completed 是官方终态判据：status=="completed" **且**顶层有 url。
// internal_status / internal_progress 可能仍 pending/0，不得作为依据（FR-4.12）。
func (r Result) Completed() bool {
	return r.Status == "completed" && r.HasURL
}

func atoi(s string) int {
	n := 0
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c < '0' || c > '9' {
			if c == '.' {
				break
			}
			return 0
		}
		n = n*10 + int(c-'0')
	}
	return n
}
