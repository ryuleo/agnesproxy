# Agnes 本地代理（AgnesProxy）— 软件设计方案

> 与 [REQUIREMENTS.md](REQUIREMENTS.md) 配套；逐版本演进见 [CHANGELOG.md](CHANGELOG.md)。

| 项 | 内容 |
|---|---|
| 文档版本 | 与代码 **0.2.86** 同步（历史版本见 CHANGELOG） |
| 日期 | 2026-12-11 |
| 实现语言 | Go 1.25+，`CGO_ENABLED=0`，标准库 `net/http` |
| 直接复用（MIT, rockswang / wild-work） | `internal/systray` 封装思路与像素图标、`internal/platform` Windows 层、`cmd/genicon`、hostguard/session 模式、CI 交叉编译配方。搬运处保留原版权声明 |
| 模块路径 | `module agnesproxy`，仓库根即 `agnesproxy/` |
| 交付物 | `AgnesProxy.exe`（单文件，内嵌 UI/图标）+ zip + `go test -race` 套件 |
| 本文范围 | v1（FR-1~FR-13）的落地设计；FR-14（门面 API，v2）只写「插槽」§12，不实现 |

---

## 1. 设计目标与约束回顾

三条不可动摇的形态约束决定了全部设计（SRS §4/§5）：

1. **单二进制、零运行库**：目标机不装 Python/VC++/DLL；UI 与图标内嵌。
2. **常驻托盘、无窗口**：双击即用、双击即停，进程生命周期由托盘与 `/shutdown` 控制。
3. **纯透传优先**：代理只做「选 key + 失败处理 + 统计」，不碰请求/响应内容（FR-4/C-9），v2 门面另立前缀。

核心设计原则（来自 wild-work 生产教训，落成 SRS 约束 C-7~C-12）：

- **健康判据只有一个函数**，所有选 key 路径（轮换、亲和、指定 id）都必须经过它。
- **错误必须先类型化**，轮换循环只消费 `Kind`，不解析字符串。
- **惩罚要分维度**：key 级 / 模型级 / 不惩罚（单 key 池）。
- **透传优先于包装**：上游错误原文给客户端，代理只对自产失败负责。
- **发布版没有能力，开发版不落盘**（构建标签 + 环境变量两层互补）。

---

## 2. 进程与部署视图

```
AgnesProxy.exe（单进程）
├─ goroutine: HTTP Server  127.0.0.1:8787
│   ├─ hostGuard → recover → accessLog → authz → mux
│   ├─ 管理路由（先注册，C-3）：/ /status /stats /keys /revive /cooldown /shutdown /reveal /login /logout /wake /logs
│   └─ catch-all：/{path...}  → 转发器（轮换 + SSE + 超时矩阵）
├─ goroutine: 定时器（state 落盘 30s / dead 探活 10min / 跨日滚动）
├─ goroutine: 托盘消息循环（energye/systray，回调一律转 goroutine）
└─ 主 goroutine：等退出信号（托盘 Quit / SIGINT / /shutdown）→ 优雅停机序列
```

数据目录（`APP_DIR = filepath.Dir(os.Executable())`，不可写则回退 `%LOCALAPPDATA%\AgnesProxy`）：

```
key.txt            唯一真源（人工编辑，FR-1）
state.json         落盘副本（内存为权威，C-5）
facade.json        v2 预留（FR-14.9），v1 不读
logs/proxy.log     按天轮转，保留 14 天（FR-12.3）
logs/instance.lock 单实例锁 + 内部唤醒密钥（FR-6.7）
logs/selftest.json 自检结果（FR-11.5）
```

---

## 3. 包结构与依赖方向

```
cmd/agnesproxy/    main.go  lifecycle.go  tray_actions.go  selftest.go
cmd/genicon/       main.go                 # PNG → icon.ico/trayicon.ico（FR-11.11）
internal/config/   config.go               # 默认值 + 环境变量 + --flag
internal/keys/     parse.go  rules.go      # FR-1（解析 + 入池规则）
internal/pool/     pool.go  health.go  cooldown.go  affinity.go   # FR-2/5/6
internal/classify/ kind.go  agnes.go       # FR-3.1~3.3（纯函数，可独立测）
internal/transport/ client.go  timeout.go  # FR-4.4 三段式、FR-4.10 逐跳头
internal/proxy/    handler.go  rotate.go  sse.go   # FR-3/4 主循环
internal/stats/    stats.go  ring.go  faillog.go   # FR-8
internal/store/    state.go  atomic.go              # FR-6.2/C-10/C-11
internal/admin/    api.go  session.go  hostguard.go # FR-9/10/13.9~13.11
internal/ui/       embed.go  + web/{index.html,app.js,style.css}
internal/tray/     tray.go  icons.go  quit.go       # FR-13.1~13.8
internal/platform/ platform_windows.go  platform_other.go  # build tag（开发期可在非 Windows 跑测试）
```

依赖单向：`cmd → {admin,proxy,tray} → {pool,classify,transport,stats,store,keys} → {config}`。
`proxy` 不 import `admin`；`pool` 不 import `proxy`；`classify` 只依赖标准库（**分类器必须是纯函数**，方便表驱动测试与 v2 复用）。

---

## 4. 关键数据结构

### 4.1 keys（`internal/keys/parse.go`）

```go
type Key struct {
    ID     string // sha256(secret)[:16]，跨重启稳定的标识（FR-6.3）
    Secret string // 明文，仅存内存，禁止落盘/进日志（NFR-4.6）
    Host   string // 归一化后的绝对 URL（含协议，FR-1.1）
    Tier   Tier   // TierPaid(cpk-) | TierFree(sk-)
    Line   int    // key.txt 行号，供 warning 定位
}

// 与旧脚本 _agnes_keys_master.py 完全同源的解析规则
func ParseFile(path string) (keys []Key, warnings []Warning, err error)
func Allowed(secret, host string) bool   // cpk- 全收；sk- 仅 apihub.agnes-ai.*；未知前缀拒绝
```

解析纪律（FR-1.2）：`strings.TrimSpace` → 空行/`#` 开头跳过 → `strings.Partition(line, "@")` → **若行尾仍含 `#`，整行拒绝并记 warning**（旧脚本会把行内注释拼进 host 造出非法 URL，这条规则同时防住我们自己）。host 无协议时补 `https://`。

### 4.2 pool（`internal/pool/pool.go`）

```go
type CoolKind int
const (CoolNone CoolKind = iota; CoolSoft; CoolHard; CoolErr; CoolModel)

type Status struct {
    Disabled       bool
    DisabledReason string            // 恒 "manual"（FR-6.1：机器不得写此字段）
    Dead           bool
    DeadReason     string
    DeadAt         time.Time         // 探活锚点：一经写入不被后续失败刷新（FR-3.5）
    CoolUntil      time.Time
    CoolKind       CoolKind
    CoolReason     string
    ModelCool      map[string]time.Time // (model → until)，FR-3.11
    Concurrent     int                  // 实时，不落盘
}

// C-7：唯一健康判据。任何选 key 入口都必须走它（含 affinity / 指定 id）。
func (s *Status) Healthy(now time.Time) bool {
    return !s.Disabled && !s.Dead && now.After(s.CoolUntil)
}
func (s *Status) HealthyForModel(model string, now time.Time) bool {
    return s.Healthy(now) && now.After(s.ModelCool[model])
}

type Pool struct {
    mu     sync.Mutex
    byID   map[string]*entry
    order  []string   // key.txt 原序，保证轮询可复现（测试要确定性）
    now    func() time.Time // 注入时钟（NFR-3.2）
}

func (p *Pool) Pick(model string, exclude map[string]bool) (*Key, bool)
func (p *Pool) PickByID(id string, model string) (*Key, bool)      // 也过 HealthyForModel
func (p *Pool) Penalize(id string, k classify.Kind, o PenaltyOpts) // 分类 → 惩罚的唯一映射点
func (p *Pool) Revive(id string) / Disable(id string, on bool) / Coerce(id string, d time.Duration)
func (p *Pool) HealthyCount() (n, total int)                        // 托盘 tooltip（FR-13.2）
```

