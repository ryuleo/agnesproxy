# 插件化升级迁移指南（0.2.42 → 插件版首个发布）

> 适用：从 0.2.42（单体版）升级到插件版 exe。
> 全程约 2 分钟；数据不丢失。

## 1. 升级前（一次性）

1. 停掉旧实例：托盘右键 → 退出。

## 2. 拷贝数据（布局变了：agnes 数据进插件目录）

旧布局（exe 根）→ 新布局（exe 根\plugins\agnes\）：

```
agnesproxy.exe
config.json      →  plugins\agnes\config.json     ← key 密文/排序/备注/设置（最重要）
state.json       →  plugins\agnes\state.json      ← 运行状态/统计
feedback.json    →  plugins\agnes\feedback.json
tasks\           →  plugins\agnes\tasks\          ← 门面任务（没有可为空）
logs\            →  留在 exe 根不动                ← 日志是宿主级
```

命令（在数据目录里执行）：

```bat
mkdir plugins\agnes
move config.json plugins\agnes\
move state.json plugins\agnes\
move feedback.json plugins\agnes\
move tasks plugins\agnes\
```

## 3. 放入新 exe

把新 `agnesproxy.exe` 拷进数据目录（先停掉旧实例，再直接覆盖旧 exe；重启不会自动安装新版本）。
首次启动后托盘/面板应与升级前完全一致（key 数、统计、备注都在）。

## 4. 插件开关（config.json，可选）

```json
"plugins": {
  "agnes": { "enabled": true }
}
```

- `enabled=false`：插件彻底不加载（路由 404、零副作用）。
- 段整个删掉 = 恢复默认（agnes 开机即活）。
- 面板与壳读写同一份 `plugins\agnes\config.json`（端口/监听地址/密码都在这里）。
- 忘记密码：右键托盘图标 →「系统设置」，本机打开的面板可直接重置。
- v1.68 起不再提供命令行开关（`--lan` / `--port` / `--set-password` 等已移除），全部走面板。

## 5. 故障排查

| 症状 | 原因 | 处理 |
|---|---|---|
| 启动报「数据目录不可用」 | plugins\agnes 没建好 | 手工建目录再拷 config.json |
| 面板空白/404 | 拷贝的是纯壳构建 | 用默认构建（`-Tags "agnes"`） |
