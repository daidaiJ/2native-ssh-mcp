> [English](FEATURES.en.md)

# 特性详情与已知限制

配置字段的完整语义见 [AGENT_GUIDE](AGENT_GUIDE.md)（速查）与 [HUMAN_GUIDE](HUMAN_GUIDE.md)（易读版）；安全设计见 [SECURITY.md](../SECURITY.md)。

## 功能特性

- **双传输模式**：stdio（MCP 客户端子进程）与 streamable HTTP（常驻服务）
- **配置热加载**：`--config-file` 默认被监听（`--hot-reload=false` 关闭），按内容摘要轮询，改文件即原子替换连接表——校验失败保留旧配置并记录日志，下次变更自动重试；连接参数（主机/端口/认证/传输）变化会断开并按需重连，纯策略变化（白黑名单、审批、脱敏等）不断开现有连接；被移除的连接会清理其会话，命令日志原地重配或退休
- **五个工具**（最小必要集，与上游 classfang 对齐 + 会话合并）：
  - `list-servers` — 服务器 + 活动会话一览
  - `execute-command` — 远程执行；可选 `sessionName` 在有状态会话中执行；`background: true` 把命令转入后台作业并立即返回 `sessionName`/`logPath`——**后台长任务是本工具的特殊模式**，不是单独的工具
  - `session` — 会话生命周期 `action=open|read|close|list`（后台日志轮询用 `read`，支持 `waitMs` 阻塞等新输出，免空转轮询）
  - `file-transfer` — 上传/下载，带进度通知、去重、断点续传（续传打在远端 `<目标>.part` 上）；**目录递归传输**（自动建远端父目录，逐文件原子落盘，单文件失败不中断整批，结果聚合 `files`/`failed`）；上传原子落盘（同目录 `.part` + posix-rename，失败不截断已有目标）；单文件传输后 sha256 双端校验（远端无 `sha256sum` 标 `unverified`，mismatch 硬报错）；单文件上传/下载用 `Lstat` 拒绝符号链接目标，已有目标保留原 mode，新文件默认 `0600`（远端可执行下载保留 `0755`）
  - `file-edit` — `action=read|write|replace|rollback`：读远端 UTF-8 文本（≤256 KiB，返回 sha256/mode）；`write` 新建（省略 `ifSha256`，mode `0600`）或原子覆盖已有文件（要求 `ifSha256`，保留原 mode）；`replace` 要求 `ifSha256`，精确替换唯一一处 `oldText`（0 处或多处返回 `FILE_CONFLICT`）；写入都走同目录隐藏临时文件 + `posix-rename` 并在提交前后复核哈希与 mode，按 `changeId` 回滚（新建文件回滚时删除）；改写前在 `stateDir/file-backups` 落本地备份（`0700`/`0600`，TTL 7 天，上限 200 条/64 MiB）；`redactSecrets=true` 的 `read` 继续脱敏返回，`write`/`replace` 仍接受调用方提供的原文；走破坏性审批弹窗（展示路径与内容预览）并写入审计日志