选择算法（FR-2.2/2.3，一次 `Pick` 内完成）：

```
候选 = {e | e.HealthyForModel(model, now) && !exclude[e.ID]}
若候选为空 → (nil,false)
排序（三级，稳定）：Tier 付费优先 → Concurrent 少优先 → order 下标（轮询游标）
命中后 e.Concurrent++（由调用方 defer 递减）
```

**单 key 池保护（C-8）**：`Penalize` 入口先判 `p.HealthyCount().total <= 1` → 直接返回不写冷却/标死，仅记录（FR-2.7）。这条判据必须写在 `Penalize` 内部，不允许散在调用方。

### 4.3 classify（`internal/classify/kind.go`）
```go
type Kind int
const (
    KindNone Kind = iota
    AuthInvalid      // 401 key 不正确/过期/属其他账户 → 换 key + 标死
    AuthScope        // 403 无模型权限/订阅未生效/IP·地区受限 → 换 key ≤1 次，不标死
    RateLimit        // 429 超 RPM（轮询过频也触发）      → 换 key + (key,端点类) 软冷却
    Quota            // 402 余额或套餐配额不足            → 换 key + key 硬冷却 5h
    Upstream5xx      // 500/502/503/504/520/522/524       → 不换 key，透传
    Param500         // 500 且 body 指尺寸（图 16/视频 64 倍数）→ 不换，透传（属调用方参数）
    BadRequest       // 400/413/415/422/431               → 不换不罚，透传
    Conflict         // 409 重复提交/任务已在处理          → 不换不罚，且绝不自动重试
    ClientGone       // 499 / 客户端断开                  → 不计失败桶，只归零并发
    RouteConfigError // 404 地址/Base URL/模型名错、/v1 重复；503 首因模型名 → 不换不罚，透传
    ContentBlocked   // 内容审核（官方无专属码，推断）      → 不换不罚，透传
    Network          // 408 + 传输层失败（连接/DNS/TLS/读超时）→ 幂等可换一次，不罚 key
)
func (k Kind) Rotatable() bool   // 只含 AuthInvalid/AuthScope/RateLimit/Quota（+ Network∧幂等）
func (k Kind) CooldownDim() Dim  // DimKey / DimKeyEndpoint / DimKeyModel / DimNone —— 罚哪一维由表决定
```

```go
// 纯函数。状态码是唯一主判据；body 只用来填 reason 与兜底，不参与核心分类。
// 依据：Agnes 校验失败返回 {"detail":"size must be 720P"}，与 OpenAI {"error":{...}} 封套不同形，
// 且中国站/国际站文案不保证一致 —— 依赖文案的分类器会随上游改版静默失效。
func Classify(status int, hdr http.Header, body []byte) Kind
```

判定顺序（FR-3.3，写死在 `Classify` 顶部注释 + 表驱动单测锁死，**先码后文**）：

```
1. status == 429                        → RateLimit        （即使 body 含 "quota" 字样也不得升级为 Quota）
2. status == 402                        → Quota
3. status == 401                        → AuthInvalid
4. status == 403                        → AuthScope
5. status >= 500                        → Upstream5xx（body 命中尺寸关键词则细分 Param500）
6. status == 409                        → Conflict
7. status == 404                        → RouteConfigError
8. status in (400,413,415,422,431,405)  → BadRequest
9. status == 408 / 传输层 err 非空       → Network
10. 其余 4xx                            → BadRequest（未知一律不罚 key）
```

`agnes.go` 仅保留 `sizeMarkers`（尺寸类关键词，用于 `Upstream5xx → Param500` 细分）与 `contentBlockedMarkers`（推断，OQ-14 未实证前**不作为分类依据**，只进 reason）。**回归锁**：单测必须覆盖「403 不产生 dead」「404 不换 key」两条 v1.6 改判，防实现被改回旧逻辑。
### 4.4 惩罚映射（`internal/pool/cooldown.go`）
| Kind | 换 key | 惩罚维度 | 默认时长 | 官方依据 |
|---|---|---|---|---|
| AuthInvalid(401) | 是 | key → `Dead`，记 `dead_reason`/`dead_at` | ∞（探活恢复） | 401 成因全是 key 本身 |
| AuthScope(403) | 是（≤1 次） | **无** | — | 成因含「IP/地区/网络来源被安全规则拦截」，标死属误杀且不可人工恢复 |
| RateLimit(429) | 是 | `(key, 端点类)` 软冷却 | `Retry-After` 或 60s | 官方「等待 1 分钟后重试」 |
| Quota(402) | 是 | key 硬冷却 | **18000s（5h，对齐 5 小时窗口）** | 官方「等待窗口重置 / 充值生效」 |
| Upstream5xx / Param500 | **否** | 无 | — | 官方「稍后重试」；Param500 属调用方参数 |
| Conflict(409) | 否 | 无 | — | 官方「避免短时间内重复提交」——**自动重试会加剧** |
| ClientGone(499) | 否 | 无（不计失败桶） | — | 客户端自己断的 |
| RouteConfigError(404) | **否** | 无 | — | **v1.6 改判**（v1.5 依参考实现判「换 key + 模型级冷却」作废） |
| BadRequest / ContentBlocked | 否 | 无 | — | — |
| Network(408) | 视幂等 | 无 | — | 不罚抖动 |

模型级冷却 `CoolModel[model]` 保留给**v2 门面**与「同一 key 某模型未开通」场景；v1 新增 `(key, 端点类)` 维度：`chat | images | video_create | video_poll | other`。理由（官方 RPM 表）：视频档只有 2–5 次/分钟，若按 key 级冷却，一次视频 429 会把同 key 的文本能力一并冻掉 60s。
### 4.5 affinity（`internal/pool/affinity.go`，FR-5）
```go
type affEntry struct {
    keyID string
    model string   // FR-5.4：查询 URL 必须带 model_name，纯 video_id 只对 mode=text 有效
    at    time.Time
}
type Affinity struct {
    mu sync.Mutex
    m  map[string]affEntry // key: "video:<videoID>"
    ttl time.Duration      // 24h
    cap int                // 1000，超限按最旧淘汰
    persist bool           // OQ-1 若「跨 key 不可查」→ true，落 state.json
}
func (a *Affinity) Bind(taskID, keyID, model string)
func (a *Affinity) Lookup(taskID string) (affEntry, bool) // 命中后仍必须交 Pool.PickByID 判健康（C-7）
func (a *Affinity) Release(taskID string)                 // 任务进终态即释放（FR-5.6）
```

