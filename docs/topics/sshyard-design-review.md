# SSHYard 设计评审：可吸收的体验与性能设计

> 状态：**已落地（v1.11.0，2026-12-18）**。第 1–5.3 节与“热重载取消在飞 dial”按评估吸收；性能治理另按本项目 pprof 热点下钻。未吸收/暂缓项及理由保留在原文中。
> 评审对象：[Licoy/sshyard](https://github.com/Licoy/sshyard)，源码 `c243da1`（AGPL-3.0-only）。
> 对照版本：2native-ssh-mcp `1032697`（v1.10.0）。
> 方法：评审阶段为两边源码阅读；落地阶段在本项目重写实现并跑单测/集成/基准验证（数据见“落地记录”）。SSHYard 未在本机运行。

SSHYard 是纯 Go 的桌面 SSH/SFTP/AI 客户端，许可证 AGPL-3.0-only；本项目是 ISC。本文只记录设计思路和取舍，相关代码、文案和测试都需要按本项目重写，不复制对方内容。

## 结论

可吸收的体验项有 4 个，性能项有 3 个值得讨论、1 个以上传过滤为代表的桌面习惯项应当暂缓。体验上最优先的是**登录 Shell 中立化与启动确认**和**审批闸门升级**；性能上最确定的是**通道被拒绝时的回退**与**每次 SFTP 操作独立通道的池化**，后者吞吐收益需要基准实测。

**落地结果（v1.11.0）：** 1–4 全部落地（POSIX `sh` + 启动标记/`COMMAND_START_UNCONFIRMED`；AST 审批 + `similar` + diff 预览 + 审计元数据；`import-ssh-config`；内嵌 Skill/`install-skill`、`hostkey forget`、`bastionGuidance`）；5.1 落地回退共享客户端与每操作通道池；5.3 keepalive 改为流量判活；另落地热重载取消在飞 dial 与 pprof 热点优化。5.2 流式目录枚举按建议**暂缓**，先设单次 100000 文件上限；5.4 上传过滤继续暂缓；审计 `Prepare` 严格模式未加（保持现有 buffered 失败语义）；审核模型暂缓。细则与基准见文末“落地记录（v1.11.0）”。

| # | 类别 | 吸收点 | 建议 | 代价 | 解决的问题 |
|---|---|---|---|---|---|
| 1 | 体验 | 登录 Shell 兼容 + 启动确认 | 现在做 | 0.5–1 人日 | fish/csh 下 POSIX 包装失败、假成功、超时杀不掉进程 |
| 2 | 体验 | 审批闸门升级：AST 分级、可读弹窗、会话内同类允许、审计元数据 | 现在做（分两阶段） | 2–4 人日 | 现有正则误报/漏报；重复弹窗疲劳；文件编辑看不到上下文 diff；审计缺风险信息 |
| 3 | 体验 | SSH config 解析升级 + `import-ssh-config` | 紧接着 | 2–3 人日 | 引号、`Key=Value`、多 IdentityFile、Match、多跳 ProxyJump 解析不全；主机配置靠手抄 |
| 4 | 体验 | 内嵌 Skill + `install-skill`；主机密钥指纹与堡垒机指引 | 紧接着 | 1–2 人日 | 新用户手工拷 Skill；主机密钥报错缺指纹和清理入口；堡垒机拒绝信息不解释 |
| 5 | 性能 | 每次 SFTP 操作独立通道池（有界、复用、取消隔离、拒绝回退） | 先做回退，通道池配基准 | 2–3 人日 | 单 SFTP 会话串行处理；通道被拒直接失败；取消牵连同会话操作 |
| 6 | 性能 | 流式目录枚举与分批规划 | 先设上限，特大目录再上 | 2–3 人日 | 全树先扫描占内存、拖慢首字节；代价是先验总进度变弱 |
| 7 | 性能 | keepalive 把同期任意服务器流量算存活 | 按需 | 0.5–1 人日 | 慢链路/大传输时 keepalive 回复可能被误判超时 |
| 8 | 兼容 | 上传过滤（`.gitignore`/系统文件） | 暂缓，默认关闭 | 0.5–1 人日 | 与 agent “完整复制”的预期冲突 |

如果只做三件：做 1、2、5。第 1 项改动边界清晰，直接消掉一类难排障的假成功；第 2 项能消掉已实测的误报/漏报，是审批体验提升最大的部分；第 5 项先落“通道拒绝回退共享客户端”，几乎确定是兼容性收益，再把通道池吞吐交给基准数据决定。

## 1. 登录 Shell 兼容与启动确认

### 现状

`runExecCommand` 把整条命令包进 POSIX Shell 语法（`echo $$ > pidfile; trap ...; cd ... && ...`，`internal/manager/exec.go:185-201`、`internal/manager/kill.go:26-36`），再通过 `session.Start(commandToRun)` 交给远端。OpenSSH 用用户的登录 Shell 解释这串命令；登录 Shell 是 fish/csh 时，POSIX 语法可能直接报错或按另一种语义解析：

- PID 文件可能没有生成，超时/输出超限时 `killRemoteCommand` 拿不到进程组，in-band signal 经常被 sshd 忽略，远端进程泄漏。
- 包装命令的语法错误或提前退出，可能与用户命令的退出码混在一起；调用方只看到 exit code 0 或一段空输出，无法区分“命令跑了”和“登录 Shell 没接受包装”。
- 同样的 POSIX 包装还出现在后台启动/停止（`internal/manager/background.go:390-527`）、内部清理脚本（`internal/manager/kill.go:41-57`）和能力探测/校验（`probe.go` 走 `runCommandInternal`，最终进 `runExecCommand`）。`base64`/`jq` 探测、传输校验都会受影响。

`transportMode: shell` 是交互式 Shell 通道（`internal/manager/shell.go:69-128`），其就绪标记和脚本同样依赖 POSIX 语法；这条路径面向堡垒机，不在本次 `sh -s` 改造范围内，但文档需要继续标明其 Shell 前提。

### SSHYard 的做法

- `ExecScriptStarted` 固定发送 `sh -s`，脚本正文放到 stdin（`internal/session/exec.go:29-36`）。登录 Shell 只看到合法的 `sh -s`，无论用户命令里是什么语法，都由 POSIX `sh` 解释。
- 每个命令生成随机前缀，包装脚本在执行用户命令前向 stderr 打印 `PID` 或 `PGID` 标记（`internal/ai/remote/remote.go:378-395`）；可用 `setsid -w` 或 `perl setpgrp` 时记录进程组，否则退回自身 PID。
- 输出经过 `markerWriter` 流式剥离标记（`internal/ai/remote/marker.go:13-66`）：登录横幅可以出现在标记前且没有换行；标记前缀可以跨两个 SSH 包；只认并剥离第一个合法标记，之后用户输出里的同名文本不能改变停止目标。
- 用户命令用 `sh -c -- "$1" </dev/null` 执行，stdin 明确是 EOF，避免命令吃掉 `sh -s` 后续脚本。
- 如果进程以 0 退出却始终没有收到合法标记，返回 `ErrStartUnconfirmed`（`internal/ai/remote/remote.go:44-45`、`marker.go:58-65`），调用方知道“启动未被确认”，不能当作成功。

### 建议吸收

- 把所有内部生成、经 SSH exec 通道执行的脚本统一改为 `sh -s` + stdin（传输校验、能力探测、后台启动/停止、清理、超时杀进程用的辅助脚本）。`scriptFile` 仍按用户选定的解释器执行暂存脚本，只是外层包装走同一入口。
- 每次执行随机前缀 + `PID`/`PGID` 标记写 stderr，跨包流式剥离；停止/超时使用标记里的 PID/PGID，不再依赖远端 PID 临时文件。
- 退出码为 0 但无合法标记时返回明确的 `COMMAND_START_UNCONFIRMED`（沿用 `COMMAND_LINT_FAILED` 的命名风格），在 `executionState`/`guidance` 里写明“命令可能没有开始，先核对远端状态再决定是否重试”。
- 用户命令在 `sh -c` 下执行，这是行为变化：远端命令解释器从“用户的登录 Shell”统一为 POSIX `sh`。需要同步 `docs/AGENT_GUIDE.md`、`docs/FEATURES.md`、`docs/HUMAN_GUIDE.md` 和 Skill 的转义章节：依赖 bash/zsh 语法的命令由调用方显式写 `bash -c '...'`；同时写清 `transportMode: shell` 不走这条路径。
- PTY 模式下 stdout/stderr 合并，标记需要从合并流中剥离并验证不会被 PTY 回显带进结果；这是实现和测试要覆盖的重点。

### 改造点与验证

改动集中在包装脚本、启动会话、输出读取与停止路径，不涉及白/黑名单、审计内容和新工具参数。

验证矩阵需要覆盖：

- 登录 Shell 为 fish/csh/bash/zsh 的远端：普通命令、多行脚本、`dir` 参数、后台任务启动/读取/停止、能力探测、上传后校验。
- 登录横幅、标记跨包、输出里伪造标记文本、exit 0 无标记、超时清理（远端无残留进程）、命令本身以非零退出。
- PTY 开/关两种模式；`scriptFile`、`scriptCleanup` 行为不回退。
- `go test -tags integration` 现有 exec/background/escape 用例全部重跑。

代价约 0.5–1 人日。

## 2. 审批闸门：AST 分级、可读弹窗与会话内同类允许

### 现状

`approval.IsDestructive`（`internal/approval/approval.go:107-170`）做的是字符串层面的切分和正则匹配：按 `&&`、`||`、`;`、`|`、换行、`&`、括号切开，不解析引号；剥掉 `sudo`/`env` 等前缀后看第一个词。用临时测试探针跑现状（测试文件已删除）得到：

- 误报：`echo "a && rm -rf /"` 被判为破坏性命令，因为引号内的 `&& rm -rf /` 被当成独立段。
- 漏报：`sh -c 'rm -rf /'`、`sudo -u root rm -rf /`、`env FOO=bar rm -rf /`、`xargs -I{} rm {}`、`find /tmp/x -delete`、`git clean -fdx`、`truncate -s 0 /etc/passwd`、`python3 -c '...'` 全部判为非破坏性。

弹窗方面：`requestConfirmation` 只发 bool `confirm`（`internal/tools/approval_gate.go:99-142`），同一条命令重复执行就重复弹窗；file-edit 只显示路径和 1500 rune 截断预览（`internal/tools/approval_gate.go:200-225`、`internal/tools/file_edit.go:63-74`），`write` 覆盖已有文件时没有上下文，`replace` 只显示 old/new 片段，`rollback` 只显示 changeId。

审计记录目前包含命令/会话/审批结果/退出码/错误码和文件编辑的路径、changeId、前后哈希、mode（`internal/manager/commandlog.go:48-100`）；缺风险等级、类别、决定人和耗时/输出字节。审计目录用 `0755` 创建（`commandlog.go:176`），文件是 `0600`。

### SSHYard 的做法

- **Shell AST 分级**：`internal/ai/policy/shell.go:277` 用 `mvdan.cc/sh/v3/syntax` 解析；`syntax.Walk` 展开管道、条件、循环、子 Shell、命令替换、重定向、参数展开、`sudo`/`env`/`xargs`/`sh -c` 等包装，未覆盖语法和未知命令直接标 `Unknown`（`shell.go:363-430`）。`internal/ai/policy/engine.go` 把结果归为 `readonly/low/medium/high/critical/unknown` 并携带类别、原因和路径前缀；例如 `systemctl restart` 是 medium/service，`rm` 和 `find -delete` 是 high/delete，根目录删除和 `reboot` 是 critical。
- **策略分层**：用户的模式（Ask/Review/Full）只决定阈值；Critical 永远询问；Unknown 在 Ask/Review 下询问且不允许“同类允许”，在 Full 下即使放行也标红并写审计。文件写入在 Ask 模式显示 diff 且不提供“同类允许”。
- **同类允许**：只在 Low/Medium 且 `Similar` 允许时出现，按 `category + 前缀/目录` 匹配（`internal/ai/policy/gate.go:370-403`），High/Critical/Unknown 永不匹配；授权只存在进程内会话状态，不落盘。
- **文件 diff 预览**：`internal/ai/agent/diff.go` 生成 3 行上下文的 unified diff；LCS 单元格超过 250,000 时退化为块级 diff，新建文件显示全文；界面只显示有上限的 diff（`internal/app/aiview.go:1180-1320`）。
- **审计**：记录 `category/risk/decider/verdict/duration_ms/output_bytes`，文件写入另记 `diff_hash` 与增删行数，不记 diff 正文和输出内容（`internal/ai/policy/record.go:12-40`）；文件 `0600`、目录 `0700`；`Prepare` 在执行前打开当月审计文件，打不开就拒绝执行（`internal/ai/audit/log.go:57-120`）。
- **审核模型**：`internal/ai/policy/review.go` 只接受严格 JSON 的 `allow|ask`，附在 `UNTRUSTED OUTPUT` 边界里的终端输出只能当数据；解析失败、超时或模型不可用都退回询问。这个依赖外部模型，见第 6 节“不建议首版吸收”。

### 建议吸收

分两阶段，第一阶段先替换分类器和补展示，第二阶段再上多选弹窗与同类允许。

**阶段 1：分类器与展示**

- 用 `mvdan.cc/sh/v3/syntax` 重写内置分类器：产出 `{risk, category, reason, scope}`。解析失败、动态生成的脚本、未知命令一律为 `unknown`，不能自动判为无害。
- 保留现有配置层的用户规则优先级：`approvalExemptPatterns` 最高，`approvalPatterns` 次之（命中就把风险提升到需要询问）；内置规则在两者之下。保持 `approvalMode: "ask-destructive"` 的现有承诺：日常读写自动放行，破坏性类别和 `unknown` 询问。
- 把 `echo "a && rm -rf /"`、`sh -c 'rm -rf /'`、`sudo -u root rm -rf /`、`env FOO=bar rm -rf /`、`xargs -I{} rm {}`、`find ... -delete`、`git clean -fdx`、`truncate -s 0 ...`、`python3 -c ...` 全部做成回归用例；再补重定向覆盖关键文件、管道进 shell、命令替换、`eval`、`su -c`、未知选项等。
- 弹窗正文固定展示：连接名与 `host:port`、可读等效命令、风险等级/类别/原因。命令正文沿用现有可读等效形态和 500 rune 截断，不做额外包装；文件内容与 diff 预览在 `redactSecrets` 开启时走同一脱敏入口。
- file-edit 的弹窗预览改为 unified diff：
  - `write` 新建：显示全文，设行数/字节上限并明确标注截断。
  - `write` 覆盖/`replace`：若远端当前文件可读且是合法 UTF-8，读取当前内容与新内容生成 3 行上下文 diff；读取失败或超过 256 KiB 时退回“新内容/old-new 片段 + 无法生成精确 diff”的提示，并在提交时仍依赖 `ifSha256`。
  - LCS 设单元格上限，超过时退化到整块替换 diff；`redactSecrets: true` 时 diff 走同一脱敏入口；截断时必须写“预览不完整”。
  - 不把 diff 正文写进审计，只增加 `diffSha256`、`diffAdded`、`diffRemoved` 这类统计。
- 审计 `AuditRecord` 增加可选字段：`risk`、`category`、`decider`、`durationMs`、`outputBytes`（以及上面文件编辑的 diff 统计）。字段为空时从 canonical JSON 中省略，保证旧哈希链继续通过 `audit-verify`；新增字段参与新记录的哈希计算并补固定哈希测试。新目录按 `0700` 创建，已有目录在安全时收紧；文件继续 `0600`。

**阶段 2：多选弹窗与同类允许**

- elicitation schema 增加字符串枚举 `decision: once | similar | deny`，消息里说明 `similar` 的覆盖范围与有效期。mcp-go 的 `RequestedSchema` 接受任意 JSON Schema，但客户端对枚举字段的渲染能力不一：返回缺失或无法识别的 `decision` 时按拒绝处理，只有客户端明确声明不支持 elicitation 时才沿用现有 fail-open（并附提示）。
- `similar` 只对可重复、可恢复的非致命类别提供（例如服务重启、单个临时目录/指定目录内的常规操作，以及用户通过 `approvalPatterns` 主动加宽的中等风险命令）；Critical、整树递归删除、权限/网络配置、`unknown` 不提供。文件写入继续每次确认并展示 diff。
- 同类授权的键是 `连接 + MCP 会话 + category + 前缀/目录`：用 `server.ClientSessionFromContext` 拿客户端会话标识，HTTP 下不同客户端互不共享；只在内存里保存，连接断开、配置热重载涉及该连接、或客户端会话结束时清除。`approvalPatterns` 或模式变更后，旧授权不继续生效。
- 授权匹配要求目标仍在同一目录/同一前缀内，拒绝带 `..` 越界、通配到根目录或前缀不匹配的命令；命中授权时在结果提示里标明 `approval: accepted-similar`，审计记 `decider=user`、`approval=accepted-similar`，便于事后区分“一次允许”和“同类允许”。

**暂不做首版的内容**

- 自动审核模型：MCP Server 拿不到用户和 agent 的对话上下文，且要引入外部模型接入、密钥、计费、延迟和离线退化；先把“不信任的终端输出只作为数据、严格 JSON、失败即询问”作为以后接入时的约束记下来。
- 审计 `Prepare` 严格模式：执行前预打开日志文件，失败即拒绝执行。它改变现有 buffered 审计的失败语义，建议作为单独的严格开关讨论，不与本次弹窗升级捆绑。

代价：阶段 1 约 1.5–2.5 人日，阶段 2 约 0.5–1.5 人日。

## 3. SSH config 解析升级与 `import-ssh-config`

### 现状

`internal/sshconfig/parser.go` 是面向“解析单个别名”的最小实现：

- 按空白切第一个字段，`Key=Value` 形式直接忽略；用 `strings.Index(line, "#")` 截断注释，引号里的 `#` 也会被截断；不支持带引号的路径和值。
- 不识别 `Match` 块；`Match` 行会被当成一个未知键塞进前一个 `Host` 块，块内后续指令可能落入前一个 Host 的配置。`Match` 的条件语义完全没有建模。
- 只保留第一个 `IdentityFile`，不保留多个 Key；不识别 `IdentitiesOnly`；只展开 `~`，不支持 `%d/%u/%h/%r/%n` 等 token。
- `ProxyJump` 只接受单个别名，多跳、`user@host`、`host:port` 直接硬报错（`parser.go:67-82`）；`Include` 支持简单通配和 visited 去重，但没有深度上限，也按“关闭当前 Host 块后插入”处理，和 OpenSSH 的在块内展开语义不完全一致。
- 配置只能通过 `--ssh` JSON/旧式键值参数手写，或手工编辑 `--config-file`；没有从 `~/.ssh/config` 生成草稿/写回配置的入口。

### SSHYard 的做法

- `internal/sshconfig/sshconfig.go` 支持 `Key=Value`、引号和转义、`#` 注释，扫描时按 Host/Match 块保存；遇到 `Match` 置匹配块标记并在解析别名时跳过；支持 Include 最大深度 16、按出现位置展开、相对路径与 `~`/glob。
- 保留全部 `IdentityFile` 并展开 token（`%d` 本地主目录、`%u` 本地用户、`%h` 主机名、`%r` 远端用户、`%n` 别名、`%%`），记录 `IdentitiesOnly`；`ProxyJump` 解析成有序跳转链 `Hop`，支持多跳和 `user@host:port`；不能吸收的指令收进 `Unsupported` 列表，解析错误带 `文件:行号`（`sshconfig.go:105-200, 402-461`）。
- `internal/app/importer.go` 先给出主机预览：选择/重命名/分组、同地址+端口+用户的冲突标出，冲突动作默认 `skip`，可选 `overwrite` 或 `keep beside`（另起一个条目）；`IdentityFile` 映射成密钥引用，跳板机递归补齐；不复制密码，只导入主机元数据与密钥引用。
- SSHYard 的桌面存储模型和我们的单文件 JSON 配置不同，我们吸收的是解析能力与导入交互的安全边界。

### 建议吸收

**解析器升级（先做）**

- 重写 `internal/sshconfig` 为带行号的结构化解析器：支持引号/转义、注释规则、`Key=Value`、`Host` 模式（保留已有 `*`/`?`/`!` 语义）、跳过 `Match` 块、`Include` 深度上限与按位置展开、错误收集 `path:line`。
- 保留多个 `IdentityFile`、`IdentitiesOnly`、token 展开、多跳 `ProxyJump`（`[]Hop`）和 `Unsupported` 指令列表。`Lookup` 的旧调用方可以继续拿到主字段（例如首个可用 IdentityFile），新增能力由导入器和列表接口使用。
- 为 `HostKeyAlias`/`UserKnownHostsFile` 等暂不映射的指令写入 `Unsupported` 并在预览展示，避免静默忽略。

**新增 CLI `import-ssh-config`（不新增 MCP 工具）**

`2native-ssh-mcp import-ssh-config [--ssh-config-file <path>] [--config-file <path>] [--host <pattern>...] [--write] [--conflict skip|overwrite|rename]`

- 默认只打印草稿预览与每台主机的状态/警告，加 `--write` 才写回配置；详细行为：
  - 预览列：别名、HostName、Port、User、IdentityFile 数量、跳转链、将被跳过的指令和原因。
  - `privateKey`：按展开后的绝对路径映射。现配置只有一个 `privateKey`，多个 IdentityFile 时选第一个存在且可读的文件，其余在预览里列为未导入；不读取、不内嵌密钥正文，不触碰 passphrase。
  - `via`：单跳 ProxyJump 指向已存在或本次同时导入的连接名；多跳跳转链若每一跳都能解析为已有/本次导入的连接，就按顺序建立 `via` 链（我们的 `ValidateVias` 已支持链式 via）；无法补齐时在预览里标明并跳过该主机，不静默截断。
  - 不复制密码、`ProxyCommand`、`LocalCommand` 等可执行指令；只写 host/port/user/privateKey/via/visible metadata 等安全字段；凭据仍走现有 `${ENV}` 引用或人工补充。
  - 冲突按连接名/别名检测：`skip`（默认）、`overwrite`、`rename`（另取 `alias-2` 并列出新名）。写回时按 JSON 键级合并，保留未涉及连接及其未知字段；先写临时文件并保留原文件备份，再原子替换，权限 `0600`；目标文件不是合法配置 JSON 时拒绝写入并给出可粘贴的 JSON 片段。

验证：解析器单测覆盖引号/注释/`Key=Value`/Match/Include 深度/token/多跳/Unsupported；导入器测试覆盖预览不落盘、三种冲突策略、不写密码、`via` 链、`0600` 写入和热重载后立即可用。

代价约 2–3 人日。

## 4. 内嵌 Skill、`install-skill` 与连接报错指引

### 现状

- `skills/2native-ssh-mcp-agent` 和 `skills/2native-ssh-mcp-helper` 只在仓库里，二进制没有 `go:embed`，用户要自己找到仓库并复制到客户端 Skill 目录。
- 主机密钥不匹配错误（`internal/manager/hostkey.go:75-135`）只给 `host:port`、密钥类型和 `known_hosts` 路径，缺收到的当前指纹、期望的旧指纹和行号，也没有命令行清理入口；用户只能自己手改 `~/.ssh/known_hosts`。
- 交互式堡垒机（例如 JumpServer）在无 PTY 的 exec/SFTP 通道上可能返回 “No PTY requested.” / “please select one of the assets” 之类的拒绝文本，我们当前会把它当普通命令输出或 SFTP 失败，agent 不知道下一步该怎么办。

### SSHYard 的做法

- `internal/app/skill.go` 内嵌 Skill；只处理已经存在的 `~/.claude`、`~/.codex`、`~/.agents`，路径是 `<root>/skills/<name>/SKILL.md`；逐级 `Lstat` 拒绝符号链接；已有文件必须带本工具的归属标记/描述前缀，否则标为冲突并跳过；写文件用同目录临时文件 + `rename` 原子替换；状态分为未安装/最新/过期/冲突/不可用，过期内容自动刷新。
- `internal/app/knownhosts.go` 和 `internal/session/knownhosts.go` 管理已知主机：变更错误带新密钥类型/指纹与旧 `known_hosts` 文件行号，界面列出受信任密钥及所属连接并可删除。
- `internal/app/aitools.go:148-175` 识别交互式堡垒机拒绝标记，在结果里补充说明：这条通道无法穿过菜单，需要人类在终端选择资产，或改用客户端的终端模式。

### 建议吸收

- 用 `go:embed` 把两个 Skill 编进二进制；新增 CLI：
  - `install-skill [--target claude|codex|agents|all] [--status] [--remove]`。只处理根目录已存在的客户端，不创建 `~/.claude` 等顶层目录；目录/文件逐级 `Lstat`，遇 symlink 或非普通文件直接报冲突；只接管带归属标记（如 `<!-- managed-by: 2native-ssh-mcp ... -->`）或约定描述前缀的文件。已有自有文件内容与内嵌版本不一致时标为 stale，普通安装自动刷新；不带标记的同名文件视为用户文件，跳过并报告，不覆盖。写入用同目录临时文件 + `rename` 原子替换；`--status` 报告每个目标的状态，`--remove` 只删除带标记的文件。不新增 MCP 工具，工具集合保持 5 个。
- 主机密钥体验：
  - 不匹配错误补充旧指纹（`known_hosts` 中的期望键，SHA-256）、收到的新键类型与指纹、文件路径和第几行；未知主机错误补充收到的指纹。
  - 新增小型 CLI `hostkey forget <host[:port]>`（支持 `--config-file` 以解析该连接使用的 `known_hosts` 路径），显式删除匹配行；连接流程保持自动校验，绝不自动改写。
- 堡垒机指引：
  - 当 exec 输出/SFTP 错误精确命中已知交互式堡垒机拒绝标记时，在结果或错误里补一段指引：说明该主机需要交互选择资产，建议用 `transportMode: "shell"` + `commandTemplate`（见 HUMAN_GUIDE）或由操作者在终端选择；不要在无法确认时猜测。
  - 把同样的说明写进 agent Skill，避免 agent 在拒绝后原样重试。
- Skill 同步更新第 1 节带来的命令解释器变化（统一 POSIX `sh`，bash 语法需显式调用 `bash -c`）。

代价约 1–2 人日。

## 5. 性能优化评估

先列出已经对齐、不重复吸收的能力，避免把已有实现再当新方案：

| 能力 | 本项目现状 |
|---|---|
| 单文件并发读写/流水线 | 自研 `copyConcurrent` 按 `sftpConcurrency` 分块并发；下载大文件走 `pkg/sftp` 的 `WriteTo` 流水线（`internal/manager/sftp.go:1228-1248`）；上传走独立 `#cw` 客户端并启用 `UseConcurrentWrites`，`MaxConcurrentRequestsPerFile` 与 worker 数量绑定 `sftpConcurrency`（`sftp.go:748-790`） |
| SFTP 客户端复用 | `sftpPool` 缓存 base/`#cw`/dedicated 客户端，空闲 5 分钟 TTL；`sftpDedicatedConn` 为会话级 overlay 网关提供独立 SSH 连接（`sftp.go:610-745`） |
| 目录并发与失败隔离 | `runDirectoryTransfer` 默认 4 个文件并发（`sftpFileConcurrency`），每文件独立 `.part` + `posix-rename`、续传、去重、sha256 校验、`Lstat` 拒绝 symlink、保留 mode（`sftp.go:397-584, 823-1218`） |
| 取消与 keepalive | 传输 ctx 取消会关闭当前 SFTP 客户端；keepalive 单请求在途，不用重启堆积请求（`internal/manager/heartbeat.go`） |
| 状态化脱敏、后台幂等、热重载、Skill 边界 | 已在 WingSH 评审后落地，本文不重复评估 |

下面四项是 SSHYard 里尚未对齐、且可能带来收益的设计。

### 5.1 每次 SFTP 操作独立通道池（建议先做回退，再做通道池）

#### SSHYard 的做法

- `internal/sftpsvc/operation_pool.go`：以底层 `*ssh.Client` 为粒度管理独立 SFTP 操作通道。等待打开的在途通道上限 `maxPendingOperations = 4`；取消后未能中止的 SSH 打开记入 `abandoned`，已全部放弃时返回 `ErrOperationsBusy`，避免无法取消的通道打开在后台无限堆 goroutine。空闲通道最多保留 2 条，60 秒超时关闭。
- `internal/sftpsvc/read_session.go:39-245`：`operationClient` 优先复用空闲通道，否则新建；`withOperation` 给每次操作独占通道，ctx 取消只关闭本次通道；复用到的空闲通道若已失效且操作幂等，则在全新通道上重试一次；只回收无未完成请求的普通 SFTP 通道。`sudo`、SCP 回退等特殊客户端不进入池。
- `internal/sftpsvc/queue.go:506-600`：传输默认用独立通道（fresh），服务器拒绝新通道或池忙时回退到共享客户端继续，而不是让上传/下载失败；新通道/共享通道的健康状态分别归还。

#### 本项目的缺口

- 目录传输把同一个基础 `*sftp.Client` 传给每个文件任务；下载目录时所有文件共享这一条 SFTP session（单文件 `WriteTo` 本身有流水线，多文件并发最终仍落到同一个 SFTP 服务端会话）。上传大文件会为并发写另开 `#cw` 客户端，但每个文件各自尝试打开，服务端拒绝第二条通道时整个上传失败。单服务端会话在高延迟或高吞吐场景是否成为瓶颈需要实测，不能直接假定。
- 共用连接上打开 `#cw` 客户端失败会直接让整个上传失败（`sftp.go:904-927`）。当服务端 `MaxSessions` 很小（例如 1）或限制 SFTP 会话数时，基础 SFTP 客户端明明可用，却因为开第二条通道被拒而失败。这是确定的兼容性问题，也是本项最值得先落地的一部分。
- 当前 `sftpPool` 以“整次传输独占一个客户端”为粒度：同一连接上的并发调用各自新建客户端，释放时只留一个，重复的关闭。它没有连接级的通道打开上限/取消计数，也没有针对“单次操作复用通道”的抽象。

#### 建议吸收

分两步：

1. **回退共享客户端（先做，收益确定）**：当新开 `#cw`/额外 SFTP 通道返回 `OpenChannelError`、`ErrOperationsBusy` 或池达到上限时，回退到已打开的基础 SFTP 客户端继续操作；上传不启用并发写时走保守路径，结果和日志标注“已退回共享通道”。避免把服务端的会话数限制误报成传输失败。同时保留 `sftpDedicatedConn`：dedicated 连接上的通道池归属于该独立 SSH 连接，不与共享连接混用。
2. **每操作通道池（配基准决定吞吐默认值）**：
   - 在底层共享 `*ssh.Client` 上建立通道池：每次文件/目录项操作借一条独立 SFTP 通道；保留 sequential-safe 与 `UseConcurrentWrites` 两类选项，续传写不能落到可能留空洞的并发写通道。
   - 有界参数沿用 SSHYard 的量级作为起点：在途打开上限 4、取消弃单计数、空闲上限 2、空闲超时 60 秒；对空连接清理和取消开放做测试，保证不泄漏 goroutine/通道。
   - 无效空闲通道只对幂等操作（只读、可重放的读/列举/下载）重试一次；上传提交、`posix-rename`、文件编辑提交和续传写入不自动重试。
   - 传输默认使用自己的通道，服务器拒绝时执行第 1 步的回退；取消只关闭借出的那条通道，不关闭底层 SSH 连接和其他正在进行的操作。
   - 保留现有 `MaxConcurrentRequestsPerFile`、`sftpConcurrency`、`sftpFileConcurrency` 的语义；如果目录并发 × 单文件并发让服务端压力过大，加连接级在途请求预算，而不是隐式降级。

#### 验证与决策标准

- 集成环境模拟 `MaxSessions 1` / 低会话上限：目录上传和单文件上传都能通过回退完成，日志可见，结果不丢文件。
- 并发隔离：两个并发 SFTP 操作中取消一个，另一个仍完成；取消瞬间不泄漏 goroutine（对比测试前后 goroutine 数）。
- 基准：分别在 localhost 和高延迟链路（例如 `tc netem delay 50ms`）下测单个 16 MiB 文件与 100–500 个 1 MiB 文件的目录传输；记录吞吐、耗时、服务端 CPU 和 SFTP 服务端进程数。localhost 基准用于确认没有回退，高延迟结果用于决定通道池默认开关。
- 边界：空闲通道按 TTL 关闭；通道打开被取消后计数最终归零；shell 模式仍明确拒绝 SFTP。

代价约 2–3 人日（含回退、池化和测试基准）。

### 5.2 流式目录枚举与分批规划（条件吸收）

#### SSHYard 的做法

`internal/sftpsvc/dirpager.go` 不先构造完整目录树：打开独立 SFTP 会话，按 SFTP READDIR 回复分页读取目录（单回复约百个名字），用 64 KiB `bufio` 读取、单回复上限 1 MiB、超时 30 秒；调用方消费到需要的条目后提前停止，剩余回复不再读取。`compare.go` 利用这个分页器按目录成对列举，可对忽略目录/类型不匹配的子目录整棵剪枝，且只比较元数据。

#### 本项目的缺口

- `uploadDirectory` 先 `filepath.WalkDir` 全量收集 `[]transferTask` 和总字节数（`sftp.go:439-481`），`downloadDirectory` 先 `sftpClient.Walk` 全树再开始传输（`sftp.go:512-553`）。内存占用随文件数线性增长，传输首字节要等整棵树枚举完。
- 收益限于超大目录树（数万到百万文件、远端高延迟）；普通规模下先验总字节数换来准确的 `percent` 进度和聚合结果，是现有体验的优点。

#### 建议吸收

- 暂不作为默认路径，先为目录传输补上规模保护（例如超大目录的任务数/内存提示或分批阈值），避免异常目录导致内存失控。
- 需要时再做“扫描 + 流水线”：边读取 READDIR 页边把已枚举文件送入 `runDirectoryTransfer`，只保留在途批次；进度在枚举完成前按已发现文件数报告，完成后回填总量。保留每文件原子落盘、失败隔离、`files`/`failed` 聚合和排序稳定。
- 如果采用原始 SFTP 分页，需要自行维护 READDIR 报文读取/超时/提前停止；不要为少量目录规模把默认路径复杂化。阈值触发（先保留精确扫描，超过阈值切流式）比全量切换风险小。

代价约 2–3 人日；收益依赖真实目录规模，建议先收集用户侧目录大小分布再排期。

### 5.3 keepalive：任意服务器流量算存活（按需）

- 现状：`runKeepaliveRound` 在 `interval + 5s` 宽限内只等 `keepalive@openssh.com` 的回复（`internal/manager/heartbeat.go:5-65`）。在慢链路或正在大流量传输时，keepalive 请求或其回复可能排在大批数据之后，宽限期内容易超时；命令在途时我们只标 unhealthy，下一步可能断开一个实际仍在工作的连接。
- SSHYard 的 `internal/session/pool.go:149-200` 在 keepalive 回复超时的同等时间窗口内检查 `heardCount`，只要期间收到任何服务器流量（数据、窗口更新）就视为存活；健康但繁忙的连接不会被误判。
- 本项目要为底层 `net.Conn` 加读取字节计数并挂到 `dial` 返回的客户端上，保持现有“单探测在途”语义；仅在一侧持续收流、完全无法回请求的极端情况下可能漏判。收益是减少慢链路误断，代价约 0.5–1 人日，复杂度主要在连接包装和测试，按需排期。

### 5.4 上传过滤与目录比较（暂缓）

- SSHYard 的 `internal/uploadfilter/filter.go` 可选跳过 `.git`/系统文件（`.DS_Store`、`._*`、`Thumbs.db`、`desktop.ini`），并按目录缓存 `.gitignore` 规则；`compare.go` 只按元数据比较两侧目录，缺失/更新/类型变化分开列出，再决定传输。
- 这些默认服务于桌面人工上传“只同步需要的文件”；本项目的 agent 上传默认承诺“目录全量复制”，默认开启过滤会让 `.gitignore` 或系统文件丢失出乎调用方预期，且新增工具参数违背 schema 瘦身方向。
- 暂缓。若后续有真实需求，做成连接配置层开关（非工具参数）、默认关闭，并在结果里报告 `skippedByFilter` 数量与样例；目录比较/仅覆盖较旧文件会引入新的同步语义，等有明确同步需求再单独设计。

## 6. 不建议吸收或暂缓的部分

| SSHYard 设计 | 处理 | 原因 |
|---|---|---|
| 桌面 UI：标签/终端模拟、主题、RDP、串口、ADB、备份、托盘、开机启动、更新器 | 不吸收 | 桌面客户端范围；本项目是 MCP Server，没有对应 UI 和进程模型 |
| 跨主机内存中转（Relay 传输） | 不吸收 | 用户已明确否决跨主机单次调用，爆炸半径过大；传输仍是单连接内 upload/download |
| 桌面传输队列、ZMODEM、状态栏流量采样 | 不吸收 | 属于桌面交互与 UI 展示；MCP 调用已有进度通知和后台日志 |
| 独立 HTTP API `/api/v1` 与在线 `/skill` 下载端点 | 不吸收 | 本项目 HTTP 传输已经提供 MCP Streamable HTTP；Skill 用内嵌 + CLI 安装，不增加 REST 面和鉴权面 |
| MCP host allowlist UI / token 轮换 UI | 不吸收 UI | 我们的 `--config-file` 就是白名单，热重载已处理移除与停用；但可借鉴“移除主机时取消在飞 dial”，见下方小项 |
| 自动审核模型（Review 模式） | 暂缓 | 依赖外部模型配置/密钥/网络，拿不到用户的原始请求上下文；先把严格 JSON、失败询问、终端输出不可信边界记录下来 |
| 传输失败自动重试与退避队列 | 暂缓 | 保持失败对 agent 可见，由调用方按幂等键/恢复语义决定重试；隐藏重试会放大副作用 |
| 没有 `posix-rename` 时静默覆盖回退 | 暂缓 | 现有目标存在时必须走 `posix-rename`，避免非原子覆盖窗口；兼容模式需单独定义语义 |
| 目录同步比较（只覆盖较旧/按内容摘要） | 暂缓 | 会改变现有“按大小+mtime 去重、其余强制覆盖/续传”的传输语义；等明确同步需求再设计 |
| 上传过滤 | 暂缓 | 见 5.4，默认过滤违背 agent 全量复制预期 |

两个可以后续单独评估的小设计：

- **热重载取消在飞 dial**：`EnsureConnected`/`Connect` 的 dial 在连接表外等待时，热重载移除连接后仍可能把已完成的连接写回 `m.clients`（`internal/manager/manager.go:426-461`、`internal/manager/reload.go:346-355`），造成已删除连接短暂泄漏。SSHYard 在主机白名单变化时取消对应 in-flight dial（`internal/app/mcp.go:151-238`）。可改为为每次 dial 绑定可取消 context，完成写回前校验配置代际。约 0.5 人日。
- **审计 `Prepare` 严格模式**：把“执行前先确认当月审计文件可写，写不了就拒绝执行”做成显式连接开关；默认保持现有 buffered 行为，避免改变失败语义。

## 后续优化清单

- [x] 登录 Shell：内部脚本走 `sh -s`，随机前缀 PID/PGID 标记跨包剥离，`COMMAND_START_UNCONFIRMED`；覆盖 fish/csh/bash、PTY、后台、超时清理与 `scriptFile`
- [x] 审批分类器换 `mvdan.cc/sh/v3/syntax` AST 分级，补齐误报/漏报回归样本，保留用户正则优先级
- [x] file-edit 审批预览改 unified diff（3 行上下文、截断标注、脱敏、LCS 上限），只审计 diff 统计
- [x] 审批多选弹窗 `once/similar/deny`，同类允许限会话作用域、可清除、禁止用于 Critical/Unknown/文件写入
- [x] 审计增加可选 `risk/category/decider/durationMs/outputBytes/diffSha256/diffAdded/diffRemoved`，目录收紧到 `0700`，旧哈希链继续可校验
- [x] SSH config 解析升级（引号/`Key=Value`/Match/Include 深度/多 IdentityFile/token/多跳 ProxyJump/Unsupported）
- [x] 新增 `import-ssh-config` CLI：预览、冲突策略、`privateKey`/`via` 映射、不复制密码、`0600` 原子写
- [x] `go:embed` 两个 Skill + `install-skill`（存在性、归属、symlink 拒绝、原子写、stale 刷新、status/remove）
- [x] 主机密钥错误展示旧/新指纹与行号，新增 `hostkey forget`；堡垒机拒绝标记识别与指引
- [x] SFTP 新通道被拒/池忙时回退共享客户端，修复低 `MaxSessions` 环境传输失败
- [x] 评估并实现 SFTP 操作通道池（有界打开、空闲复用、取消隔离、幂等重试）；高延迟链路（>50 ms RTT）实测待补，localhost 基准确认无回退
- [x] keepalive 流量判活（宽限窗口内任意服务器流量算存活，保持单探测在途）
- [x] 热重载移除/修改连接时取消在飞 dial，并在写回前校验连接代际与配置表
- [ ] 超大目录流式枚举与阈值触发（条件启动）——本轮暂缓，以单次 100000 文件上限守卫替代，保留准确总字节进度
- [ ] 审计 `Prepare` 严格模式（执行前预打开日志失败即拒绝）——暂缓，保持现有 buffered 失败语义
- [ ] 上传过滤/目录同步比较——继续暂缓（见 5.4）

## 落地记录（v1.11.0）

- **实现落点**：`internal/approval/`（`ast.go`/`classify.go`/`paths.go`/`rules.go`/`services.go`，`assessWithAST` 主路径、`legacyPatterns` 仅解析失败兜底）；`internal/tools/approval_gate.go`、`similar_grants.go`、`file_diff.go`、`file_edit.go`；`internal/manager/startmarker.go`、`audit_canonical.go`、`bastion.go`、`hostkey.go`、`traffic.go`、`sftp_op_pool.go`、`sftp_fallback.go`、`sftp_directory_limits.go`、`reload.go`；`internal/sshconfig/{parser,tokenize}.go`、`internal/importer/`、`internal/hostkey/`；`skills/{embed,install}.go`、`main_{import,skills,hostkey}.go`。
- **验证**：WSL Ubuntu 22.04（Go 1.27.1）`go test -race ./...` 全绿；`go test -tags integration ./internal/manager/` 320 项 PASS（50.6 s，含 `TestBackgroundLogCapIntegration`、目录并发/续传、MaxSessions 回退、审批 similar、文件 diff 等用例）；`golangci-lint run ./...` 0 issues；`go vet -tags integration ./...`、`TestStructureGate` 通过；MCP stdio e2e 覆盖 import/skill/hostkey/审批/文件编辑/审计校验。
- **pprof 优化前后（2026-12-18，Ryzen 5 4600H，`Benchmark*` 单轮）**：`AuditCanonicalHash` 8085→1049 ns（2450 B/48→448 B/2 allocs）；`CommandLogAppendChain` 13012→5423 ns；`CommandLogAppendBuffered` 11151→4053 ns；`OutputCompress1MiB` 624→420 µs；`StripANSIAnsi1MiB` 1941→1133 µs；`RedactPlain1MiB` 2042→1172 µs；`RedactWithSecrets1MiB` 4283→2386 µs；`BuildCommandResultPlain1MiB` 682→476 µs；`BuildCommandResultANSI1MiB` 2776→1637 µs；`BuildCommandResultRedact1MiB` 5273→3142 µs；`KVScanner1MiB` 2394→1375 µs。完整表见 [DEVELOPMENT.md](../DEVELOPMENT.md#基准测试)。
- **canonical JSON 兼容性**：手写固定字段顺序编码，差分测试对比旧 `map+encoding/json`；Go 1.27 对非法 UTF-8 输出字面 U+FFFD，与旧链字节差异只在测试参照中归一化，生产编码器不变，旧链继续可验证。
- **暂缓决策**：5.2 流式目录枚举（单次上限 100000 文件先兜底，保持先验总字节进度与聚合语义）；审计 `Prepare` 严格模式；上传过滤；Review 自动审核模型；传输失败自动重试。

## 附录：源码索引

| 主题 | SSHYard | 2native-ssh-mcp |
|---|---|---|
| 登录 Shell 与启动确认 | `internal/session/exec.go`、`internal/ai/remote/remote.go`、`internal/ai/remote/marker.go` | `internal/manager/exec.go`、`internal/manager/kill.go`、`internal/manager/background.go`、`internal/manager/shell.go`、`internal/manager/probe.go` |
| 审批与策略 | `internal/ai/policy/engine.go`、`shell.go`、`gate.go`、`record.go`、`internal/ai/agent/diff.go`、`internal/ai/audit/log.go`、`internal/app/aiview.go` | `internal/approval/approval.go`、`internal/tools/approval_gate.go`、`internal/tools/file_edit.go`、`internal/manager/commandlog.go` |
| SSH config 与导入 | `internal/sshconfig/sshconfig.go`、`internal/app/importer.go` | `internal/sshconfig/parser.go`、`internal/config/cli.go`、`main.go` |
| Skill 与主机密钥 | `internal/app/skill.go`、`internal/app/knownhosts.go`、`internal/session/knownhosts.go`、`internal/app/aitools.go` | `skills/2native-ssh-mcp-agent/`、`skills/2native-ssh-mcp-helper/`、`main.go`、`internal/manager/hostkey.go` |
| SFTP 通道池与回退 | `internal/sftpsvc/operation_pool.go`、`internal/sftpsvc/read_session.go`、`internal/sftpsvc/queue.go` | `internal/manager/sftp.go` |
| 目录分页与过滤 | `internal/sftpsvc/dirpager.go`、`internal/sftpsvc/compare.go`、`internal/uploadfilter/filter.go` | `internal/manager/sftp.go` |
| 连接存活与热重载 | `internal/session/pool.go`、`internal/app/mcp.go` | `internal/manager/heartbeat.go`、`internal/manager/dial.go`、`internal/manager/manager.go`、`internal/manager/reload.go` |
| 未吸收 | 桌面 UI/终端/隧道/RDP/串口/ADB/备份/托盘/更新器、`internal/app/` 的界面与本地产物、`internal/session/metrics.go` | — |

## 证据边界

评审阶段结论来自两边源码阅读与一次临时分类器探针（测试文件已删除）；SSHYard 未在本机运行。v1.11.0 落地阶段的验证证据为：WSL Ubuntu-22.04（Go 1.27.1）`go test -race ./...` 全绿、`go test -tags integration ./internal/manager/` 320 项 PASS、`golangci-lint run ./...` 0 issues、`go vet -tags integration ./...`、`TestStructureGate`、MCP stdio e2e，以及本机录制的 pprof 优化前后基准（`Benchmark*`）。未覆盖的边界：高延迟链路（>50 ms RTT）的 SFTP 通道池吞吐收益仅以 localhost 基准确认无回退，未做真实测量；超大目录（>100000 文件）按上限直接拒绝，未实现流式枚举；macOS/Windows 端到端仅由 CI/本机单测覆盖；后台日志上限的长时间远端磁盘效果未做长时压测。代价估算保留为粗略量级，以实际提交与测试为准。
