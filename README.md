> [English](README.en.md)

# 2native-ssh-mcp

[![CI](https://github.com/daidaiJ/2native-ssh-mcp/actions/workflows/ci.yml/badge.svg)](https://github.com/daidaiJ/2native-ssh-mcp/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/daidaiJ/2native-ssh-mcp)](https://github.com/daidaiJ/2native-ssh-mcp/releases/latest)
[![Go](https://img.shields.io/github/go-mod/go-version/daidaiJ/2native-ssh-mcp)](go.mod)
[![License](https://img.shields.io/github/license/daidaiJ/2native-ssh-mcp)](LICENSE)
[![SLSA](https://img.shields.io/badge/SLSA-provenance-brightgreen)](https://github.com/daidaiJ/2native-ssh-mcp/attestations)
[![MCP Registry](https://img.shields.io/badge/MCP_Registry-listed-555)](https://registry.modelcontextprotocol.io/v0.1/servers?search=2native-ssh-mcp)

<p align="center">
  <img src="docs/images/hero.png" alt="2native-ssh-mcp — Native Go SSH MCP, credentials stay local" />
</p>

基于 SSH 的 MCP (Model Context Protocol) 服务器，Go 实现。让 AI 助手通过 MCP 协议远程执行命令、传输文件，SSH 凭据完全留在本地，不暴露给模型。

> 本项目参考了 [classfang/ssh-mcp-server](https://github.com/classfang/ssh-mcp-server)（TypeScript 版）的设计与实现，在其基础上用 Go 重写，并将文件操作整合为**单个工具**、支持**进度通知**。感谢原作者的开源贡献。

## 架构

<p align="center">
  <img src="docs/images/architecture.png" alt="架构：AI Agent 经 MCP 调用本机 2native-ssh-mcp，再经 SSH 到达远端主机" />
</p>

AI 助手只看到五个 MCP 工具；本机进程负责 SSH，凭据不会进入模型上下文。

## 📖 文档

| 读者 | 文档 | 说明 |
|---|---|---|
| 🤖 AI Agent | [docs/AGENT_GUIDE.md](docs/AGENT_GUIDE.md) | 省 token 版：工具参数、配置、安全模式、部署命令速查 |
| 👤 人类用户 | [docs/HUMAN_GUIDE.md](docs/HUMAN_GUIDE.md) | 易读版：安全配置、快速开始、工具说明、参数速查、发布流程 |
| 🔍 特性详情 | [docs/FEATURES.md](docs/FEATURES.md) | 完整特性列表与已知限制（英文版 .en.md） |
| 🛠 开发与发布 | [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md) | 项目结构、构建测试、Release 与 MCP Registry 发布流程 |
| 🔐 安全 | [SECURITY.md](SECURITY.md) | 威胁模型、审批闸门、审计落盘策略与分级加固建议 |

各文档均为中文默认，同名 `.en.md` 为英文版。

## ✨ 核心特性

- **五个工具**：`list-servers` / `execute-command` / `session` / `file-transfer` / `file-edit`；后台长任务是 `execute-command` 的 `background: true` 特殊模式
- **配置热加载**：使用 `--config-file` 时默认监听文件内容变化（约 1 秒轮询），连接增删改自动生效，无需重启；`--hot-reload=false` 关闭
- **远程执行**：懒连接 + keepalive、超时按远端 PID 杀进程组、默认不分配 PTY、后台任务断连存活可重附着；内部包装经 `sh -s` 下发，登录 Shell（fish/csh 等）不再影响命令，退出码 0 但未收到启动标记时报 `COMMAND_START_UNCONFIRMED`（命令统一按 POSIX `sh` 解释，bash 语法请显式用 `bash -c '...'`）
- **输出处理**：ANSI 剥离、大输出落盘到本地（`.ssh-mcp-out/`），Agent 用 Read/Grep 查全文，不远程重跑
- **文件传输**：原子落盘、去重、断点续传、目录递归、sha256 校验、进度通知；SFTP 独立操作通道池（空闲复用、拒绝回退共享客户端、`fallbackShared` 标注）、目录传输 100000 文件规模上限；keepalive 把任意入站流量算存活，慢链路/大传输不再误断
- **破坏性命令审批（可选）**：`approvalMode: "ask-destructive"` 经 MCP elicitation 弹窗确认；Shell AST + 子命令语义分级（解析失败才回退旧正则），文件编辑弹窗展示 3 行上下文 unified diff，可选 `once/similar/deny`（同类授权限会话、连接、配置代际与作用域），`approvalPatterns`/`approvalExemptPatterns` 由用户覆盖优先级；客户端不支持时 fail-open
- **防篡改审计日志**：每条命令追加进 SHA-256 哈希链（JSONL），记录风险等级/类别/决定人/耗时/输出字节与文件 diff 统计（不记正文），事后篡改可定位到行（`audit-verify`）；落盘策略批量/写穿可调 → [审计日志](docs/HUMAN_GUIDE.md#审计日志防篡改命令记录哈希链)
- **SSH 配置导入与辅助 CLI**：`import-ssh-config` 解析 `~/.ssh/config`（引号/`Key=Value`/Match/Include/多 IdentityFile/多跳 ProxyJump）预览或写回；`install-skill` 把内嵌 Skill 安装到已有客户端目录；`hostkey forget` 清理 `known_hosts` 行，主机密钥错误带新旧 SHA-256 指纹与行号；堡垒机拒绝输出附操作指引
- **跳板机隧道**：`via`（OpenSSH ProxyJump）经跳板 `direct-tcpip` 连内网，各跳独立认证、不转发 agent，exec/shell/SFTP 行为与直连一致 → [跳板机](docs/HUMAN_GUIDE.md#跳板机viaopenssh-proxyjump)
- **安全**：命令白/黑名单、路径白名单、凭据隔离、配置权限检查
- **双传输**：stdio / streamable HTTP daemon（引用计数、健康检查、Windows 一键自启）
- **认证兼容**：密码/私钥/ssh-agent/Pageant/键盘交互 2FA（挑战弹窗到 MCP 客户端，无人值守用环境变量兜底）、代理、算法协商（兼容老服务器）→ [认证方式](docs/HUMAN_GUIDE.md#认证方式)

<p align="center">
  <img src="docs/images/isolation.png" alt="凭据隔离：SSH 密钥与密码留在本机进程，不会到达模型" />
</p>

完整特性列表见 [docs/FEATURES.md](docs/FEATURES.md)。

## 🚀 快速上手

从 [Releases](https://github.com/daidaiJ/2native-ssh-mcp/releases/latest) 下载 `2native-ssh-mcp-<os>-<arch>-with-skills.tar.gz`（Windows 为 `.zip`），解压即得二进制与两个 Agent Skill。也可以自行构建：

```bash
# 构建
go build -o 2native-ssh-mcp.exe .

# stdio 模式（MCP 客户端拉起，凭据放 config.json 或环境变量）
2native-ssh-mcp.exe --config-file config.json

# HTTP 常驻服务
2native-ssh-mcp.exe start --config-file config.json --http-addr 127.0.0.1:8338
```

详细配置与部署步骤见上方两份指南。

## License

ISC License（与上游一致，保留上游版权声明，见 [LICENSE](LICENSE)）