绑定来源：`POST /v1/videos`（及 `/v1/video/**`）成功响应里取 **`video_id`**（官方字段；`id`/`task_id` 亦为任务 ID，实测后收敛为一个），连同**请求体里的 `model`** 一起存表。识别查询请求：`GET` 且 path 为 `/agnesapi` 且 query 含 `video_id` → 命中表则粘 key，并**在转发前确保 `model_name` 存在**（缺失则用表中 model 补齐 + 回 `X-Proxy-Notice`，FR-5.4）。**未知 `video_id` 不新建映射**（避免任意 GET 变粘性请求）。注意查询路径**不带 `/v1`**，catch-all 透传天然覆盖，无需特殊路由；但 `classifyEndpoint` 必须把它归入 `video_poll` 端点类（FR-4.12）。
### 4.6 stats（`internal/stats/stats.go`，FR-8）
```go
type Row struct {
    ReqID, KeyID, Endpoint, Model string
    Class   EndpointClass
    Status  int; Kind classify.Kind
    Ms      int64; Attempts int; RotationFrom []string
    Facade  bool; TS time.Time
    // 产出量（FR-8.6/8.7）
    ReqSeconds, RetSeconds int      // 视频：请求秒 / 返回秒（-1 = 未知，渲染「—」，禁记 0）
    SecEstimated bool               // 返回秒取不到时用请求秒兜底并标估算
    InputSeconds int                // 输入视频秒数（官方计费含此项）
    SizeTier string                 // "720P"|"1080P"|"1K"|"2K" | 图片 "1K".."4K"
    Images int                      // 出图张数
}
type Engine struct {
    mu sync.Mutex
    perKey map[string]*KeyCount   // 含 byEndpoint/byModel/seconds{req,ret,input}/imagesByTier/costEst
    byEndpoint, byModel map[string]int
    secDay  DaySeconds            // 今日秒数与估算金额（跨日随 rollDayLocked 清零）
    secTotal DaySeconds           // 累计（落盘，schema 只增）
    ring [60]MinutePoint; failLog [100]FailEntry; version int
}
func (e *Engine) Apply(r Row)
func (e *Engine) SettleVideo(taskID string, retSeconds int, tier string) // 轮询到终态时二次结算
```

**秒数是两阶段的**（这是与调用次数统计最不一样的一点）：建任务时 `Apply` 记 `ReqSeconds`（请求体 `seconds`，字符串转 int）+ `SizeTier` + `InputSeconds`；此时**不结算金额**。`video_poll` 响应命中 `status=="completed"` 时，`proxy` 解析顶层 `seconds`/`size` 调 `SettleVideo` 记 `RetSeconds` 并按官方公式算 `costEst = (RetSeconds + InputSeconds) × 档位单价`。**官方示例请求 `"5"`、响应 `"4"` 二者可不等**，故金额一律以返回口径为准，`RetSeconds` 取不到时保留 `ReqSeconds` 并置 `SecEstimated=true`（FR-8.5：面板显示「—」或带「估算」标记，绝不当 0）。

其余规则：`Apply` 只在请求结束时调用一次（FR-3.9），失败 key 的中间态用 `RotationFrom` 单独累加失败桶，客户端侧行按最终状态记，避免「A 号 429 → B 号 200」被记成整请求 429。缺失字段序列化 `null`，前端渲染「—」。单价表进配置（`pricing.video_per_second_cny`，逐条标 `source:"官方文档 pricing@2026-10-29"`），`agnes-video-2.5-flash` 现价 0 → 面板显示 ¥0 且注明「限时免费，以平台公告为准」。
## 5. 请求生命周期（转发路径）

```
1  hostGuard(Host 必须环回，否则 421；空 Host 拒)         FR-10.5
2  accessLog: 生成/透传 req_id（X-Request-Id）            FR-12.2
3  if path ∈ 管理前缀 → 交给 admin（永不进转发）           C-3
4  全局并发闸门：semaphore(64)，排队 60s → 503 proxy_queue_timeout   FR-7.2
5  body 读取：http.MaxBytesReader(默认 32MB，可配 8~1024MB)         FR-4.8
6  endpointClass = classifyEndpoint(path, body) // chat|images|video_create|video_poll|other|stream
     // video_poll 判据：GET && path==/agnesapi && query 有 video_id（非 /v1）→ 归此类   FR-4.12
     // 秒数/尺寸从 body 提前提取（建任务类）；亲和补 model_name（查询类）
   timeoutProfile = config.Timeouts[endpointClass]  // 只放大不压低          FR-4.4
7  tried := map[string]bool{}; limit := Pool.HealthyCount().n（进入时快照）  FR-3.7
   for attempt := 0; attempt < limit; attempt++ {
       k, ok := pickFor(endpoint, tried)            // 先查 affinity（过健康判据）
       if !ok { break }
       upReq := buildRequest(r, k)                  // 剥逐跳头、注入 Bearer、重写 Content-Length
       upResp := client(endpointClass).Do(upReq)    // 分类 client + idle watchdog
       switch classify(...) {
       case OK:  streamOrCopy(w, upResp); Pool.Release(k); stats.Apply(最终成功行); return
       default:  Penalize(k, Kind); tried[k.ID]=true
                 if !Kind.Rotatable() → 透传原文并 return               FR-3.8/C-9
                 if firstByteWritten → 只能断流 return                  FR-3.10
                 recordMidAttemptFailure(k, Kind)                        FR-3.9
       }
   }
8  耗尽/池空：有 lastUpstream → 原文透传（状态码+body+Retry-After）；否则 502 proxy_no_available_key
9  defer：Pool.Release(k)（并发计数归零）、semaphore 释放、idle watchdog 停止
```

### 5.1 首字节闸门（`internal/proxy/gate.go`）

`gateWriter` 包装 `http.ResponseWriter`，记录 `wrote bool`：

- 上游响应**先读完状态码与头部**，body 首块（或 4xx/5xx 的完整错误体）就绪后才决定是否写客户端。
- `wrote == true` 后禁止 `WriteHeader`/禁止换 key，出错只能 `Close()` 断流 + 记日志。
- 若分类判定要报错但已写过 SSE 头：走 `resetForError()` 清掉 `Content-Type: text/event-stream` / `Cache-Control: no-store` 等再写错误响应（FR-4.5）——因此 SSE 头必须集中在一个 `applySSEHeaders()` 里写，禁止散写。

### 5.2 超时三段式（`internal/transport/`）

- 共享一个基准 `http.Transport`（连接池、`IdleConnTimeout`、`ForceAttemptHTTP2`），派生 4 个 client，差异只在 `ResponseHeaderTimeout`：chat 60s / images 180s / video 建任务 60s / 查询 30s（FR-4.4）。`Transport` 复制用 `base.Clone()`。
- **流式 client 不设 `Client.Timeout`**（否则长回答被从中间掐断），改由 `idle watchdog`：`ctx, cancel := context.WithCancel(...)`，每次 `Read` 成功后 `timer.Reset(90s)`。
- `config` 层做「只放大不压低」：`effective = max(profile[key], minAllowed[key])`，`minAllowed` 是内置下限表（表驱动测试锁死）。
- `Client` 数量固定为 4，避免为每请求建 client（连接复用 & 无 fd 泄漏，NFR-2.2）。

### 5.3 逐跳头（`internal/transport/request.go`）

`cloneHeaders()` 丢弃 `Connection`（及其列出的 token）、`Keep-Alive`、`Proxy-Authenticate/Authorization`、`TE`、`Trailer`、`Transfer-Encoding`、`Upgrade`、`Host`、`Content-Length`、`Authorization`，然后按 C-4 重新注入必要项。

---

## 6. 管理面设计（`internal/admin`）

### 6.1 路由（Go 1.22+ 方法模式，全部先于 catch-all 注册）

| 方法 路径 | 鉴权 | 说明 |
|---|---|---|
| `GET /` `/static/*` | 见 6.3 | 单页 UI（`go:embed`），`Cache-Control: no-cache`（FR-4.11） |
| `GET /status` `/stats` | 本机免登录（FR-13.13），**不含明文 key** | 面板与 curl 排障 |
| `POST /login` `POST /logout` | — | 令牌换会话 |
| `GET/POST /keys` `PATCH/DELETE /keys/{id}` | 登录 | 写 `key.txt`（C-2）+ 立即 reload 生效 |
| `POST /revive/{id}` `/cooldown/{id}` `/shutdown` | 登录 | 运维动作（FR-10.4；`/reload` 已于 v1.73 撤除） |
| `GET /reveal/{id}` | 登录 | 单条明文 key，一次交互（FR-9.5） |
| `GET /logs/tail` | 登录 | 最近 500 行（FR-9.10，只读尾部） |
| `POST /wake` | 内部密钥（见 6.4） | 第二进程唤醒：签发新令牌并返回 URL |

