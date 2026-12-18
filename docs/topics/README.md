# 专题文档

本目录存放跨版本的设计评审、同类项目调研和专项技术方案。与 `docs/` 下的使用指南不同，这里的文档面向维护者，允许保留结论、取舍和后续优化项。

| 文档 | 内容 | 状态 |
|---|---|---|
| [wingsh-design-review.md](wingsh-design-review.md) | WingSH 源码评审：可吸收的文件编辑、脱敏、后台任务和传输设计 | 归档稿，待按优先级优化 |
| [sshyard-design-review.md](sshyard-design-review.md) | SSHYard 源码评审：可吸收的登录 Shell、审批、SSH 配置导入、Skill 安装和 SFTP 并发设计 | 已落地（v1.11.0），含落地记录与暂缓决策 |

约定：

- 结论优先，逐项给出源码位置和与 2native-ssh-mcp 的对应关系。
- 记录“不建议吸收”的部分，避免后续重复评估。
- 涉及第三方项目时标注许可证；GPL 代码只做设计参考，不直接复制。
