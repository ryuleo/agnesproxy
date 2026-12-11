# AgnesProxy

Agnes API 的本机 key 轮换代理：调用方只管发请求，选 key / 换号 / 限流 / 重试 / 记账全部由代理承担。
单 Go 二进制 + 系统托盘常驻，目标机零运行库依赖（无 Python / 无 DLL / 无 cgo）。

- 面板：`http://127.0.0.1:8787`（托盘双击唤出；监听地址/端口/密码/自启都在面板「设置」里改）
- 完整需求与设计见 [`doc/SRS.md`](doc/SRS.md)（FR 编号）与 [`doc/设计方案_v1.md`](doc/设计方案_v1.md)（§ 编号）—— **一切改动的权威依据，改功能先改文档**

## 目录

| 目录 | 内容 |
|---|---|
| `cmd/agnesproxy/` | 主程序装配层：CLI 开关、生命周期、`--selftest` 发布自检、原地重启、配置导入导出 |
| `cmd/genicon/` | 从 `design/icon.png` 生成托盘 / exe / 网页图标（构建期第 1 步） |
| `internal/proxy/` | 转发主循环（选号唯一入口 `pickKey`、重试轮换、SSE 闸门、视频任务亲和） |
| `internal/classify/` | 上游响应 → 13 种 `ErrKind` 类型化错误（状态码为主判据的纯函数） |
| `internal/pool/` | key 冷却状态机（ok/cooldown/dead/disabled）+ chat/images/video 三套排序 |
| `internal/keys/` | key 行解析与校验（config.json 密文块）+ 面板编辑器（增删/拖动排序/停用） |
| `internal/stats/` | 记账引擎（按 key/日/端点/模型、视频秒数双口径、成本微元） |
| `internal/admin/` | 管理路由 + 会话 + PBKDF2 密码 + DNS-rebinding 守卫 + `/help` 接入说明 |
| `internal/ui/` | `go:embed` 内嵌面板（`static/`）+ 面板静态检查器 |
| `internal/tray/` `internal/trayico/` | 托盘封装与图标 |
| `internal/store/` `internal/config/` `internal/priority/` | `state.json` 原子落盘 / 默认配置 / 三套排序持久化 |
| `internal/models/` `internal/transport/` `internal/platform/` | 上游模型清单 / 上游 HTTP 客户端超时矩阵 / 宿主平台差异 |
| `internal/host/` `internal/plugin/` | 插件宿主运行时（装载/分流/隔离/收尾）与插件契约接口 |
| `internal/facade/` `internal/feedback/` | 视频任务门面（task_id 自映射/重建/代轮询）与反馈通道 |
| `plugins/agnes/` | agnes 插件装配：转发引擎 + 面板 + 记账的整体运行时（默认唯一插件） |
| `doc/` | SRS + 设计方案 |
| `design/` `packaging/` `spike/` | 图标设计稿 / 发布 zip 内容源 / M0 托盘探针（一次性） |
| `dist/` | 本机运行目录（gitignore：exe + 插件数据 + logs） |

## 构建

```powershell
powershell -ExecutionPolicy Bypass -File build.ps1            # 完整发布门禁
powershell -ExecutionPolicy Bypass -File build.ps1 -SkipRace  # 本机没装 gcc 时
```

发布门禁顺序不可调换：`genicon → rsrc → go vet → go test -race → build → --selftest → zip`，
产物落仓库外兄弟目录 `../release/`（`-OutRoot` 可改）。工具链优先用仓库兄弟目录 `../sdk/`
（本地固定版本，产物可复现），没有该目录时回落到 PATH 里的 `go/gcc/rsrc`（CI 走这条）。

### Linux 版

```powershell
powershell -ExecutionPolicy Bypass -File build-linux.ps1                    # amd64 + arm64
powershell -ExecutionPolicy Bypass -File build-linux.ps1 -Arches amd64      # 只要一个架构
pwsh ./build-linux.ps1                                                      # 在 Linux/macOS 上直接跑
```

纯 Go 交叉编译（`CGO_ENABLED=0`，托盘走 dbus，不依赖 GTK/appindicator 的头文件），
产物是 `agnesproxy-<版本>-linux-<架构>.tar.gz`（内含 `agnesproxy` 可执行文件 + 说明）。
版本号默认跟随 `build.ps1`，门禁为 `go vet（GOOS=linux）→ 编译 → tar.gz`；产物级
`--selftest` 无法在交叉编译的主机上执行，由 GitHub Actions 的 linux job 在本机跑。

Linux 上运行时：

- `tar -xzf ... && chmod +x agnesproxy && ./agnesproxy`（从 Windows 打出来的包没有可执行位）
- 只有存在桌面会话（`DISPLAY`/`WAYLAND_DISPLAY`）才启动托盘；纯终端/服务器会直接降级为
  无托盘继续服务（面板地址见日志，托盘库在无 dbus 时会 panic，已拦在 `internal/tray`）
- 开机自启仍是 Windows 专属能力，Linux 上面板对应入口会提示「不支持」


## 开发纪律（来自 §1 设计目标与 C-7~C-12 约束）

- 健康判据只有一个函数；错误先类型化再进轮换循环；上游错误原文透传，不包装；
- `state.json` schema 只增不减、原子写；key 明文绝不入库、绝不进日志；
- 全量测试 `go test -race ./...` 是发布门禁（NFR-3.1），改完必须跑。

## 许可证

MIT，见 [LICENSE](LICENSE)。