### 6.2 会话与令牌（`session.go`，FR-13.9~13.11）

```go
type Token struct{ Hash [32]byte; Exp time.Time }             // 服务端只存哈希
type Session struct{ Hash [32]byte; IssuedAt, ExpiresAt, LastSeen time.Time; IP string }
func (s *Store) IssueToken() (plain string, ttl time.Duration) // crypto/rand 32B，5min
func (s *Store) ExchangeToken(plain, ip string) (*Session, bool)
func (s *Store) Valid(cookieValue, ip string) bool            // 命中即滚动续期（12h）
func (s *Store) noteFail(ip string) bool                       // 按 IP 限速：10/min
```

- 令牌由 `POST /wake`（第二进程唤醒）或托盘唤起链接直接带入；**每次唤起签发新令牌并作废上一个**（FR-13.3），5 分钟内可多次兑换（FR-13.10）。v1.74 起不再写 `logs/token.txt`，面板也不提供手动粘贴入口。
- Cookie：`HttpOnly; SameSite=Strict; Path=/`，`Secure` 不加（本机 http）。
- `Origin` 校验：所有写方法要求 `Origin` 为空或属环回，否则 403（与 6.4 Host 校验互补）。
- 预留字段 `adminPassBrief`（`sha256("agnesproxy:"+pass)[:8]`）：若将来引入管理密码（OQ-17），改密即吊销全部旧会话，本期恒空。

### 6.3 鉴权分级（FR-13.13）

`authz(next)`：写方法 + `/reveal` + `/logs/tail` → 必须有会话；`GET /status` `/stats` → 允许无会话（面板首屏与 curl 可用，但响应结构里不含 key 明文与令牌）。

### 6.4 Host 守卫与单实例（`hostguard.go` + `platform/lock.go`）

```go
func hostGuard(inner http.Handler) http.Handler
// 允许：localhost / 127.0.0.1 / [::1]（SplitHostPort + Trim "[]" + 小写）
// 拒绝：其他 Host、空 Host（HTTP/1.0）→ 421 + 日志「拒绝非环回 Host 的请求（疑似 DNS rebinding）」
```

威胁模型写进注释：**DNS rebinding 下浏览器视角是同源**，CORS/`CrossOriginProtection` 无效，只能校 Host（wild-work 实证）。

单实例（FR-6.7/13.7）：启动时以 `O_CREATE|O_EXCL` + 内容 `{pid, port, secret(hex 32B), started}` 争 `logs/instance.lock`；已存在则
1. 探测 `GET http://127.0.0.1:<port>/status` 判活；
2. 活着 → `POST /wake`（带 `X-Internal-Auth: <secret>`）→ 拿 URL → `platform.OpenURL` → `exit 0`；
3. 死了（陈旧锁）→ 抢占重写锁继续启动。

`/wake` 只允许环回 Host；secret 来自锁文件（0600），因此不需要会话登录，也不违反 FR-13.13（它不暴露数据，只签发令牌给本机进程）。**这是 v1 必须自己设计的部分（wild-work 没有）**。

### 6.5 优雅停机（FR-13.5 / FR-9.6 / `--selftest`）

```
signal(shutdown) →
  1) srv.SetKeepAlivesEnabled(false) + 停止接收（net.Listener 关闭）
  2) srv.Shutdown(ctx, 2s)                     // 在途最多等 2s
  3) store.FlushNow()                          // state.json 落盘
  4) tray.Quit(3s)                             // 摘图标：NIM_DELETE 由消息循环执行，等回收
     └ 超时 → 记 warning 继续（不留僵尸图标等待）
  5) 释放锁文件、cancel watchdog、logger.Sync
  6) os.Exit(0)
```

第 4 步顺序不可调换：**先摘托盘图标再退进程**，否则 Windows 通知区域残留幽灵图标直到鼠标划过（wild-work 注释实录）。`/shutdown` 走同一条 `signal(shutdown)`，不另写一套。

---

## 7. 托盘与平台层

### 7.1 托盘（`internal/tray`，FR-13）

封装自有 API（底层 `github.com/energye/systray`）：

```go
type Actions struct{ OpenUI, OpenLog, Quit func() }
func Run(icon []byte, tooltip string, a Actions)      // 非阻塞；内部起消息循环
func SetTooltip(s string)                             // 「AgnesProxy · 健康 key N/M · 今日 X 次」
func SetWarning(on bool)                              // 全挂切警示图标（FR-13.2）
func Quit(timeout time.Duration) bool                 // 等 doneCh（NIM_DELETE 完成）
```

纪律（全部有 wild-work 生产先例）：

- 三个菜单项回调 + 单击 + 双击一律 `go act.X()`——**消息循环线程绝不阻塞**。
- 菜单恰好三项：打开主界面 / 查看日志 / 退出（FR-13.4）。
- **菜单图标不用 emoji**：Win32 菜单走 GDI，不支持 COLR 彩色字体，emoji 会变单色轮廓或豆腐块；改用 16×16 `*image.RGBA` 手绘像素画 → `menuIconICO()` 现场拼 `ICONDIR`（type=1、count=1、16×16、32bpp、偏移 6+16）零资产文件，并有逐像素测试锁死图形语义。
- 双击/单击 → `platform.OpenURL("http://127.0.0.1:<port>/?t=<令牌>")`；**必须先去抖**（Windows 一次双击会发 2 次 LBUTTONUP + 1 次 DBLCLK，见 §7.1.1 第 2 条），去抖后再取令牌。
- 退出 → `platform.AskYesNo` 二次确认 → `signal(shutdown)` → `tray.Quit(3s)`。
- 初始化失败：**实测库不 panic**（`initInstance` 失败只 `log.Printf` 后 return，`onReady` 不触发）⇒ 判据改为「3s 内 `onReady` 未触发」，记 warning、**不退出**，降级无托盘（FR-13.8）。`defer recover()` 保留但只能兜住我们自己的代码。
- explorer 重启广播 → 重新注册图标（FR-13.6）：**库内已实现**（`wndProc` 的 `wmTaskbarCreated` 分支直接 `nid.add()`），我们只需实测确认，不另写监听。

### 7.1.1 M0 实测校正【真机 2026-10-29，probe 源码 `spike/trayprobe/main.go`】

探针：`CGO_ENABLED=0` 构建 console 与 `-H windowsgui` 两个版本，均在本机跑通（explorer 在跑、真通知区域）。
**启动到 `onReady` 36ms**（`18:18:31.459` 起 → `18:18:31.495`），`SetTooltip` 连改 6 次生效，
`SetIcon` 切警示图标生效，`systray.Quit()` 后 `onExit` → `Run()` 返回 → 进程干净退出（无残留进程）。

**库的真实 API**（v1.0.3，之前按参考实现的封装形状写的签名全部作废）：