- **破坏性命令审批（MCP elicitation，可选）**：按连接配置 `approvalMode: "ask-destructive"`，`execute-command` 执行分类为破坏性的命令前向人类弹 elicitation 确认（拒绝/取消则不执行，并告知 agent 用户已拒绝）；分类器 = 内置规则 + `approvalPatterns`（用户扩展"要问"的）+ `approvalExemptPatterns`（用户豁免"不问"的，优先级最高），灰色地带完全由用户决定；客户端不支持 elicitation 时**fail-open**照常执行、结果附提示；`list-servers` 会标注每个连接的模式与客户端是否支持弹窗。见 [SECURITY.md 审批闸门](../SECURITY.md#审批闸门破坏性命令)
- **Agent Skill**：[`skills/2native-ssh-mcp-helper`](../skills/2native-ssh-mcp-helper/SKILL.md)（安装配置）、[`skills/2native-ssh-mcp-agent`](../skills/2native-ssh-mcp-agent/SKILL.md)（远程执行防御与输出/token 策略）
- **连接生命周期**：懒连接（首次调用才建立），执行后按连接配置 `keepAliveMs` 保活（默认 10 分钟，`-1` 执行完即断），空闲自动断开；执行中的命令受 in-flight 保护，不会被空闲/心跳误拆
- **可靠性**：TCP keepalive + 应用层心跳（OpenSSH 语义：任意回复即存活，单 in-flight 发送）；前台超时按远端 PID 杀掉整个进程组（channel Signal 仅作补充，OpenSSH 经常忽略它）；exec 默认不分配 PTY（连接配置 `pty: true` 按需开启；后台任务同样按该配置决定是否经 `script` 包一层 TTY）；后台任务以无 PTY 独立通道启动（setsid 脱离会话），**连接闪断后仍存活**，会话可自动重连重附着；非 0 退出码是正常结果（看 `exitCode`），连接中断报 `SSH_CONNECTION_LOST`（`retriable=false`，带部分输出，不可盲目重放）；被中断的结果额外带 `executionState`（`started` = 命令已开始、结果未知；`unknown` = 断线，可能没开始/在跑/已结束）与 `guidance`（先核对远端状态再决定是否重试）；工具处理器 panic 被就地捕获成该次调用的错误响应，不会让请求悬空；HTTP 传输设了头/空闲超时与请求体上限
- **会话保留**：后台作业结束后会话与远端日志保留 60 分钟，`read` 可 `offset=0` 重读（JSON 带 `logPath`/`exitCode`），`close` 幂等可重复调用；远端日志有上限（`backgroundLogMaxBytes`，默认 8 MiB），超限从最早处裁剪并计数（`read` 报 `droppedBytes`），输出开头 64 KiB 另行保留，读请求命中被裁剪区间时一次返回「保留开头 + 省略标记 + 最新输出」
- **后台幂等与恢复**：后台任务的登记表持久化在本地状态目录（优先级 `--state-dir` > `$global.stateDir` > 默认 `.ssh-mcp-state`，目录 `0700`、文件 `0600`，TTL 7 天，只存命令哈希不存正文），重启后恢复逻辑会话；`idempotencyKey` 同键同命令返回 `reused=true`，同键不同命令报 `IDEMPOTENCY_CONFLICT`，已被清理报 `JOB_PURGED`；提交阶段异常返回 `submissionState=unknown` 与 `stage`/`admission`/`nextAction`，提示先核对远端状态
- **流式读取安全**：`session action=read` 的脱敏与 UTF-8 清洗跨 chunk 保持状态——被切断的密钥/PEM 块与多字节 rune 不会被漏脱敏或误报；超长行（>64 KiB）整行遮挡；seek、裁剪缺口与 head 重放会自动重置流式状态
- **输出处理**：默认剥离 ANSI 转义序列（颜色/进度条，`stripAnsi: false` 可关）；大输出分层处理——≥4KB 头尾摘要压缩（`outputCompressLight`/`outputCompressThreshold`），≥8KB（`outputSpillThreshold`，`-1` 关闭）把完整输出落盘到本地目录（默认 `.ssh-mcp-out/`，`outputSpillDir` 可改，保留最近 32 个），MCP 结果只留通知+头 8 行/尾 4 行的预览（失败信息在尾部），Agent 用本地 Read/Grep 查看全文，不必远程重跑
- **截断显式可见**：命中 `maxOutputBytes` 时错误 JSON 带 `truncated: true` 与 `clippedBytes`、消息写明返回内容不完整；轻压缩正文标注省略行数并说明输出不完整；落盘预览标注「不是完整输出」；`session action=read` 被 `maxBytes` 截断时返回 `truncated` / `remainingBytes`，头部与尾部都提示用返回的 `offset` 继续读——agent 不会把前缀误当成全文
- **结果渲染**：execute-command 成功结果默认为分节文本（真实换行：stdout → `[stderr]` → `[exit code] N` → 落盘提示），人和模型都可直接读；按连接配置 `resultFormat: "json"` 切换为结构化 CommandResult JSON；错误路径始终为 JSON（`code`/`message`/`retriable`/`partial`/`replaySafe`/`executionState`/`guidance`）；`session action=read`/`list` 与 `list-servers` 也按该开关二选一（默认只发文本，不再同一份数据发两遍），`$global.resultFormat` 可一次配全部连接
- **审计日志（防篡改）**：按连接**追加**记录执行过的命令（不含输出），每行带前一行 SHA-256 形成哈希链，事后篡改任何一行都能被 `audit-verify` 定位到行号；失败记录始终落盘，`commandLogOnlySuccess` 只影响 list-servers 展示窗口；按 16 MiB / 10000 行滚动且跨文件链不断（配置：`commandLogSize` / `commandLogDir` / `commandLogOnlySuccess`，校验：`audit-verify --file|--config-file`）
- **安全**：命令白/黑名单、路径白名单（本地/远端，本地范围可配 `localPathMode`：cwd / list / any）、凭据隔离（SSH 凭据留在本地，不暴露给模型）、输出脱敏（`redactSecrets`，默认关闭——脱敏扫描对含密钥的大输出有明显开销，需要时按连接开启）、配置权限检查（Unix `0600`/`0700`，Windows ACL；可用 `--allow-insecure-config-perms` 或配置文件 `$global.allowInsecureConfigPerms` 跳过）
- **认证与兼容性**：密码/私钥/ssh-agent/Pageant/键盘交互认证（2FA：服务器挑战实时弹窗到触发连接的 MCP 会话，2 分钟超时；拒绝/超时/不支持弹窗自动回退 `SSH_MCP_2FA_CODE`，再由服务器裁决，不挂死不中断其它连接）、代理（SOCKS5/HTTP/HTTPS）、算法协商配置（兼容老服务器）
- **文件传输性能**：单文件 SFTP 流水线（`sftpConcurrency`/`sftpChunkSize`）：上传按块并发、下载走 pkg/sftp 的流水线读，超过一个块就重叠往返，不再一块一等；目录传输按 `sftpFileConcurrency`（默认 4）并行多个文件，小文件树不再被逐文件往返串行化；SFTP 客户端按连接池化（空闲 5 分钟回收）、`sftpTimeoutMs` 为**无进展超时**而非总时长（健康的大文件传输不再被墙钟切断）、断点续传、去重、进度通知；单文件校验可用 `sftpVerifyChecksum: false` 关掉（省一次远端整文件读取）
- **SFTP 独立连接**：`sftpDedicatedConn`（每连接或 `$global` 全局默认）让文件传输走单独的 SSH 连接——sshd 前有影子容器/会话级 overlay 的网关会丢弃复用 shell 会话写入的文件；连接懒创建（首次传输才拨号）、空闲 5 分钟回收、复用前 keepalive 探活（网关掐断了自动重拨）
- **跳板机隧道**：`via`（OpenSSH ProxyJump）经跳板连接的 `direct-tcpip` 隧道做二次 SSH 握手——跳板与目标各自认证/校验主机密钥，不转发 agent；执行/shell/SFTP/后台行为与直连一致，`list-servers` 标注 `via=`；环、自指、via+proxy 冲突、多跳语法启动即报错；兼容标准 OpenSSH 跳板，不兼容菜单式堡垒机（后者用 `transportMode: shell` + `commandTemplate`）
- **HTTP daemon**：`start/stop/status/kill` 子命令 + 引用计数 + PID 文件 + 健康检查端点；`install` 一键注册 Windows 开机自启
- **自动发布**：推送带消息的 tag 即触发 GitHub Actions 构建 6 平台二进制并创建 Release（日志用 tag 消息），详见 [DEVELOPMENT.md](DEVELOPMENT.md#自动发布-release)

## 机制详解

三个针对特殊环境的机制，默认行为不变，按连接（或 `$global`）开启。

### 1. SFTP 独立连接 — `sftpDedicatedConn`（默认关）

**问题**：部分网关在 sshd 前挂了一层影子容器/会话级 overlay——通过复用的 shell/exec 会话写入的文件，会话一结束就被丢弃，表现为"上传成功但文件消失"。

**机制**：开启后文件传输不复用执行命令的 SSH 连接，单独拨一条连接跑 SFTP：

| 环节 | 行为 |
|---|---|
| 建立 | **懒创建**：首次传输才拨号，不随主连接预建 |
| 保活 | 用完归还专用池，每次使用重置 5 分钟空闲 TTL，到期自动关闭（含 SSH 连接） |
| 探活 | 池中复用前先 keepalive 探测，被网关掐断就自动重拨 |
| 校验 | 传输后 sha256 校验跑在同一条专用连接上，验的就是刚写入的字节 |

配置：`"sftpDedicatedConn": true`（每连接或 `$global`）。

### 2. history 日志补充 — `historyFromLog`（默认关）

**问题**：exec 模式的命令跑在一次性非交互 shell 里，`history` 什么都拿不到；交互会话又常被 HISTSIZE 截断——agent 重接会话时没有上下文可恢复。

**机制**：开启后，执行**裸 `history` / `history <n>`**（不带管道、不带 `-c` 等参数）且远程返回条目 **< 10 条**时，自动把本 MCP 的命令日志（exec 与会话执行的命令都在其中）按时间序补到输出尾部：

- **尾部去重**：远程已列出的命令不重复；重复命令只保留最近一次
- 补充块带 `# --- supplemented ... ---` 标头、逐条 `  -  <command>`，结果 JSON 带 `historySupplemented: N`
- 输出被落盘（spill）、截断或中断时不补充，避免污染预览

配置：`"historyFromLog": true`（每连接或 `$global`）。

### 3. 输出编码 — `utf8Sanitize`（默认开）

远程输出**从不假设是 UTF-8**（GBK/Big5/latin-1 服务器很常见）。输出先经有效性检查：无效序列逐字节转成 `\xNN` 转义——JSON 传输安全、原始字节可恢复，结果 JSON 带 `nonUtf8: true` 标记。需要可读文本时在远程 `iconv -f gbk` 转换；设 `false` 则原样返回原始字节（由调用方承担 JSON 兼容风险）。

### 4. 命令形态与可审计等效命令 — `args` / `scriptFile` / `lintMode` / `scriptCleanup`

**问题**：agent 手写嵌套引号时，错误是静默的——外层 shell 吃掉内层 `$1`，命令照样退出 0、输出看着合理（Ubuntu 24.04 实测）。事后审计也读不懂：整条命令 base64 包装后，日志里只剩一坨不可读的字符串。

**机制**：`execute-command` 提供三种交出命令的形态，并让**审计记录始终保存可读等效命令**：

| 形态 | 远端实际执行 | 审计记录 |
|---|---|---|
| `cmdString` | 原样文本 | 原样文本 |
| `cmdString` + `args` | 服务端逐参数单引号引用后执行（不经 shell 解析） | 只加必要引号的同一命令行（如 `grep -rn 'foo bar' /etc`） |
| `scriptFile` | SFTP 暂存到 `/tmp/.2native-ssh-mcp-<name>-<rand>.sh`（0700、`.part`+rename）后执行 | 脚本正文本身（首行注释标注来源、暂存路径、解释器） |

- 白/黑名单、破坏性分类器、审批弹窗、审计哈希链记录的都是可读等效命令；argv 模式按**原始参数**匹配策略，引用不会掩盖命中。`scriptFile` 在审批和白/黑名单通过之后才上传，拒绝的调用不会在远端留下暂存文件。
- `lintMode`（`off`/`warn` 默认/`strict`）在下发前做结构检查：抓外层 shell 会静默吃掉的 `$1`（`sh -n` 看不见），以及未闭合引号/反引号/heredoc（`strict` 据此直接拒绝，避免一次注定失败的远端往返）。`strict` 对 error 级 finding 返回 `COMMAND_LINT_FAILED`；argv/scriptFile 形态不适用（前者已逐参数引用，后者由远端解释器自己报语法错误）。后台模式同样走 lint。**只配在连接上**（`lintMode` 是策略开关，不给调用方覆盖的机会）。
- `scriptCleanup`（连接配置，默认开）执行完删除暂存脚本；清理写成 `(exit $rc)` 子壳，**不破坏退出码**（裸 `exit` 会跳过后台 starter 的退出码落盘）。超时/输出上限打断时清理不执行，属已知取舍。
- 连接建立后探一次远端 `base64`/`jq` 能力（`list-servers` 的 `capabilities=`），探测命令是明文单行命令；`autoProbe: false` 关闭——远端会记录每条命令（堡垒机、会话录制）时用得上。

## 已知限制

- Go 的 `x/crypto/ssh` 不支持 SSH zlib 压缩（[golang/go#22795](https://github.com/golang/go/issues/22795)）；高延迟/低带宽场景建议依赖 TCP keepalive 与 SFTP 并发传输（`sftpConcurrency`）缓解
- 主机密钥默认按 `accept-new` 校验（首次连接记录到 `known_hosts`，之后密钥变更会被拒绝）；动态 IP / 频繁换密钥的机器需设 `"hostKeyCheck": "none"`
- shell 传输模式下不支持 SFTP 上传/下载
- 本地 WSL **没有**单独传输模式：当普通 Linux SSH 目标用（发行版内 sshd）。不要用 `"command": "wsl"` 拉起本进程；`file-transfer` 的 `localPath` 是 MCP 所在 OS 的路径。端口、localhost、9P 路径等见 [HUMAN_GUIDE 连接本地 WSL](HUMAN_GUIDE.md#连接本地-wsl)
