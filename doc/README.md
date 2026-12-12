# 文档索引

| 文件 | 内容 | 什么时候看 |
|---|---|---|
| [REQUIREMENTS.md](REQUIREMENTS.md) | 需求规格（SRS）：目标与范围、术语、架构约束、FR 功能需求、NFR 非功能需求、数据与接口摘要、AC 验收场景、开放问题 | 改功能前先定位对应 FR 与 AC |
| [DESIGN.md](DESIGN.md) | 设计方案：进程视图、包结构与依赖方向、关键数据结构、请求生命周期、管理面、托盘与平台层、持久化、并发、UI、配置、ADR、风险 | 动代码结构前看依赖方向与设计决策 |
| [CHANGELOG.md](CHANGELOG.md) | 版本历史与逐版本变更记录 | 查某个行为是哪一版引入或改掉的 |
| [MIGRATION.md](MIGRATION.md) | 从 0.2.42 单体版迁移到插件版的步骤 | 升级老部署时看 |
| [images/](images/) | README 用的面板截图（演示实例：假 key + 本地假上游） | 更新 README 展示图时看 |

阅读顺序：REQUIREMENTS → DESIGN → 代码。两者冲突时以 REQUIREMENTS 的 FR/AC 为准；
实现与文档不一致时，先改文档再改代码（见根目录 README 的「开发纪律」）。