```go
func Run(onReady, onExit func())                     // 阻塞直到消息循环结束；不是 Run(icon, tooltip, Actions)
func Register(onReady func(), onExit func())          // 不自带循环
func RunWithExternalLoop(...) (start, end func())     // nativeStart 内部 go 循环 —— Windows 上跨线程泵消息有风险，不用
func SetIcon(iconBytes []byte)                        // .ico 字节
func SetTooltip(tooltip string)                        // Windows 有效
func SetTitle(title string)                            // Windows 上是【空实现】，别拿它当 tooltip
func SetOnClick(fn func(menu IMenu)) / SetOnDClick / SetOnRClick
func AddMenuItem(title, tooltip string) *MenuItem      // 另有 AddMenuItemCheckbox / AddSeparator / ResetMenu
func (item *MenuItem) Click(fn func()) / SetIcon([]byte) / SetTitle / Show / Hide / Check ...
func Quit()                                            // quitOnce：重复调用安全
type IMenu interface { ShowMenu() error }
func SetDClickTimeMinInterval(value int64)              // 默认 500 —— 【只在 darwin/unix 生效，Windows 不认】
```

五条必须写进实现的实测结论：

1. **托盘初始化失败不 panic**。`registerSystray()` 里 `initInstance()` 失败只 `log.Printf("systray error: unable to init instance: %s")` 然后 return，`systrayReady` 永不触发。
   ⇒ 参考实现那套 `defer recover()` 在 Windows 上【抓不到任何东西】。我们的判据改为：**`onReady` 在 N 秒（默认 3s）内没触发即判托盘不可用**，记 warning、走无托盘降级（FR-13.8），并**把标准库 `log` 的输出接到我们的日志文件**（否则库的错误只打到 stderr，而 `-H windowsgui` 下 stderr 根本没人看）。
2. **一次双击 = `OnClick` ×2 + `OnDClick` ×1，整串跨 229ms**【真机实测 21:36:18.500/`.607`/`.729`，日志 `spike/trayprobe` + 用户点击】。`wndProc` 直接分发 `WM_LBUTTONUP` / `WM_LBUTTONDBLCLK`，`SetDClickTimeMinInterval` 在 Windows 代码里未被引用。实测未去抖时 `openUI` 被调 **4 次**（双击 3 次 + 菜单 1 次）。
   ⇒ 去抖窗口定 **400ms**（= 实测串 229ms × 1.7 余量；v1.2 拍脑袋的 600ms 偏保守，会把「快速两次独立单击」也合成一次）。**且令牌签发必须在去抖之后**，否则一次双击产生 3 个 URL、前两个标签页的令牌被后一个作废 ⇒ 停在登录页（FR-13.3/13.10）。
   ⇒ 单击+双击都唤出面板（FR-13.3）时，**去抖必须我们自己做**（建议 600ms 窗口内只认一次唤出）。更狠的是：若每次唤出都「签发新令牌并作废上一个」，双击会产生两个 URL，**第一个标签页拿到的令牌已被作废 → 停在登录页**。修法二选一并写进测试：去抖后再签令牌；或令牌在 5 分钟兑换窗口内**可重复兑换**（FR-13.10 本就是多次兑换，作废只应发生在成功换取会话 cookie 之后且 URL 相同）。
3. **`runtime.LockOSThread()` 必须在 `systray.Run` 之前调用**（探针里就是这么做的）。`GetMessage` 只泵**调用线程**的队列，而 Go 调度器可能把 goroutine 迁到别的线程；窗口由 `initInstance` 创建，一旦消息循环换了线程，托盘消息（含 `WM_COMMAND`、`TaskbarCreated`）就再也收不到 —— 表现为「图标在、点了没反应」。参考实现没有加这一句，属潜在缺陷，我们不要照抄。
4. **图标字节会落到临时文件**。`SetIcon` / `MenuItem.SetIcon` 都走 `iconBytesToFilePath()` → `os.TempDir()/systray_temp_icon_<md5(bytes)>`（`0644`），再由 `LoadImage` 从路径加载。实测跑两次留下 6 个小文件。
   ⇒ ①图标内容必须是**非敏感**的（我们只有像素画，满足 FR-12 零明文 key 落盘）；②图标字节要稳定（按内容 md5 命名，稳定才不会反复写文件）；③`-H windowsgui` 下 TEMP 不可写时图标会静默失败（库只 `log.Printf`）—— 降级判据同第 1 条，且面板仍可用来唤起。**这条推翻了 v1.1「零文件落地」的说法，SRS FR-12 需同步改为「除图标临时缓存文件外零明文落盘」。**
5. **右键菜单走库默认即可**【实测】：不设 `SetOnRClick` 时库自己 `ShowMenu()`；探针显式设了 `SetOnRClick` 并在回调里调 `menu.ShowMenu()`，Win10 22H2 返回 `err=<nil>`，三项菜单（文字 + 像素图标 + 点击回调）全部正常 ⇒ **FR-13.4 无需自绘菜单**。注意 `ShowMenu()` 内部已做 `GetCursorPos` + `SetForegroundWindow` + `TrackPopupMenu(TPM_BOTTOMALIGN)`。
6. **explorer 重启自动重注册已在库内实现**：`wndProc` 有 `case t.wmTaskbarCreated: t.nid.add()`。FR-13.6 **无需自己监听广播**，只需实测确认（见 M0 手工项）。
7. **手工包 ICO：`ICONDIRENTRY` 前四字段是 BYTE 不是 WORD**（真机踩过，见 D-18）。`bWidth/bHeight/bColorCount/bReserved` 各占 **1 字节**，之后才是 `wPlanes/wBitCount`（WORD）与 `dwBytesInRes/dwImageOffset`（DWORD），条目合计恰好 16 字节。探针里误用 uint16 写前四字段 ⇒ 条目变 18 字节、`dwImageOffset=22` 指到头部中段 ⇒ `LoadImage` 返回 NULL 且 **`GetLastError()` 未复位**，库侧只报 `unable to set icon: The operation completed successfully.`（极易误读成「成功」）。**判据：`SetIcon` 之后必须确认句柄非 0，`NIM_ADD` 成功 ≠ 图标可见** —— 实测改成 `WriteByte` 后，同一份 PNG-in-ICO 立即加载成功。另：临时文件**无扩展名**（`systray_temp_icon_<md5>`）**不影响** `LoadImage`（实测加 `.ico` 后缀同结果），wild-work `systray.go:140-143` 把失败归因于「裸 PNG 没有 ICO 容器」，方向对但没写到字段宽度这一层。

**优雅退出链路【真机实测】**：菜单点「退出」`21:36:38.619` → `onExit`（NIM_DELETE 已执行）`21:36:38.641` → `Run() returned` `.646` → 进程退出 `.647`，**21ms** 完成，无残留进程；事后溢出区按钮数从 24 回落到 16（此前 `taskkill /F` 造的幽灵图标随面板刷新被系统清掉）。⇒ FR-13.5 的 3s 超时是纯兜底，正常路径 2 个数量级富余；同时反证「强杀 = 幽灵图标」。

### 7.1.2 我们自己的封装层 API（`internal/tray`，隔离库差异）

```go
type Actions struct{ OpenUI, OpenLog, Quit func() }
func Run(icon, warn []byte, tooltip string, a Actions) error  // 内部 goroutine 起 systray.Run；3s 内无 onReady → 返回错误（不退出进程）
func SetTooltip(s string)
func SetWarning(on bool)
func Quit(timeout time.Duration) bool                          // systray.Quit() + 等 doneCh
```

`Run` 内部顺序：`runtime.LockOSThread()` → `systray.Run(onReady, onExit)` → `onReady` 里 `SetIcon`+`SetTooltip`+`ResetMenu`+三个 `AddMenuItem`（各配 16×16 像素 ICO）+ 四个回调一律 `go`；单击/双击先过 600ms 去抖。


### 7.2 平台层（`internal/platform`，build tag 拆分）

