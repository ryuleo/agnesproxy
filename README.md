# AgnesProxy

Agnes API 的本地 key 轮换代理：调用方只管发请求，**选 key / 换号 / 冷却 / 限流 / 重试 / 记账**全部由代理承担。
单 Go 二进制 + 系统托盘常驻，目标机零运行库依赖（无 Python、无 DLL、无 cgo）。

![Go](https://img.shields.io/badge/Go-1.26-00ADD8?logo=go&logoColor=white)
![License](https://img.shields.io/badge/license-MIT-blue)
![Platform](https://img.shields.io/badge/platform-Windows%20%7C%20Linux-lightgrey)
![AI](https://img.shields.io/badge/built%20by-100%25%20AI-blueviolet)

![面板概览](doc/images/panel-overview.png)

## 它解决什么问题

- **多把 key 自动轮换**：某把被限流/额度用尽/失效，同一请求内自动换下一把，调用方无感。
- **出问题看得见**：每把 key 的状态、今日调用、失败原因、视频秒数、成本都在面板里，不用翻脚本日志。
- **调用方零改动**：原来打 `https://api.agnes-ai.cn` 的脚本，把 Base URL 换成 `http://127.0.0.1:8787/v1`、`api_key` 随便填一个非空值即可（接口形状与路径完全一致）。

## 功能

| 能力 | 说明 |
|---|---|
| 健康状态机 | `ok / cooldown / dead / disabled` 四态；401 标死、429 软冷却、402 硬冷却（对齐 5 小时窗口），到期自愈 |
| 三套排序 | 文本 / 图像 / 视频各一套 key 顺序，列表顺序即优先级，支持拖动与 ↑↓ |
| 每 key 过滤 | 模型黑名单 + 类别开关；**模型过滤 chips 只显示该 key 所在站的模型** |
| 站点清单闸门 | 国内站 / 国际站清单互不相通：模型不在本站清单里就不路由、不在面板显示；清单未知时放行 |
| 时段禁用 | 给某把 key 配时间窗（如付费号凌晨禁视频），窗口内不选它，窗口外零开销 |
| 视频任务门面 | `task_id` 自映射、404 重建、后台代轮询、长轮询 `GET /proxy/task/{id}?wait=N` |
| 记账 | 按 key / 端点 / 模型 / 天统计，视频秒数双口径，成本微元；趋势图手写 SVG，不引图表库 |
| 失败可解释 | 13 种类型化错误、失败日志按「端点·类别·HTTP 码」折叠，502 说明为什么没有可用 key |
| 安全 | key 在 `config.json` 里为 AES-GCM 密文（防随手读取，**不是**对抗逆向）；日志零明文；面板写操作有 Origin/Host 守卫；可选管理密码（局域网必填） |
| 便携 | 单 exe、托盘常驻、面板内改端口/监听/密码/自启，配置备份导入导出 |

![Key 管理与模型过滤](doc/images/panel-keys.png)

## 快速开始

1. 从 [Releases](https://github.com/ryuleo/agnesproxy/releases) 下载 `agnesproxy-<版本>-win64.zip`，解压后双击 `agnesproxy.exe`（托盘出现图标，浏览器自动打开面板）。
2. 面板 →「设置」→ Key 管理 → 添加：填 key 与网关（不带 `@` 网关时默认走国际站 `apihub.agnes-ai.cn`）。
3. 客户端改两处即可：

```diff
- base_url = "https://api.agnes-ai.cn/v1"
+ base_url = "http://127.0.0.1:8787/v1"
- api_key  = "cpk-你的真实key"
+ api_key  = "sk-proxy"          # 任意非空值，真正的 key 在代理里
```

4. 验证一次：

```bash
curl http://127.0.0.1:8787/v1/chat/completions \
  -H "Authorization: Bearer sk-proxy" -H "Content-Type: application/json" \
  -d '{"model":"agnes-2.5-flash","messages":[{"role":"user","content":"hi"}]}'
```

面板里的「接入说明」页（`http://127.0.0.1:8787/help`）是给人和 agent 共用的纯文本版，可直接贴给脚本作者。

## 模型清单

两站清单互不相通，面板分站展示；某站的清单取到一次后会落盘成历史，重启/断网也能看。

![两站模型清单](doc/images/panel-models.png)

## 数据与配置

数据目录默认是 exe 同目录（不可写时回落到用户配置目录）：

```
config.json        端口 / 监听 / 密码摘要 / key 密文块 / 排序 / 备注 / 过滤 / 时段
state.json         冷却与统计快照（原子写，schema 只增）
feedback.json      面板反馈通道（有提交才生成）
logs/              按天轮转运行日志（保留 14 天）
plugins/agnes/     插件版布局（config.json 等住在这一层）
```

升级方式：退出正在运行的实例 → 覆盖 `agnesproxy.exe` → 重新启动（重启不会自动安装新版本）。

> **关于 `config.json` 加密**：key 用 AES-256-GCM 加密，但解密密钥编译在二进制里，且源码公开。
> 它只能防「拿到配置文件随手打开」，**不能**防有二进制/源码的人解密。请把 `config.json` 按**明文凭据**对待：
> 不要提交到仓库、不要发群、备份时同样注意。

## 构建

```powershell
powershell -ExecutionPolicy Bypass -File build.ps1            # Windows 完整发布门禁
powershell -ExecutionPolicy Bypass -File build.ps1 -SkipRace  # 本机没装 gcc 时
```

发布门禁顺序不可调换：`genicon → rsrc → go vet → go test -race → build → --selftest → zip`，
产物落仓库外兄弟目录 `../release/`（`-OutRoot` 可改）。工具链优先用仓库兄弟目录 `../sdk/`
（本地固定版本，产物可复现），没有该目录时回落到 PATH 里的 `go/gcc/rsrc`（CI 走这条）。

### Linux 版

```powershell
powershell -ExecutionPolicy Bypass -File build-linux.ps1              # amd64 + arm64
powershell -ExecutionPolicy Bypass -File build-linux.ps1 -Arches amd64
pwsh ./build-linux.ps1                                               # Linux/macOS 上直接跑
```

纯 Go 交叉编译（`CGO_ENABLED=0`，托盘走 dbus，不依赖 GTK/appindicator 头文件），
产物为 `agnesproxy-<版本>-linux-<架构>.tar.gz`。Linux 上：

- `tar -xzf ... && chmod +x agnesproxy && ./agnesproxy`
- 有 `DISPLAY`/`WAYLAND_DISPLAY` 才启动托盘；纯终端/服务器自动降级为无托盘继续服务（面板地址见日志）
- 开机自启仍是 Windows 专属能力

## 常见问题

**端口被占用 / 想换端口？** 面板「设置 → 代理 → 监听端口」，保存后重启；保存前会先试绑校验。

**手机/局域网访问？** 监听地址改 `0.0.0.0`（必须先设管理密码），然后用 `http://<本机IP>:8787`。
Windows 防火墙若拦截，注意「阻止」规则优先于「允许」，本机 127.0.0.1 自测永远测不出防火墙问题。

**忘记管理密码？** 右键托盘 →「系统设置」，本机打开的面板可直接重置（不需要旧密码）。

**模型列表为空 / 某模型请求 502？** 先用面板「重新获取」拉一次清单；502 文案会区分
「冷却/标死/禁用」「被过滤或时段排除」「模型不在其所在站的清单里」三类原因。

**换机器怎么迁移？** 停实例后把 `config.json`（含 key 密文）+ `state.json` 一起拷走；
或面板「设置 → 备份」导出配置包（含 key 明文，注意保管）。

## 目录

<details>
<summary>展开源码目录说明</summary>

| 目录 | 内容 |
|---|---|
| `cmd/agnesproxy/` | 主程序装配层：生命周期、`--selftest` 发布自检、原地重启、配置导入导出 |
| `cmd/genicon/` | 从 `design/icon.png` 生成托盘 / exe / 网页图标 |
| `internal/proxy/` | 转发主循环（唯一选号入口 `pickKey`、重试轮换、SSE 闸门、视频亲和） |
| `internal/classify/` | 上游响应 → 类型化错误 |
| `internal/pool/` | key 状态机 + 健康判据（冷却/过滤/时段/站点清单） |
| `internal/keys/` | key 解析与密文保险库 + 面板编辑器 |
| `internal/stats/` | 记账引擎 |
| `internal/admin/` | 管理路由 + 会话 + PBKDF2 密码 + DNS-rebinding 守卫 |
| `internal/ui/` | `go:embed` 内嵌面板 + 静态检查器 |
| `internal/tray/` `internal/platform/` | 托盘封装 / 宿主平台差异 |
| `internal/models/` | 上游模型清单、按站索引、落盘历史 |
| `internal/host/` `internal/plugin/` | 插件宿主与契约接口 |
| `internal/facade/` `internal/feedback/` | 视频任务门面 / 反馈通道 |
| `plugins/agnes/` | agnes 插件装配（转发 + 面板 + 记账） |
| `doc/` | [需求](doc/README.md)、设计、变更记录、截图素材 |

</details>

## 关于这个项目：完全由 AI 开发

**本项目的全部代码、单测、文档、发布脚本、CI 工作流与面板 UI 均由 AI 编写**，人类只负责：
提需求、拍板方向、实测验收、指出问题。没有手写代码，也没有把 AI 产出「改写成人写的」——
注释里保留了大量「为什么这么做、踩过什么坑」，正是因为这个项目从第一天就是 AI 与我一起迭代的。

这意味着两件事：

- 它是一个**完整可运行的样本**：从 0 到 0.2.86，包含发布门禁、`-race` 全量测试、实机自检、
  Windows 托盘 / Linux 交叉编译、内嵌面板与完整的需求条目（FR/NFR/AC），都可以照着复现。
- 但它**不该被当成「有测试就不用审」**：涉及钱与密钥的改动，请自己再读一遍实现和文档；
  也欢迎把发现的「AI 式过度设计」「注释与代码不一致」直接开 issue。

使用风险自担（MIT，无任何担保）。

## 文档

- [需求规格（REQUIREMENTS）](doc/REQUIREMENTS.md)：FR / NFR / AC，一切改动的权威依据
- [设计方案（DESIGN）](doc/DESIGN.md)：包结构、请求生命周期、ADR
- [变更记录（CHANGELOG）](doc/CHANGELOG.md)：逐版本演进
- [文档索引](doc/README.md)

## 许可证

MIT，见 [LICENSE](LICENSE)。

> 截图来自演示实例：假 key + 本地假上游，与任何真实账号无关。
