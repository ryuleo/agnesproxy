package admin

import (
	"fmt"
	"net/http"
	"strings"
)

// handleHelp 输出「给 agent 读」的接入说明（纯文本 markdown 子集，浏览器直接显示、
// curl 直接拿得到）。
//
// 为什么要这一页：接代理的往往不是人而是另一个 agent/脚本 —— 它需要的不是面板上
// 那几个按钮，而是「base_url 填什么、key 怎么填、视频怎么轮询、429 要不要自己重试」
// 这几条确定答案。让人去读 README 或者翻源码都不现实。
//
// 内容纪律：**只写公开事实，绝不回显任何 key 片段**（连掩码也不给——说明页是无登录
// 可读的，局域网档下别的机器也能拉到）。
func (s *Server) handleHelp(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	fmt.Fprint(w, s.helpText(r))
}

func (s *Server) helpText(r *http.Request) string {
	base := "http://" + r.Host
	var b strings.Builder
	b.WriteString("# AgnesProxy 接入说明\n\n")
	b.WriteString("本机（或本网）跑着一个 Agnes AI 的本地代理。你把请求发给这个代理，它负责挑 key、\n")
	b.WriteString("在限流时换 key、记账；你不必也不应该自己管 Agnes 的 API key。\n\n")

	b.WriteString("## 一句话接入\n\n")
	fmt.Fprintf(&b, "把 OpenAI 兼容客户端的 `base_url` 指到  `%s/v1`  ，`api_key` 填 `sk-proxy`（任意非空字符串）——\n", base)
	b.WriteString("代理会用池子里的真 key 覆盖 `Authorization` 头，你填的值会被丢弃。\n\n")
	b.WriteString("## api_key 到底填什么\n\n")
	b.WriteString("**填 `sk-proxy`。** 很多客户端/agent 框架不允许 api_key 为空（构造时就报错），\n")
	b.WriteString("所以别留空也别删这个字段，随便给个非空字符串就行，它的值对结果没有任何影响。\n\n")
	b.WriteString("两种都行：\n\n")
	b.WriteString("- `api_key=\"sk-proxy\"` → 推荐（所有客户端都能接受）\n")
	b.WriteString("- 干脆不带 `Authorization` 头 → 代理也照常工作（实测 `GET /v1/models` 两种都回 200），\n")
	b.WriteString("  但部分框架在校验阶段就会拒绝空 key，所以实际还是建议填上。\n\n")
	b.WriteString("不用也不要向本代理提供真的 Agnes key —— 真 key 放在代理这一侧，\n")
	b.WriteString("调用方拿不到也不需要它（这正是这个代理存在的意义）。\n\n")

	b.WriteString("```bash\n")
	fmt.Fprintf(&b, "curl %s/v1/chat/completions \\\n", base)
	b.WriteString("  -H 'Content-Type: application/json' \\\n")
	b.WriteString("  -H 'Authorization: Bearer sk-proxy' \\\n")
	b.WriteString("  -d '{\"model\":\"agnes-2.5-flash\",\"messages\":[{\"role\":\"user\",\"content\":\"你好\"}]}'\n")
	b.WriteString("```\n\n")

	b.WriteString("```python\n")
	b.WriteString("from openai import OpenAI\n")
	fmt.Fprintf(&b, "client = OpenAI(base_url=\"%s/v1\", api_key=\"sk-proxy\")\n", base)
	b.WriteString("r = client.chat.completions.create(model=\"agnes-2.5-flash\",\n")
	b.WriteString("                                  messages=[{\"role\": \"user\", \"content\": \"你好\"}])\n")
	b.WriteString("print(r.choices[0].message.content)\n")
	b.WriteString("```\n\n")

	b.WriteString("## 端点\n\n")
	b.WriteString("`/v1/*` 是 catch-all：**原样转发**到 Agnes 网关（路径、查询串、请求体、响应体都不改写）。常用：\n\n")
	b.WriteString("| 用途 | 方法 | 路径 | 备注 |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	b.WriteString("| 文本对话 | POST | `/v1/chat/completions` | 支持 `stream:true`（SSE 原样透传） |\n")
	b.WriteString("| 图片生成 | POST | `/v1/images/generations` | 必填 `model`/`prompt`/`size`；`size` 用档位 `1K`/`2K`/`3K`/`4K`（**图片尺寸须为 16 的倍数**，否则上游 500）；`response_format` 要放在 `extra_body` 里 |\n")
	b.WriteString("| 视频创建 | POST | `/v1/videos` | 必填 `model`/`prompt`/`mode`；`mode` 取 `text`/`keyframe`/`reference`；`seconds` 是**字符串** `\"4\"`–`\"12\"`，默认 `\"5\"`；`size` 档位 `720P`/`1080P`/`1K`/`2K`；`aspect_ratio` 支持 `16:9`（默认）/`21:9`/`4:3`/`1:1`/`3:4`/`9:16`；`n` 固定 1 |\n")
	b.WriteString("| 视频查询 | GET | `/agnesapi?video_id=<id>&model_name=<model>` | **不带 `/v1`**（官方形态）；也认 `/v1/videos/<id>` |\n\n")
	b.WriteString("视频模式补充（官方 agnes-video-25-flash 文档）：\n\n")
	b.WriteString("- `keyframe` 模式：`first_frame` / `last_frame` 至少提供一个；\n")
	b.WriteString("- `reference` 模式：`images` 最多 5 张、`audios` 最多 3 段，**不支持 `videos`**（传了会报错）；\n")
	b.WriteString("- 创建响应里的 `id`/`task_id` 是任务 ID，**查询参数用 `video_id`**；不带 `model_name` 的纯 `video_id` 查询只对 `mode:\"text\"` 任务有效，其余模式必须带；\n")
	b.WriteString("- **视频尺寸须为 64 的倍数**（不符会上游 500）。\n\n")
	b.WriteString("视频是异步的：创建拿到 `video_id` 后自己轮询查询接口，间隔 1–2 秒；429 就退避（上限 30s）；**总时长超过 60 分钟就放弃**（代理对超龄任务会直接返回 410 终态）；\n")
	b.WriteString("终态判据是 `status == \"completed\"`（或 `failed`）**且顶层有 `url`**（`internal_status`/`progress` 不可信，官方文档明确要求忽略）。\n\n")

	// 推荐模型（用户 2026-11-01：help 里希望加推荐模型——图像和视频都推荐 2.5-flash）。
	// 写「当前推荐」而不是硬编码全量清单：可用集合随官方变动，权威是面板的模型清单页。
	b.WriteString("## 推荐模型\n\n")
	b.WriteString("| 用途 | 推荐 | 说明 |\n")
	b.WriteString("| --- | --- | --- |\n")
	b.WriteString("| 文本对话 | `agnes-2.5-flash` | 快且便宜，文本任务首选 |\n")
	b.WriteString("| 图片生成 | `agnes-image-2.5-flash` | 当前官方限时免费（现价 ¥0），size 用 1K/2K/3K/4K 档 |\n")
	b.WriteString("| 视频生成 | `agnes-video-2.5-flash` | size 只能用 720P/1080P/1K/2K 档位；seconds 必须是字符串 |\n")
	b.WriteString("完整可用清单以面板「设置 → 模型清单」实时拉取为准（两站可用集合不同）。\n\n")

	// 反馈通道（FR-16，用户 2026-11-01：agent 发现奇怪问题可以提交便签给维护者）。
	b.WriteString("## 反馈通道（遇到奇怪问题？）\n\n")
	b.WriteString("发现响应内容不符、时延异常、或任何说不通的现象？发一条便签给维护者（代理会自动附上技术现场）：\n\n")
	fmt.Fprintf(&b, "POST %s/feedback/submit  body: {\"note\":\"一句话描述问题\"}\n\n", base)
	b.WriteString("维护者定时在面板查看。不要在反馈里放 key 明文。\n\n")

	b.WriteString("## 代理替你做了什么（可以依赖的行为）\n\n")
	b.WriteString("- **换 key**：遇到限流（429）/额度（402）/key 失效（401）时自动换下一把重试；顺序是面板里 key 的先后。\n")
	b.WriteString("- **不重复计费**：图片/视频这类非幂等接口**不会自动重试** 5xx 或读超时——这类错误会原样回给你，重试与否由你决定。\n")
	b.WriteString("- **错误原样透传**：池子用尽时回的是上游原文与状态码，不做二次包装；`X-Request-Id` 会原样回显便于对账。\n")
	b.WriteString("- **超时**：对话 60s、图片 180s、建视频 60s、查视频 30s、其它 120s；流式响应不设总超时。\n")
	b.WriteString("- **模型名**：视频查询可以省略 `model_name`，代理会按亲和表补上并回一个 `X-Proxy-Notice` 提示头。\n\n")

	b.WriteString("## 日志怎么看（每次调用一行）\n\n")
	b.WriteString("成功/失败/拒绝各一行，字段自描述，直接 grep：\n\n```\n成功 <路径> key=<key短id> model=<模型> HTTP <码> <耗时> 尝试=<次数> 换号=<把数> req=<请求id>[ task=<任务id>][ 结算任务=<任务id> 秒=<秒>]\n失败 <路径> key=<key短id> model=<模型> kind=<类别> HTTP <码> <耗时> 尝试=<次数> 换号=<把数> req=<请求id>\n```\n\n")
	b.WriteString("- `req=` 与响应头 `X-Request-Id` 一致；`task=` 是视频任务号；「结算任务=… 秒=N」只在轮询到 completed 时出现。\n")
	b.WriteString("- 代轮询只写状态翻转：`[代轮询] 任务 … 终态 completed 秒=N`、`查询限流，退避 30s`、`建单号暂不可用（冷却/标死），顺延重查`（只报一次）。\n")
	b.WriteString("- 文件按天滚动：数据目录 `logs\\agnes-proxy-YYYY-MM-DD.log`；面板「日志」卡显示同一份的最近若干行。\n\n")

	// 错误码速查（FR-9.17）：让 agent 不用猜就能自决——429 该退避、404 该改模型名、
	// 5xx 建单类已被代理换号重试过。语义权威 internal/classify/classify.go，
	// 改分类必须同步本表与面板失败日志卡的速查（internal/ui/static/index.html）。
	b.WriteString("## 错误码速查（你收到的状态码意味着什么）\n\n")
	b.WriteString("| 码 | 含义 | 代理已做的事 | 你该做什么 |\n")
	b.WriteString("| --- | --- | --- | --- |\n")
	b.WriteString("| 400 / 422 | 调用方参数错（图片尺寸不是 16 的倍数、视频 `seconds` 传数字而非字符串等） | 不换号（换谁都再 400），原文透传 | 按 `detail` 修参数；模型名对照上表 |\n")
	b.WriteString("| 401 | key 无效/过期/已删除 | 标死该号并自动换下一把 | 无需处理；若全标死面板会显示 |\n")
	b.WriteString("| 402 | 额度不足（5 小时窗口耗尽或余额不够） | 该号冷却 5 小时并换号 | 等窗口重置即可 |\n")
	b.WriteString("| 403 | 权限受限（模型未订阅/档位/IP 地区） | 换号，但不标死（可能误杀） | 换模型或换账号 |\n")
	b.WriteString("| 404 | 路径或模型名不存在 | 不换号（换谁都 404） | 模型名对照上表，逐字核对 |\n")
	b.WriteString("| 429 | 该号本分钟 RPM 打满 | 冷却 60s（有 `Retry-After` 则从其值）并换号 | 视频类 RPM 极小（2–5/min），放慢建单节奏 |\n")
	b.WriteString("| 409 / 413 / 499 | 任务冲突 / 请求体超 32MB / 调用方取消 | 原样透传 | 相应调整请求 |\n")
	b.WriteString("| 5xx | 上游故障或拥堵 | 图片/视频建单已自动换号重试（带 `task_id` 的响应不重放，防重复扣费）；文本原样透传 | 连片 503 时放慢或稍后再试 |\n")
	b.WriteString("| network | DNS/TLS/超时，连不上上游 | 按官方口径换备用网关重试 | 检查本机网络 |\n")
	b.WriteString("| 502 `proxy_no_available_key` | 健康池为空（全在冷却/标死/停用） | 代理自产错误体 | 等冷却恢复，或补 key |\n\n")
	b.WriteString("完整官方错误码表（含 405/408/415/431/520/522/524 等本代理少见的码）：\n")
	b.WriteString("https://www.agnes-ai.cn/zh-Hans/docs/code\n\n")

	// v0.2.64（用户：「知道多少把 key 没啥意义」）：撤 key 池计数——agent 关心的是
	// 「我的请求会不会被代理接住」，这不是一个数字能回答的（冷却/过滤都在动态变），
	// 列出来只添噪音。运行档位信息保留（局域网档的登录提示是行为差异，必须知道）。
	if s.d.Exposed != nil && s.d.Exposed() {
		b.WriteString("## 运行档位\n\n- **局域网档**：写接口需要登录。先 `POST /login {\"password\":\"<管理密码>\"}` 拿会话 cookie，\n")
		b.WriteString("  后续请求带上它（`curl -c/-b`）。读接口（本页、`/status`、`/stats`）无需登录。\n\n")
	} else {
		b.WriteString("## 运行档位\n\n- **本机档**（只听 127.0.0.1、免登录）：所有接口直接调。\n\n")
	}
	fmt.Fprintf(&b, "- 管理与排障：`GET %s/status`（健康概览）、`GET %s/stats`（用量与花费快照）\n", base, base)
	b.WriteString("- 人用的面板：")
	fmt.Fprintf(&b, "`%s/`\n\n", base)

	// 官方文档链接（用户 2026-11-13：需要附官方链接；已核对 wiki.agnes-ai.cn 索引）。
	b.WriteString("## 官方文档（权威，遇到本页没覆盖的问题去这里）\n\n")
	b.WriteString("| 主题 | 链接 |\n")
	b.WriteString("| --- | --- |\n")
	b.WriteString("| 文档首页 | https://www.agnes-ai.cn/zh-Hans/docs/ |\n")
	b.WriteString("| 快速开始 | https://wiki.agnes-ai.cn/zh-Hans/docs/quickstart.md |\n")
	b.WriteString("| 常见错误码（全量） | https://wiki.agnes-ai.cn/zh-Hans/docs/code.md |\n")
	b.WriteString("| 模型定价 | https://wiki.agnes-ai.cn/zh-Hans/docs/pricing.md |\n")
	b.WriteString("| 订阅计划 | https://wiki.agnes-ai.cn/zh-Hans/docs/tokenplan.md |\n")
	b.WriteString("| 常见问题 | https://wiki.agnes-ai.cn/zh-Hans/docs/faqs.md |\n")
	b.WriteString("| 完整文档索引（agent 可抓取） | https://wiki.agnes-ai.cn/llms.txt |\n\n")
	b.WriteString("各模型页（参数表/请求示例/模式说明）都在索引里，如 `agnes-video-25-flash.md`、`agnes-image-25-flash.md`。\n")
	return b.String()
}