```go
//go:build windows  → platform_windows.go
func OpenURL(u string) error      // rundll32 url.dll,FileProtocolHandler <u>
func Notify(title, msg string)    // balloon tip
func AskYesNo(title, msg string) bool
func InfoBox(title, msg string)   // MessageBoxW（bind 失败等致命错误，FR-11.6）
func OpenWithDefault(p string)    // 查看日志
func SetAutostart(on bool) error  // HKCU\...\CurrentVersion\Run = "<exe>" --autostart
func AutostartEnabled() bool
//platform_other.go：全部实现为打印日志 + 返回 nil，保证 go test 跨平台可跑
```

---

## 8. 持久化（`internal/store`）

- **原子写**：写 `<path>.tmp` → `File.Sync()` → `os.Rename`（同目录）。状态变更立即写（C-11），计数脏标记 30s 合并写（FR-6.2）。
- **单写者 goroutine**：`Flusher` 收 `tick` 与 `flushNow` 信号，避免多 goroutine 争抢文件。
- **schema 只增**（C-10）：`state.json` `version: 2`；读旧文件缺字段取默认；解析失败 → 备份 `.corrupt` + 空状态启动（FR-12.4）。
- **零明文 key**（NFR-4.6）：`state.json` 只存 `sha256(key)[:16]` + alias（前 12 位）+ host + tier。

`key.txt` 写回（面板 CRUD）：以「内存 key 列表 + 编辑动作」重建整文件，**保持原行序与未知行不吞**；提交回来的字段若匹配脱敏正则 `^.{12}\*{4}.{4}$` → 视为未改动，保留原 secret（FR-9.4，防洗值）。

---

## 9. 并发模型与锁序

- `Pool.mu` / `Engine.mu` / `Store.mu` 三把锁，**全局顺序：Pool → Stats → Store**，禁止反向（`Penalize` 内先改 Pool 再触发落盘信号）。
- 转发路径不持锁做 I/O：`Pick` 只返回 key 指针并递增计数，上游请求在锁外。
- 所有计数递减用 `defer`（FR-7.3）；并发正确性由 `go test -race` 锁死（NFR-3.1）。
- 客户端断开：`r.Context().Done()` → 取消上游请求 → watchdog 退出 → `defer` 归零并发（FR-4.7）。
- 定时器统一 `time.Ticker` + 一个 `scheduler` goroutine（探活 10min、落盘 30s、跨日检查、亲和清理）。

---

## 10. UI 设计（`internal/ui/web`，FR-9）

- 三块视图，单文件切换（无框架）：**概览**（服务状态、今日调用、在途并发、成功率、RPS 折线、端点分布、失败日志表 + 单条复活按钮）、**Key 管理**（列表：脱敏 / 网关下拉 / 档位只读 / 状态与 `unavailable_reason` / 备注 / 今日用量条 / 操作：停用·删除·复活·显示完整 key·复制）、**运维**（复制访问地址、退出服务、日志尾部）。
- 未登录 → 登录页（设了管理密码就输密码；本机免登录档不出现；v1.74 撤令牌输入）。所有反馈走页内 toast，禁 `alert`（FR-9.9）。
- 前端只做展示，不保存业务状态；`X-Proxy-Notice`/`req_id` 原样显示。
- `no-cache`（FR-4.11），轮询 `/status`（5s）+ `/stats`（5s），**轮询响应不含明文 key**（FR-9.5）。
- 静态断言 `scripts/ui-static-check.mjs`（FR-9.11）：读 `app.js` 源码替换 `let state = null;` 注入 FAKE_STATE → 执行渲染 → 断言 DOM；并断言顶层函数/常量无重复定义。纳入 `build.ps1` 门禁。

---

## 11. 配置与默认值（`internal/config`）

```jsonc
```jsonc
// config.json（可选，缺失用内置默认；面板可编辑，与 key.txt 同目录）
{
  "port": 8787, "global_concurrency": 64, "queue_wait_s": 60,
  "max_body_mb": 32, "retry_non_idempotent": false,
  "cooldown": {
    "soft_s": 60,          // 429 → (key,端点类)（官方「等待 1 分钟」）
    "hard_s": 18000,       // 402 → key（对齐 Agent Plan 5 小时窗口；曾定 12h，v1.1 改）
    "model_s": 60,         // 模型级（v2 门面/未开通场景）
    "err_threshold": 3,    // 仅统计展示，401 走单次标死（FR-3.5）
    "respect_retry_after": true
  },
  "probe": {"interval_min": 10, "path": "/v1/models", "anchor": "dead_at"},
  "timeouts": {"connect_s": 10,
               "header": {"chat": 60, "images": 180, "video_create": 60, "video_poll": 30},
               "stream_idle_s": 90},
  "poll": {"interval_ms": 1500, "jitter_ms": 500,   // 官方建议 1–2s（FR-4.12，v1 仅用于提示头）
           "backoff_max_ms": 30000, "max_wait_s": 900},
  "affinity": {"enabled": true, "ttl_h": 24, "cap": 1000, "persist": false},
  "pricing": {"video_per_second_cny": {"720P": 0.15, "1080P": 0.25, "1K": 0.25, "2K": 0.35},
              "video_flash_720p_cny": 0, "source": "官方文档 pricing@2026-10-29"},
  "rpm_known": {"agent_plan": {"text": [60,100,200,500], "img_1k": [60,80,100,150],
                 "img_2k": [40,60,80,100], "img_3k_4k": [1,1,1,2], "video": [2,2,3,5]},
                "free": null},   // 官方「动态调整，以控制台为准」→ null，面板显示「—」（FR-8.8/OQ-18）
  "log": {"keep_days": 14, "fail_ring": 100}
}
```
- 环境变量覆盖：`AGNES_API_KEY`（额外入池，FR-1.5）、`UPSTREAM_OVERRIDE`（仅测试，C-6）、`AGNES_DEV_DUMPDIR`（开发态抓包，发布版无此能力）。~~`AGNES_PROXY_PORT`~~（v1.72 删除：端口只认 config.json）。
- 所有超时/上限走 `max(value, floor)` 的「只放大不压低」函数，禁止各处自读原始配置值。

### 11.1 devdump（开发态取证，发布版无能力）

`//go:build devdump` 提供真实实现（把每次上游请求/响应头部与 body 摘要写入 `AGNES_DEV_DUMPDIR`），`!devdump` 提供恒等空实现。两层互补：**构建标签保证发布版没有能力，环境变量保证开发版默认不落盘**。OQ-1/OQ-14 的实测取证全靠它，避免手写探测代码污染主路径。

---

## 12. v2 门面（FR-14）的 v1 插槽

v1 不实现，但必须做到「加门面时不动核心」：

1. `classifyEndpoint(path, body)` 返回值里预留 `EndpointDraw`/`EndpointClip` 两个枚举，v1 永不产生；
2. 转发入口统一 `serveForward(w, r, req *UpstreamRequest)`，`UpstreamRequest` 已有 `Facade bool` 字段（统计维度 FR-14.8）；
3. 管理路由与 catch-all 之间留一层 `[]RoutePrefix` 注册表，`/v1/draw`、`/v1/clip` 将来插进来即可，仍在 catch-all 之前（C-3）；
4. `Pool.Pick(model, exclude)` 已按 model 维度取健康判据 → 门面的分辨率感知限流（FR-14.6）可直接扩展成 `Pick(model, dim KeyDims)`；
5. `facade.json` 文件名与读取路径 v1 预留常量但不加载；
6. `EndpointClass` 已含 `video_poll`，门面 `GET /v1/clip/{id}` 的翻译函数直接复用 `Affinity.Lookup` 返回的 `(keyID, model)`，不必再解一次 body；
7. 门面的配额预算（FR-14.11）**必须**读 `Engine` 的秒数/张数账（`secDay`/`perKey.imagesByTier`），禁止另起一套账本（两套账必然漂移）。

---

## 13. 构建与发布（FR-11）

```powershell
# build.ps1（一键，任一步失败即退出非零）
go run ./cmd/genicon                     # icon.png → build/windows/icon.ico + build/trayicon.ico
rsrc -ico build/windows/icon.ico -o cmd/agnesproxy/rsrc_windows_amd64.syso
go vet ./... ; node scripts/ui-static-check.mjs
go test -race ./...                      # NFR-3.1
$env:CGO_ENABLED="0"; $env:GOOS="windows"; $env:GOARCH="amd64"
go build -trimpath -ldflags "-s -w -H windowsgui" -o dist/AgnesProxy.exe ./cmd/agnesproxy
./dist/AgnesProxy.exe --selftest         # FR-11.5 门禁，产出 logs/selftest.json
Compress-Archive dist/AgnesProxy.exe,key.txt.example,README.md → dist/AgnesProxy-<ver>.zip
```

- 交叉编译：`GOOS=windows` 在 Linux/CI 同样可用（无 cgo），CI 用 `ubuntu-latest` 跑 windows 产物构建 + 一个 mac/windows runner 做冒烟（照抄 wild-work 的 `build.yml` 思路）。
- 版本号 `internal/version.Version`（`-ldflags -X` 注入），面板页脚显示（FR-9.7）。
- 体积目标 ≤ 20MB、空载内存 ≤ 30MB（FR-11.14）；`selftest.json` 记录实测值。
- 杀软误报缓解：不自解压、不写自身目录外 exe、发布附源码链接与 selftest 输出（不做无签名的签名承诺）。

---

## 14. 测试设计

| 组 | 覆盖 | 手段 |
|---|---|---|
| ① 入池/解析 | FR-1 全条 + 行内注释拒绝 + host 归一 | 表驱动，tmp_path 造文件 |
| ② 健康判据 | **C-7 回归锁**：构造 dead/冷却/禁用/模型级四态，断言 `Pick`/`PickByID`/affinity 三个入口都跳过 | 单测 + 「绕过判据」变异检查 |
| ③ 分类器 | FR-3.2 附表全部 **13 个官方码**逐个断言 `Kind`/`Rotatable`/`CooldownDim`/时长；重点回归锁：429+`quota` 文案→仍 `RateLimit`；403→不产生 dead；404→不换 key；409→不重试；`{"detail":"..."}` 与 `{"error":{...}}` 两种封套同码同果 | 纯函数表驱动 + 真实样本（OQ-14 回填后标【抓包】） |
| ④ 轮换/重试 | 换 key 上限=池大小、5xx 不换、非幂等不重试、耗尽透传原文、统计归位、首字节闸门 | `httptest` 假上游可编程脚本（状态码/body/延迟/断流） |
| ⑤ 并发 | `-race` 下 100 并发：两个计数器精确归零、无负值、无 over-assign 死锁 | `go test -race` + 注入异常/断连 |
| ⑥ 超时矩阵 | 三段式独立性、配置只放大不压低、TTFB 100s 不被掐、流中慢吐不死 | 假上游延迟 |
| ⑦ 持久化 | 原子写、崩溃不留半文件、`.corrupt` 降级、version 兼容、状态变更即时落盘 | kill 模拟 + 文件断言 |
| ⑧ 管理/安全 | 421（含空 Host）、Origin 403、令牌过期/复用、会话滚动、鉴权分级、reveal 需登录、**脱敏串不回写 key.txt** | httptest + 响应头断言 |
| ⑨ 托盘/平台 | **ICO 结构断言**：`ICONDIR.reserved==0 && type==1 && count>=1`、**逐条目 `len(entry)==16`、`dwImageOffset==6+16*count`、载荷前 4 字节==`89 50 4E 47`**（D-18 回归锁，防前四字段写回 uint16）、像素语义断言（open/log/quit 三枚）、`Quit()` 无托盘返回 false、超时返回 false | 纯函数 + `TestMain` 判平台 |
| ⑩ 前端 | DOM 断言 + 重复定义检查 | `scripts/ui-static-check.mjs` |
| ⑫ 秒数/张数 | 建 5s→返 4s（金额按 4）；返秒缺失→`estimated=true` 且面板「—」；`size` 档位缺省；图片分档计数不串；跨日滚动后今日清零累计保留；单价 0 显示 ¥0 不加「免费」误读 | 假上游 + 手工 JSON 样本 |
| ⑪ 端到端 | AC-1~AC-18 | `--selftest` + 手工清单 |

**变异验证纪律（NFR-3.3）**：每组用例落地后手工把实现改错一次，确认对应用例变红，并在测试注释记录「变异点 → 变红的用例名」。写错方向的断言、恒真的 diff 就是「不亮的灯」。

**上游实测纪律（wild-work §0.1 封号纪律）**：OQ-1/OQ-14 的真实请求必须单发 A/B、总量个位数、只用国际站免费 `sk-` key，禁止穷举参数矩阵；结论回填 SRS 时标 `【实测】`，取不到证据的标 `【推断】` 并留在开放问题里。

---

## 15. 设计决策记录（ADR）

| 编号 | 决策 | 理由 | 代价/回退 |
|---|---|---|---|
| D-1 | 用 Go 不用 Python | 打包雷区（certifi/stderr/`_MEIPASS`/onefile 解压 2~4s 导致托盘延迟）+ `go test -race` 可抓计数竞态 + 交叉编译 + 单文件 10~15MB | 需装工具链；托盘库用 `energye/systray`（原版已归档） |
| D-2 | 标准库 `ServeMux`，不引框架 | 路由量小（方法模式够用），少一个依赖 = 少一个打包风险 | 路径参数手写解析 |
| D-3 | 上游 5xx **不**换 key | wild-work 实测：同一波多号全 500，换号把 1 次失败放大成 N 次。**注意**：Agnes 是同一网关的不同 key，5xx 大概率是上游故障，同样成立（标注为推断，待 OQ-14 复核跨 host 情形） | 若实测发现国内/国际某侧独有故障，加「跨 host 单次降级」开关（受 C-12 限制，仅网络类错误触发） |
| D-4 | 401/403 单次即标死（不累计阈值） | 坏 key 每多活一轮就多打一次付费请求；dead 可探活恢复，误判代价低 | 依赖 FR-6.6 探活必须实现，否则偶发抖动永久打死好 key |
| D-5 | 单 key 池不施加惩罚 | 「惩罚」等价于整条服务下线（wild-work 不变量 22） | 单 key 场景 429 会直接透传给调用方 |
| D-6 | 耗尽时透传上游原文，不包装 502 | 客户端要看到上游真实状态与 `Retry-After`（C-9） | 调用方需能处理多种状态码 |
| D-7 | 状态权威在内存，落盘是副本 | 冒烟改文件设冷却无效这类坑（FR-6.5 提供正解） | 崩溃丢 ≤30s 计数 |
| D-8 | 托盘初始化失败降级不退出（不学 wild-work 的 exit(1)） | 我们有 windowed exe，静默退出不可见；无托盘时面板仍可用 | 需在 README 引导 `--notray` |
| D-9 | v2 门面用独立前缀 `/v1/draw` `/v1/clip`，不改写 OpenAI 路径 | 透传语义（v1）与封装语义（v2）可共存、可区分统计，旧脚本零改动 | 调用方要用门面得改 URL（这正是门面价值的入口） |
| D-10 | 复用 wild-work 的托盘/平台/genicon 代码（MIT，保留声明） | 这几块是纯工程细节，从零踩坑成本远高于移植 | 需按其 API 形状改造，M0 先验证签名 |
| D-11 | 不做局域网暴露与管理密码（本期） | 只绑回环 + Host 守卫已覆盖 rebinding 威胁；开密码会牵出会话/密码策略/Host 放行一大摊 | OQ-17 保留，未来另立需求 |
| D-12 | **403 不标死**（v1.6 改判） | 官方 403 成因含「IP 地址、地区或网络环境受到限制」「订阅/企业认证未生效」——都不是 key 坏了；标死需人工恢复，误杀代价高 | 403 连续出现只计数展示，交人工判断 |
| D-13 | **404 不换 key**（v1.6 改判） | 官方 404 全是调用方配置错（地址/Base URL/模型名/`/v1` 重复），换 key 无意义且会把 4 次付费请求浪费在同一个错误上 | 若实测出现「同模型 A key 通、B key 404」，则回退为模型级冷却（v2 门面再做） |
| D-14 | **402 硬冷却 5h**（原 12h） | 官方配额按 5 小时窗口重置，冷却长于窗口等于白白多冻 key；12h 源自参考实现的「日额度」假设，与 Agnes 口径不符 | 若 OQ-14 实测能区分「余额不足」（需充值，无固定时间）则拆两档时长 |
| D-15 | 冷却新增 `(key, 端点类)` 维度 | 官方视频 RPM 仅 2–5/min，key 级冷却会让一次视频 429 冻掉同 key 全部文本请求；端点类维度把爆炸半径限制在同类 | 状态字段与面板多一维展示；`state.json` schema 只增（C-10） |
| D-16 | 轮询 429 只退避、不罚 key | OQ-20 假定轮询与创建共用 RPM 池；客户端高频轮询属常见用法，若因此冻 key，用户会看到「没跑业务却没有可用 key」 | 面板显示 `video_poll` 429 次数供排障 |
| D-17 | 视频秒数**两阶段结算**，金额按返回口径 | 官方示例请求 `"5"` 响应 `"4"`；计费公式用输出秒数 + 输入秒数，记请求口径会低估且对不上账 | `state.json` 需同时存 req/ret/input 三个口径（schema 只增） |
| **D-18** | 托盘图标一律用 `cmd/genicon` 产出的**多档 .ico 文件**（16/32/48/64/128/256），不在运行时手拼 ICO；若必须手拼（如菜单小图标），`ICONDIRENTRY` 前四字段按 **BYTE×4** 写，并在设置图标后**程序化校验 `LoadImage` 句柄非 0** | M0 真机：手拼时把 `bWidth/bHeight/bColorCount/bReserved` 当 uint16 写 ⇒ 条目 18 字节、`dwImageOffset` 错位 ⇒ `LoadImage` 返回 NULL 且 `GetLastError()` 未复位，库报 `unable to set icon: The operation completed successfully.`，图标格变空白占位 —— 用户「看不到图标」的真实原因，而 `NIM_ADD` 是成功的（溢出区计数 +1 会给出误导性的「已注册」证据） | 需要一份 `cmd/genicon` 产出的 ico 进仓库（FR-11.11 原为待定，现有明确做法）；单测 ⑨ 必须锁条目长度/偏移/载荷签名 |
| **D-19** | 产出型端点（`images`/`video_create`）的 5xx 在**同一请求内**直接换号重打，但**响应体已带 task_id 就绝不重放**；文本与轮询不换 | 用户拍板「直接换吧，除非全部号都冷却」「外部不应该知道这些」（用户反馈）；实测一把号连吃 54 次 503 恒占 video 第一顺位。重放的爆炸半径被两道闸封住：`tried` 集合 + FR-3.14 端点类冷却 ⇒ 最多打满池大小；task_id 刹车 ⇒ 已建任务不重放 | 若实测发现 5xx 重放出现重复扣费/409，把该端点从 `Endpoint.Output()` 摘掉即回退到 v1.21 口径 |
| **D-20** | `--notray` 只 `AttachConsole(父)`、绝不 `AllocConsole`；一次性动作（selftest/设密码/fatal）保留 Alloc | explorer 启动时父进程无控制台 ⇒ Alloc 弹黑窗，窗口一关带走服务（用户反馈）；`AttachParentConsole` 成功后再调 `AttachConsole` 会两路都失败（ERROR_ACCESS_DENIED），故先 `GetConsoleWindow()` 判已附加 | 无 |
| **D-21** | 原地重启 = 「改名让路 + `.new` 顶上 + 拉脱离父进程的子进程 + `--takeover` 等锁接管」，不用安装器/服务包装器/计划任务 | Windows 允许**改名**运行中的 exe（实测 RENAME-OK），只禁止写它 ⇒ 改名安装是零依赖零特权的自升级；Windows 无 POSIX `execve`，而托盘图标/单实例锁/日志句柄本来就必须按 §6.5 正经收尾 ⇒ 「子进程接管 + 自身优雅停机」是唯一正路。子进程必须带 `--takeover`，否则撞上 FR-6.7 的「已有实例 ⇒ 唤醒面板后自退」，重启变成只关不开 | 重启窗口期约 1s（端口由内核 listen 队列兜住，客户端基本无感）；数据目录=exe 同目录（FR-11.1），换目录部署必须连 key.txt/state.json 一起搬 |
| **D-22** | 面板「并发」格取 `Active()`（执行中），不取 `in_flight`（执行+排队之和）；`in_flight` 字段本身语义保留 | `in_flight` 自 FR-7.2 起就能超过上限 64，拿它除上限上色会让「闸门正常排队」和「真挤爆」显示成同一种红 —— 同一个数字指向两种相反的处置动作，等于没数字。备选「继续显示 in_flight，仅在 >limit 时特殊着色」否决：红字含义依旧模糊，且要动 tooltip/书签在用的旧字段 |

---

## 16. 风险清单

| 风险 | 影响 | 缓解 |
|---|---|---|
| `energye/systray` API 与假设不符 | M4 卡住 | **已消除（M0 实测）**：真实签名见 §7.1.1，`internal/tray` 做隔离层 |
| explorer 重启后图标不回来（FR-13.6） | 托盘消失，用户以为程序挂了 | **库内已实现 `wmTaskbarCreated` 重注册**，待手工 kill explorer 实测；不成立则 `/wake` 仍可用，降级 P1 |
| OQ-1 若「跨 key 不可查」 | 亲和表必须持久化，重启丢任务 | `Affinity.persist` 开关已预留；§8.2 已写明 |
| 上游 RPM 极低（视频 2–5/min、图片 3K/4K 全档位仅 1；免费档官方标「动态调整」不可知） | 429 频繁、冷却堆积、面板限额不可信 | v1：`(key,端点类)` 冷却 + 限额显示「—」（FR-8.8）；v2：FR-14.6 按档节流 + FR-14.11 本地预算，不打注定失败的请求 |
| 402 无法从 body 区分「窗口耗尽」与「余额不足」 | 统一 5h 冷却，余额不足时会反复解冻再撞 | OQ-14 实测封套；未证实前面板把两种 reason 并列显示，不假装知道 |
| 杀软拦截未签名 exe | 拷到别的机器打不开 | 不分片自解压、附 selftest 输出与源码、保留 zip 内 README 说明加白 |
| 面板/后端版本不匹配 | 界面显示旧字段 | `no-cache`（FR-4.11）+ 页脚版本号 + `state/stat` 双 `version` |
| 「必须完整的注册表」静默漏项（超时档、分类表、路由、单价表、RPM 表） | 某端点走默认档、某类错误永不罚 key、某档位金额算 0 | 表驱动 + 静态测试锁死清单：`Kind`×动作矩阵、`EndpointClass` 全集、pricing 档位与官方档位集合相等（漏一项即测试变红） |

---

