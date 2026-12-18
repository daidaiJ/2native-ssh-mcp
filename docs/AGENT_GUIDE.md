> [English](AGENT_GUIDE.en.md)

# 2native-ssh-mcp — Agent Guide

SSH-based MCP server (Go). Remote command execution + file transfer as MCP tools. stdio or streamable HTTP. **Credentials never belong in MCP client config args** — see Secure setup.

> Human-readable version: [HUMAN_GUIDE.md](HUMAN_GUIDE.md)

## Tools

### execute-command
| Param | Type | Req | Notes |
|---|---|---|---|
| `cmdString` | string | ✅\* | shell 命令；argv 模式下是程序本身。`cmdString` 与 `scriptFile` 至少给一个 |
| `args` | string[] | | argv 模式：每个参数由服务端逐字引用后交给程序，不经 shell 解析（空格/引号/`$`/反斜杠/`*` 原样送达）；与 `scriptFile` 互斥 |
| `scriptFile` | string | | 本地脚本：读取后经 SFTP 暂存到远端 `/tmp` 再执行（有 shebang 直接运行，否则用 `scriptInterpreter`，默认 `sh`）；与 `cmdString`/`args` 互斥 |
| `directory` | string | | Working dir (`cd -- '<dir>' && ...`)；argv 模式下改工作目录的唯一手段 |
| `connectionName` | string | | Name or alias from list-servers；**必填**，除非配置了名为 `default` 的连接 |
| `timeout` | number | | ms; overrides `commandTimeoutMs` (default 120000) |
| `background` | boolean | | Run detached, return `sessionName`/`logPath` immediately |
| `idempotencyKey` | string | | Background only; optional 1-128 byte key. Same key + same command/directory returns the existing job (`reused=true`); different command → `IDEMPOTENCY_CONFLICT`; closed job → `JOB_PURGED`. Unknown submit returns `submissionState:"unknown"`, key/session/paths and `stage`/`admission`/`nextAction` |

`lintMode`、`scriptCleanup`、`pty`、保活时长都是**连接配置项**（见 [HUMAN_GUIDE](HUMAN_GUIDE.md) 的配置表），不作为工具参数暴露：这些值配一次就长期有效，agent 每次显式传只是徒增 token。

\* `cmdString` 不再是 schema 必填项：`scriptFile` 单独调用时它为空，两个都不给会被拒（`COMMAND_VALIDATION_FAILED`）。

- Whitelist/blacklist regexes per connection; rejected → `COMMAND_VALIDATION_FAILED`（argv 模式按**原始参数**拼出的命令行匹配，不受引用影响）。
- **Non-zero exit is a normal result, not an error** — read `exitCode` from the text (`[exit code] N`). Errors are reserved for validation/connect failures, `COMMAND_TIMEOUT`, `OUTPUT_LIMIT_EXCEEDED`, and `SSH_CONNECTION_LOST`.
- **Successful results render as sectioned text by default** — real newlines: `stdout`, then `[stderr]`, `[exit code] N`, and a spill notice when output was persisted. Set `"resultFormat": "json"` on a connection to switch successful results to the structured CommandResult JSON; error paths always stay JSON. `session action=read`/`list` 与 `list-servers` 同样遵循该开关：默认只发文本，`json` 时只发 JSON——同一份数据不再发两遍。
- **省略 `connectionName`（走 `default` 连接）时，响应会带上实际命中的连接摘要**：文本格式首行为 `connection=default host=<ip> port=<port> aliases=<...>`（无别名则省略），JSON 格式则多出 `connection`/`host`/`port`/`aliases` 字段；后台任务启动响应同样带这一行，**失败结果**（后台启动失败、file-transfer 失败、参数校验失败）也带这些字段。传了 `connectionName` 或 `sessionName` 的调用不重复此信息（`sessionName` 生效时 `connectionName` 被忽略，会话自身已指明主机）。
- **用户命令统一在 POSIX `sh` 下执行**：内部包装脚本用 `sh -s` 下发（登录 Shell 是 fish/csh 也不影响），依赖 bash/zsh 语法的命令显式写 `bash -c '...'`；`transportMode: shell` 仍要求 POSIX 兼容交互式 Shell。退出码 0 却未见合法启动标记时返回 `COMMAND_START_UNCONFIRMED`（`status: start_unconfirmed`、`executionState: unknown`、带 `guidance`）——先核对远端状态，不要当作成功。
- **An interrupted call is not a command that did not run.** Timeout, output limit, cancellation and connection loss return `executionState` and a `guidance` string naming the next step, together with `replaySafe: false`. `executionState: "started"` (timeout / output limit / cancelled) means the command did run and its outcome is unknown; `executionState: "unknown"` (`SSH_CONNECTION_LOST`, retriable=false) means it may never have started, may still be running, or may have finished. Verify the remote state (process, service, or an idempotent query) before retrying; never replay a command that is not safe to run twice. The error JSON carries the partial `stdout`/`stderr` either way.
- Output cap `maxOutputBytes` (default 10 MB, **stdout+stderr combined**) → `OUTPUT_LIMIT_EXCEEDED` (the remote command is aborted when the cap is hit); timeout → `COMMAND_TIMEOUT`.
- **截断会明说，不要把返回内容当成完整输出**：命中上限的错误 JSON 带 `truncated: true`、`clippedBytes`，`message` 写明返回内容不完整；文本结果尾部有 `[output truncated] ... incomplete`。轻压缩会在正文里写明中间省略，落盘预览会写明“preview is not the complete output”。看到这些标记时，需要完整内容就换用 `grep`/`head`/`tail`/重定向到远端文件，或读 `outputFile`/`logPath`，不要根据残缺输出下结论。
- **Light compress** (default): outputs ≥ `outputCompressThreshold` (4096 B) get head/tail lines + dedup; disable with `"outputCompressLight": false`. See `skills/2native-ssh-mcp-agent` for agent-side habits.
- **ANSI stripped by default**: colors/progress escapes are removed from all output (exec, shell, background reads); disable per connection with `"stripAnsi": false`.
- Connections **lazy**; after command kept alive per the connection's `keepAliveMs`（默认 10 分钟，`-1` 表示执行完即断），idle expiry closes.
- 每条执行的命令都会追加到连接的审计日志文件（防篡改哈希链 JSONL；`list-servers` 展示的 `recent=` 最近 3 条来自内存窗口，默认 20 条，且 `commandLogOnlySuccess: true` 时只显示成功命令）——**不含输出**。
- **同批次的工具调用是并发执行的——没有顺序保证。** 有依赖关系的操作（上传 → 验证 → 重启）必须拆成多次顺序调用。详见 `skills/2native-ssh-mcp-agent` 的 "Operational traps" 一节（pgrep 自匹配、sudo 无 TTY、覆盖运行中的二进制）。

#### Escaping：三种交出命令的方式

引号写错是**静默**的——外层 shell 吃掉 `$1`，命令照样 exit 0、输出看着合理。别手写嵌套引号，选形态：

| 形态 | 什么时候用 | 远端实际执行 | 审计记录里存的是 |
|---|---|---|---|
| `cmdString` | 短命令、参数干净 | 原样文本 | 原样文本 |
| `cmdString` + `args` | 任一参数含空格/引号/`$`/`\`/`*`，或参数来自变量 | 服务端逐参数单引号引用 | 同一命令行的**可读等效**（只加必要的引号，如 `grep -rn 'foo bar' /etc`） |
| `scriptFile` | 超过两三行的脚本 | `sh /tmp/.2native-ssh-mcp-<name>-<rand>.sh`（有 shebang 时直接跑该文件） | 脚本正文本身，首行是注释头：来源、暂存路径、解释器 |

- 白/黑名单、破坏性分类器、审批弹窗、审计记录看的都是**可读等效命令**（argv 的原始参数、脚本正文），不是引用后的执行串，也没有任何 base64 包装——审计日志里能直接照抄重跑。
- `scriptFile` 暂存到 `/tmp/.2native-ssh-mcp-<basename>-<rand>.sh`（模式 0700，`<target>.part` + rename 原子落盘）；上传发生在审批和白/黑名单通过之后，拒绝的调用不会在远端留下文件。连接的 `scriptCleanup: false` 留档排查，注意它是**远端**文件。
- 后台模式同样适用：清理写成 `(exit $rc)` 子壳，保住脚本自身的退出码（裸 `exit` 会跳过后台 starter 的 `echo $? > exitfile`）。
- lint 只跑 `cmdString`（shell 模式）：argv 模式已经逐参数引用，不存在 shell 语法；脚本的语法错误由远端解释器自己报（带行号）。

### file-transfer
One tool, `action` param. Progress via `notifications/progress` when client sends `_meta.progressToken` (throttled ~100 ms, final 100% always).

| Param | Type | Req | Notes |
|---|---|---|---|
| `action` | string | ✅ | `upload` \| `download` |
| `localPath` | string | ✅ | Under `localPathMode` scope (default: cwd + `allowedLocalPaths`; `list` = only `allowedLocalPaths`; `any` = unrestricted) |
| `remotePath` | string | ✅ | Absolute POSIX; under `allowedRemotePaths` if set |
| `connectionName` | string | | Name or alias from list-servers；**必填**，除非配置了名为 `default` 的连接 |
| `force` | boolean | | Skip dedup/resume, full transfer |

- **Dedup**: destination matches (size+mtime) → skipped. **Resume**: partial destination → continue. Download = temp + atomic rename, stamps remote mtime.
- Growing source: tail appended after main copy.
- Concurrent SFTP (16×32 KB per file by default; `sftpConcurrency`/`sftpChunkSize` per connection). Directory transfers move several files at once (`sftpFileConcurrency`, default 4; per connection or `$global`), so a tree of small files is not serialized behind per-file round trips. Single-file transfers verify sha256 on both sides by default; `sftpVerifyChecksum: false` skips that full remote read at the cost of the content check.
- SFTP 通道池与回退：并发传输按操作借用独立 SFTP 通道（底层 `*ssh.Client` 粒度有界池：在途打开上限 4、空闲上限 2、空闲 60 秒关闭）；复用到的空闲通道若损坏且操作幂等（读/列目录/下载）会在新通道重试一次，上传提交/`posix-rename`/续传写等副作用操作不自动重试。新通道被拒（如 `MaxSessions 1`）或池满时回退到已打开的基础 SFTP 客户端（上传退回顺序写），结果带 `fallbackShared: true`，日志可见。
- 目录传输上限 **100000 个文件**（先规划任务数），超限直接失败并提示拆分目录或打包。keepalive 以宽限窗口内收到的任意服务器流量（数据、窗口更新）判活，慢链路或大传输中不误判。
- `sftpDedicatedConn: true`（每连接或 `$global`）：SFTP 单开一条 SSH 连接。sshd 前有影子容器/会话级 overlay 的网关会丢弃复用 shell 会话写入的文件，传输后文件消失时开这个；连接懒创建、空闲 5 分钟回收、复用前探活。
- 重接会话恢复上下文时优先跑 `history`：连接开了 `historyFromLog` 的话，远程历史过少（<10 条，exec 模式通常为 0）会自动从 MCP 命令日志补齐（尾部去重，`historySupplemented` 字段计数）。
- **省略 `connectionName`（走 `default` 连接）时**，成功响应与 execute-command 相同：文本首行为 `connection=default host=<ip> port=<port> aliases=<...>`，JSON 里多 `connection`/`host`/`port`/`aliases` 字段；传输失败的结果也带这些字段。
- 输出里的 `\xNN` 转义和 `nonUtf8: true` 标记表示远程输出不是有效 UTF-8（如 GBK）；需要可读文本时远程 `iconv -f gbk` 转换。
- Local path outside the `localPathMode` scope → `LOCAL_PATH_NOT_ALLOWED` with a scope message ("not within the allowed local paths for this connection"); a `..` escape is reported separately as "Path traversal rejected".

### file-edit
Small UTF-8 text files (≤ 256 KiB) over SFTP (exec mode only). One tool, `action` param: `read` | `write` | `replace` | `rollback`.

| Param | Type | Req | Notes |
|---|---|---|---|
| `action` | string | ✅ | `read` / `write` / `replace` / `rollback` |
| `remotePath` | string | ✅ | Absolute POSIX path under `allowedRemotePaths` if configured; symlinks/directories are rejected |
| `connectionName` | string | | Name or alias; same default rule as execute-command |
| `ifSha256` | string | replace ✅; write for overwrite | 64-hex sha256 from `read`. `write` creates a new file when omitted and requires a matching hash to overwrite; `replace` always requires it. Mismatch → `FILE_CONFLICT` before any write |
| `content` | string | write ✅ | Full UTF-8 file content; empty string allowed |
| `oldText` | string | replace ✅ | Exact text to replace; must occur exactly once (0 or >1 → `FILE_CONFLICT` with `occurrences`) |
| `newText` | string | | Replacement text for `replace`; may be empty to delete `oldText` |
| `changeId` | string | rollback ✅ | `changeId` returned by write/replace |
| `idempotencyKey` | string | | Optional for write/replace; same key + same path/ifSha256/request returns the recorded result (`reused=true`), different params → `IDEMPOTENCY_CONFLICT` |

- `read` returns raw `sha256`, `mode` (e.g. `"0644"`), `size`, `text`; non-UTF-8 or >256 KiB fails (`FILE_NOT_UTF8` / `FILE_TOO_LARGE`). With `redactSecrets: true`, `text` is redacted (`redacted: true`) while `sha256` stays the raw hash; `write` and `replace` still work from caller-supplied `content`/`oldText` (do not derive them from redacted text unless that is what you intend to write).
- `write` creates a new file when `ifSha256` is omitted (mode 0600) and atomically overwrites an existing one when `ifSha256` matches (mode preserved). Providing `ifSha256` for a missing target or omitting it for an existing target → `FILE_CONFLICT`.
- `replace` replaces one unique `oldText` occurrence in an existing file; requires `ifSha256`, rejects non-UTF-8 or >256 KiB results. `write`/`replace` both write a same-directory hidden temp (chmod 0600 first), verify its sha256, re-check the target state (hash+mode, or absence for create), `posix-rename`, then verify the final hash+mode. `FILE_CONFLICT` → re-read and retry; `REMOTE_STATE_UNKNOWN` → inspect before retrying.
- Backup: existing-file writes/replaces store a local backup in the state dir (default `.ssh-mcp-state`, `--state-dir` or `$global.stateDir`; directory 0700, files 0600, 7-day TTL, bounded count/bytes), **before** commit. **Backups may contain plaintext secrets** — protect the state dir like credentials. Newly created files have no backup record file.
- `rollback` restores the backup only if the remote file still matches `afterSha256`+mode; for a file created by `write` it removes the file only when it still matches `afterSha256`+mode (result has `deleted: true`). Repeated rollback after success is idempotent; mismatch → `FILE_CONFLICT`.
- `approvalMode: "ask-destructive"` gates `write`/`replace`/`rollback` (and create) with an elicitation showing path + a 3-line-context unified diff preview (LCS > 250000 cells degrades to a block diff marked incomplete, truncated at 6000 runes, redacted with the same path as output), full text for new files, or changeId for rollback; decline/timeout → no modification. **文件编辑永不提供 `similar` 同类授权**。
- Audit records carry `remotePath`, `changeId`, `beforeSha256`, `afterSha256`, `mode`, plus diff stats `diffSha256`/`diffAdded`/`diffRemoved` (never file content).

### list-servers
无参数。返回**服务器**（元数据、状态、最近几条已记录命令）与**活动会话**。先调它来选 `connectionName` 或 `sessionName`——最近命令历史也有助于从上一个会话恢复上下文。**readOnly**。

连接建立后（约一秒内）会多一段 `capabilities=base64,jq`：远端 `base64` / `jq` 的探测结果（探测命令是**可读的单行命令**，不做任何编码；`$global.autoProbe: false` 或连接级 `autoProbe: false` 会关掉探测并显示 `capabilities=not probed (autoProbe=false)`）。用途：需要搬运含特殊字符的 payload 或拼 JSON 时，先看这台机器支持哪个，而不是失败一次再试。

### session
One tool, `action` param. Exec-mode connections only.

| action | Required | Notes |
|---|---|---|
| `open` | `sessionName`, `connectionName` (new) | Idempotent; `background=true` + `cmdString` starts long-running job; optional `idempotencyKey` (1-128 bytes) for idempotent start/persistence |
| `read` | `sessionName` | Poll background log; optional `maxBytes`, `offset` (negative/omitted = continue, `0` = re-read from start), `waitMs` (block up to 30s for new output or job exit). `offset`/`totalBytes` are absolute (counted from the job's first byte); once the remote log has been trimmed the header also reports `droppedBytes`/`logMaxBytes` and the body carries the kept beginning, an omission marker and the newest bytes |
| `close` | `sessionName` | Stop background job, release shell (**idempotent** — closing an already-closed session succeeds) |
| `list` | — | All sessions; optional `connectionName` filter |

会话摘要与 `open`/`list` 响应均带实际主机（`host=<ip>:<port>`，JSON 的 `host`/`port`/`aliases` 字段）——default 连接上的会话也能一眼看出在哪台机器。

**Long tasks: `execute-command` with `background: true`** detaches the command via a background session and returns `sessionName` + `logPath` immediately (a random `bg-*` session is created if none given). Poll with `session action=read` (`waitMs` blocks for new output instead of returning empty). Equivalent: `session action=open` with `background=true` + `cmdString`. Add the connection's `"pty": true` for jobs that require a TTY (wrapped in `script`, exit code preserved). Do NOT `nohup ... &` or `setsid` through a foreground `execute-command` — those die with the exec channel. Background jobs are started detached (no PTY, new session) and **survive connection drops**; after a drop the session shows `disconnected=true` and `read`/`execute-command` reconnect automatically. Only `action=close` kills the remote job.

**Finished background jobs keep their session** (and remote log) for 60 min — `close` it to release. `read` returns `logPath` (remote log) and `exitCode` once the job finished; `offset=0` re-reads from the start. Shell channels and CWD are in-memory; **background job records persist** in the local state dir (default `.ssh-mcp-state`, `--state-dir` / `$global.stateDir`): after a restart `session action=list/read/close` rebuilds the logical background session from the registry (command hash + paths only, no command body; 7-day TTL cleanup), and an `idempotencyKey` retry returns the existing job (`reused=true`). Unknown start responses carry `submissionState:"unknown"`, `idempotencyKey`, `sessionName`, paths and `stage`/`admission`/`nextAction`: retry with the same key to check/take over rather than launching a duplicate. Re-opening `background=true` on a finished session is rejected with the `logPath` — `close` first, or read the old log. Background reads redact statefully (incomplete trailing line/PEM held until the next read; >64 KiB unbroken line masked; UTF-8 rune boundaries preserved; `offset` remains raw-byte based). **If the connection is down, `close` cannot confirm the remote job stopped**: the session stays listed with `orphaned=true` and the close returns a retriable error — retry `close` after the connection is back. BG log/pid/exit files use a one-time random suffix (`/tmp/.2native-ssh-mcp-<name>-<id>.log`); always use the returned `logPath`, never guess a fixed path. The remote log is **capped** (connection's `backgroundLogMaxBytes`, default 8 MiB): past the cap the oldest bytes are trimmed and counted (`droppedBytes`), while the first 64 KiB of the output stay available, so a chatty job cannot fill the remote `/tmp` — a read that lands in the trimmed region returns the kept beginning, an omission marker and the newest bytes. A read cut short by `maxBytes` reports `truncated: true` and `remainingBytes`, and says so in the text header and trailing note — continue from the returned `offset` instead of assuming the chunk is everything.

### execute-command (with optional session)
| Param | Notes |
|---|---|
| `sessionName` | When set, runs in named session (CWD persists); use `session action=open` first |
| … | Same as before: `cmdString`, `args`, `scriptFile`, `directory`, `connectionName`, `timeout`, `background` |

**Background workflow:**
```
session(action=open, sessionName=logs, connectionName=dev, background=true, cmdString="tail -f /var/log/syslog")
session(action=read, sessionName=logs)          # repeat until running=false
session(action=close, sessionName=logs)
```

**Stateful workflow:**
```
session(action=open, sessionName=deploy, connectionName=dev)
execute-command(sessionName=deploy, cmdString="cd /app && git pull")
execute-command(sessionName=deploy, cmdString="npm ci")
session(action=close, sessionName=deploy)
```

## Config (per connection, JSON)

```json
{
  "$global": {
    "allowInsecureConfigPerms": true,
    "resultFormat": "text",                // 所有连接的默认输出形态："text"（默认）或 "json"
    "backgroundLogMaxBytes": 8388608,      // 后台会话远端日志的默认上限
    "stateDir": ".ssh-mcp-state"           // 本地状态目录：后台任务登记表、file-edit 备份（--state-dir 优先）
  },
  "dev": {
    "host": "10.0.0.1", "port": 22, "username": "root",
    "password": "${SSH_MCP_PASSWORD}",
    "description": "Development environment jump host",
    "business": "Order/Payment integration testing",
    "aliases": ["dev-box", "development"],
    "notes": "Read-only primarily; avoid heavy queries during peak hours",
    "commandWhitelist": ["^ls ", "^cat "],
    "commandBlacklist": ["rm -rf"],
    "approvalMode": "auto",                  // 或 "ask-destructive"：破坏性命令先经 MCP elicitation 征询人类
    "approvalPatterns": ["terraform\s+destroy"],   // 用户追加"要问"的 regex
    "approvalExemptPatterns": [],            // 用户豁免"不问"的 regex，优先级最高
    "allowedLocalPaths": ["C:/data"],
    "allowedRemotePaths": ["/tmp", "/home"],
    "localPathMode": "cwd",                    // or "list" / "any"
    "transportMode": "exec",                   // or "shell" (bastion)
    "commandLogSize": 50, "commandLogDir": "logs", "commandLogOnlySuccess": true,
    "sftpConcurrency": 16, "sftpChunkSize": 32768,
    "sftpFileConcurrency": 4, "sftpVerifyChecksum": true,
    "algorithms": {"kex": ["curve25519-sha256"], "cipher": ["aes128-ctr"]},
    "hostKeyCheck": "accept-new",            // or "strict" / "none"
    "knownHostsFile": "~/.ssh/known_hosts",   // JSON 连接对象里的 hostKeyCheck/knownHostsFile 现已生效
    "keepaliveIntervalMs": 10000, "keepaliveCountMax": 3,
    "commandTimeoutMs": 120000, "connectionTimeoutMs": 30000, "sftpTimeoutMs": 300000,
    "maxOutputBytes": 10485760,
    "outputCompressLight": true,
    "outputCompressThreshold": 4096,
    "outputSpillThreshold": 8192,          // full output at/above this goes to a local file; -1 disables
    "outputSpillDir": ".ssh-mcp-out",      // local spill directory (~ is expanded)
    "stripAnsi": true,
    "scriptCleanup": true,                 // scriptFile 跑完删除远端暂存脚本（被打断时可能残留）
    "scriptInterpreter": "sh",             // 无 shebang 的暂存脚本用哪个解释器
    "lintMode": "warn",                    // off / warn(默认) / strict：命令下发前的结构检查（只有配置文件能改）
    "keepAliveMs": 600000,                 // 执行完保活多久（默认 600000 = 10 分钟；-1 = 执行完即断）
    "backgroundLogMaxBytes": 8388608,      // 后台会话远端日志上限（默认 8 MiB；-1 表示不裁剪）
    "autoProbe": true,                     // 连接建立后探一次远端 base64/jq（list-servers 展示）；远端会记录每条命令的连接可关掉
    "redactSecrets": false,                // opt-in: masks password=/token=/Bearer/PEM (~200ms per MiB of secret-bearing output)
    "commandTemplate": "sudo -n <quotedCommand>",
    "pty": false, "tryKeyboard": false
  }
}
```

Auth: password | privateKey (+passphrase, `SSH_MCP_PASSPHRASE` env) | agent (`SSH_AUTH_SOCK`, `"pageant"` on Windows) | keyboard-interactive (`tryKeyboard`：2FA 挑战实时弹窗到触发连接的 MCP 会话；无人应答时回退 `SSH_MCP_2FA_CODE`，再不行由服务器拒绝认证，不会挂死). Proxy: `proxy` (socks5/http/https) or legacy `socksProxy`.

## Usage rules

- **`tryKeyboard` 的连接，2FA 弹窗只出现在建立连接的那次调用**：连接保活期内（默认空闲 10 分钟断开）复用连接不会再弹；一旦空闲重连或连接掉线，下一次 execute-command 会重新弹窗。无人值守/后台任务（心跳、空闲过期后的自动重连）没有弹窗上下文，直接走 `SSH_MCP_2FA_CODE` 兜底——长任务建议该环境变量始终配置。
- **`list-servers` 显示 `via=<name>` 的连接不可直连**：它经跳板连接的 direct-tcpip 隧道（OpenSSH ProxyJump），本机到目标的 TCP 从不存在；跳板挂掉会报带跳板名的错误，重试即自动重连跳板。这与 `commandTemplate: "ssh jumphost …"`（远端再 exec 一层 ssh）是两条路，不要混用。

- **Foreground `timeout` must exceed the real runtime** — the connection's `commandTimeoutMs` (default 120000) applies otherwise; a longer build needs `timeout` ≥ its duration or it will be cut off with `COMMAND_TIMEOUT`. On timeout the remote process group is killed by PID (channel Signal is only a fallback — OpenSSH often ignores it), so timed-out commands do not leak remote processes.
- **exec runs without a PTY by default** — a PTY makes tools like docker/npm behave as if interactive and can cause SIGHUP issues on long tasks, so it is opt-in via the connection's `"pty": true`. Background jobs never use a PTY unless that setting is on.
- **Non-zero exit is a normal result** — check `exitCode`; do not treat `[exit code] 1` as a transport failure.
- **`approvalMode: "ask-destructive"` 的连接**：`list-servers` 会标注 `approval=ask-destructive` 与本客户端是否支持 elicitation。分类以 Shell AST + 子命令语义为主（`sudo/env/nohup/setsid/nice/stdbuf/time/exec/timeout/command/xargs/eval/sh -c/su -c` 等结构展开、管道、重定向、命令替换），正则仅解析失败时兜底；风险分 `readonly/low/medium/high/critical/unknown`，`medium` 及以上触发弹窗（提示带连接名、实际 host:port、可读等效命令、风险/类别/原因）。选项 `decision: once|similar|deny`（兼容旧 `confirm`）：拒绝/取消则命令不执行，返回 `"executed": false`，不要重试；`similar` 仅当 `Risk==medium`、scope 合法（非根、无通配）且存在 MCP 会话时开放，键为「连接 + MCP 会话 + configGen + connGen + category + scope」，内存保存，连接断开/配置热重载/重连后失效，命中结果附 `approval: accepted-similar`。弹窗超时按拒绝；只有客户端未声明 elicitation 或传输失败才 fail-open（结果尾部带提示，此时应先征询用户再发破坏性命令）。
- **堡垒机拒绝标记**：输出或错误命中 `No PTY requested` / `please select one of the assets` 等标记时，结果附 `bastionGuidance`（`[bastion]` 文本段）：改用 `transportMode: "shell"` + 合适的 `commandTemplate`，或让操作者在交互终端选资产；状态无法确认时不要盲目重试，也不要假设命令已执行。
- **`SSH_CONNECTION_LOST` is not replay-safe** — the command may have partially executed; inspect the partial `stdout` 与 `executionState` before deciding to retry.
- **过滤放在远端。** 把原始数据搬进对话是最贵的一条路：用 `grep`/`awk`/`head`/`wc`（或 argv 模式、`scriptFile` 暂存脚本）让远端先做筛选，只把结论带回来。已经拉回来的大输出在本地 spill 文件里——直接 Grep 那个文件，不要重跑命令。
- **看到截断标记就补齐，不要基于残缺输出下判断**：`truncated: true` / `clippedBytes` / `[output truncated]` / `output compressed` / `remainingBytes` 都表示手里不是完整内容。按提示继续读（`session action=read` 用返回的 `offset`），或改用远端过滤/读本地 spill 文件。

## Secure setup (pick one — do NOT put credentials in MCP client args)

1. **Config file + env refs (recommended)**: `config.json` with `"password": "${SSH_MCP_PASSWORD}"`; set the env var in the MCP client or system. MCP config only has `--config-file`.
2. **Config file, locked perms**: plaintext `config.json`, `chmod 600` (Windows: restrict ACLs). MCP config only has `--config-file`.
3. **~/.ssh/config alias + agent**: `--host <alias>` only; credentials live in the user's SSH config/agent. No secrets anywhere in MCP config.

CLI-arg credentials (`--password` etc.) print a stderr warning — they're visible in process lists.

Config file permission check on startup (Unix `0600`/`0700`; Windows ACL). Override dev-only: `--allow-insecure-config-perms`, or `"$global": {"allowInsecureConfigPerms": true}` inside the config file (object format only).

`file-transfer` accepts **directories**: the tree transfers recursively (remote parents auto-created, per-file atomic upload, failures collected in `failed`), and single-file transfers are sha256-verified (`unverified` when the remote lacks sha256sum).

Output is **spilled to a local file** when stdout+stderr reach `outputSpillThreshold` (default 8 KiB): the result then only carries a short notice, the absolute path, size/line counts and a head+tail preview (first 8 and last 4 lines) — Read/Grep **that local file**, do not re-run the command or `cat` it remotely. Below the threshold, output ≥4 KiB is light-compressed. See [SECURITY.md](../SECURITY.md).

Secret redaction (Bearer tokens, PEM blocks, `password=`/`token=` lines) is **opt-in** via `"redactSecrets": true` — it is off by default because scanning secret-bearing output is expensive. When it is on, spilled files contain redacted content only.

### Helper CLIs
```bash
2native-ssh-mcp import-ssh-config [--ssh-config-file <path>] [--config-file <path>] [--host <pattern>...] [--write] [--conflict skip|overwrite|rename]
2native-ssh-mcp install-skill [--target claude|codex|agents|all] [--status] [--remove]
2native-ssh-mcp hostkey forget <host[:port]> [--known-hosts-file <path>] [--config-file <path>]
2native-ssh-mcp audit-verify --file <path> | --config-file <path>
```
- `import-ssh-config` 默认只预览；`--write` 前校验目标 JSON、保留 `$global` 与未涉及连接/未知字段、先备份再原子替换（`0600`）；`IdentityFile` 只取第一个存在且可读的文件，多跳 `ProxyJump` 逐跳解析并建立 `via` 链，不导入密码、`ProxyCommand`、`LocalCommand` 等可执行指令。
- `install-skill` 的两个 Skill 内嵌于二进制；只写入已存在的客户端根目录，拒绝 symlink；已有文件按 managed 归属标记判断，内容不同自动刷新（`stale`），无标记同名文件报 `conflict` 不覆盖，写入原子。
- `hostkey forget` 显式删除 `known_hosts` 匹配行（`--config-file` 可按连接名/别名解析主机端口与 `knownHostsFile`）。
- 审计目录 `0700`、文件 `0600`；`audit-verify` 退出码 2 表示断链或旧格式日志。

## Config hot reload

使用 `--config-file` 时默认开启（`--hot-reload=false` 关闭）：约每 1 秒按内容摘要检查配置文件，变化后重新走与启动相同的解析/校验/权限检查，再原子发布新连接表（`Manager.ReloadConfigs`）。

- **新增连接**立即可用；**删除连接**会断开并从会话表移除其命名会话；**修改连接**时，凭据/主机/端口/跳板/代理/算法/host key/保活等传输层变化会断开现有连接（命名会话保留为 `disconnected`，下次调用自动重连），纯策略/输出/审批/描述/别名/命令日志设置变化无需断连。
- **校验失败**（JSON 语法、白名单正则、alias 冲突、`via` 非法、权限等）会记录错误并**保留旧配置**；修正文件后再次变化会重试。
- `$global.resultFormat` 和 `$global` 默认值随重载生效；`--http-addr`、`--http-token`、`$global.httpAddr`/`httpToken` 需要重启 daemon（socket/鉴权中间件不热重建）；`$global.stateDir`/`--state-dir` 也只在启动时确定。
- 命令日志与连接名绑定：同一连接的日志文件不会重开（窗口/刷盘设置原地更新，避免哈希链断裂）；删除连接会退役其日志，保留已有审计文件。
- 重载、删除或修改连接时会取消对应在飞的 SSH dial（可取消 context）；dial 完成写回前校验连接代际与配置表，被新配置取代的旧连接会关闭客户端并返回可重试错误。

## Deployment

### stdio (MCP client spawns)
```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "command": "/path/to/2native-ssh-mcp",
      "args": ["--config-file", "/path/to/config.json"]
    }
  }
}
```

### HTTP daemon
```bash
2native-ssh-mcp start --config-file config.json --http-addr 127.0.0.1:8338
2native-ssh-mcp status | stop | kill
2native-ssh-mcp install   # Windows autostart (startup folder)
```
MCP client: `{"mcpServers": {"2native-ssh-mcp": {"url": "http://127.0.0.1:8338/mcp"}}}`

**/mcp auth**: loopback listen (default) needs no token. Non-loopback listen **requires** a Bearer token or the server refuses to start — sources in order: `--http-token`, env `SSH_MCP_HTTP_TOKEN`, `$global.httpToken` (config file). With a token, the client must send `Authorization: Bearer <token>` on every `/mcp` request (401 otherwise). Admin API is exempt (loopback + Host check only).

**Listen address**: sources in order: `--http-addr`, then `$global.httpAddr` in the config file, then `127.0.0.1:8338`.

Daemon semantics: refcount (first `start` = owner lease, never expires; extra `start` = guest lease with a **15 min TTL** refreshed by any authenticated `/mcp` request — all guest leases at once, regardless of which `start` created them; `stop` −1 removes a guest first, then the owner; exits at 0), PID file, admin API `/__admin/{health,status,refcount,shutdown}` (loopback client + loopback `Host` header required, `"name":"2native-ssh-mcp"` verified; `shutdown` additionally requires POST + `Content-Type: application/json`). The daemon never exits from idling — only count 0, `kill`, or a signal.

### Hot update (upgrade the binary without losing config)

**HTTP daemon** — clients auto-reconnect after the restart:
```bash
# 1. build the new binary (version stamped)
go build -o 2native-ssh-mcp.new.exe -ldflags "-X main.version=vX.Y.Z" .
# 2. graceful stop — refcount drains, server exits
2native-ssh-mcp stop
# 3. swap binaries (keep the old one as .exe~)
mv 2native-ssh-mcp.exe 2native-ssh-mcp.exe~ && mv 2native-ssh-mcp.new.exe 2native-ssh-mcp.exe
# 4. restart hidden — `start` is a blocking owner-lease command, never foreground it
wscript autostart.vbs                 # Windows (WMI launch with DETACHED_PROCESS: no console window); elsewhere: nohup 2native-ssh-mcp start ... &
# 5. verify
2native-ssh-mcp status && curl -s http://127.0.0.1:8338/__admin/health
```

**stdio** — the client owns the process, so the swap takes effect when the client respawns it:
```bash
go build -o 2native-ssh-mcp.new.exe -ldflags "-X main.version=vX.Y.Z" .
mv 2native-ssh-mcp.exe 2native-ssh-mcp.exe~ && mv 2native-ssh-mcp.new.exe 2native-ssh-mcp.exe
# Windows: a running exe cannot be deleted but CAN be renamed — the swap above works while running
```
Then restart the MCP server from the client (restart the session / reconnect the MCP server); each client process runs its own server. Verify with a test tool call through the client.

Gotchas: the generated `autostart.vbs` passes no port — the daemon takes its listen address from `$global.httpAddr` in the config file (`--http-addr` wins when given, `127.0.0.1:8338` when neither is set), so an `install` run no longer drops a hand-added port. It starts the daemon through WMI with a `Win32_ProcessStartup` carrying `DETACHED_PROCESS`, so the process has **no console window at all** — plain WMI creation is not enough (its console window is created shown, and the default terminal, Windows Terminal, displays it). `config.json` lives in the deploy dir and is never touched by an upgrade. If `stop` hangs on guest leases, `kill` is the hard fallback.

## Release workflow

Push an **annotated tag** → GitHub Actions builds 6 binaries (win/linux/darwin × amd64/arm64) + SHA256SUMS, creates a release whose notes = **tag message**:
```bash
git tag -a v1.0.1 -m "fix: ..."
git push origin v1.0.1
```

## Gotchas

- **Local WSL**: treat as a normal Linux SSH target (sshd in the distro, `host: 127.0.0.1`). Do **not** launch this server via `"command": "wsl"`. `file-transfer` `localPath` is the MCP process OS — on Windows use `D:\\...`, never `/mnt/c/...` or `\\\\wsl$\\...`; keep Linux builds under `/home`, not `/mnt/c` (9P). If Windows already binds :22, put WSL sshd on another port. NAT: WSL `127.0.0.1` ≠ Windows loopback (HTTP daemon on one side is unreachable from the other). Full recipe: [HUMAN_GUIDE.md](HUMAN_GUIDE.md#连接本地-wsl).
- Logs → **stderr** only (stdio protocol on stdout).
- Host keys verified against `known_hosts` by default (`hostKeyCheck: accept-new`): first contact is recorded (file + `~/.ssh` created automatically), later key changes fail with `SSH_HOST_KEY_MISMATCH` (retriable=false) carrying `receivedFingerprint`/`expectedFingerprint` (plus key types), `knownHostsFile`, `knownHostsLine`, `nextAction`; `strict` rejects unknown hosts (`SSH_HOST_KEY_UNKNOWN`) with `receivedFingerprint`, `knownHostsFile`, `nextAction`; `none` disables verification. A rekeyed server needs its stale `known_hosts` line removed with `hostkey forget` (or `hostKeyCheck: none`). `hostKeyCheck`/`knownHostsFile` inside a JSON config connection object are now honored (a mapping omission was fixed).
- Shell mode serializes commands per connection; no SFTP in shell mode. **`transportMode: shell` requires a POSIX `sh`-compatible interactive shell** (relies on `PS1`, `stty`, `printf`, `export`) — csh/tcsh/fish bastions must use `exec` + `commandTemplate` instead.
- Audit log files: `<dir>/<name>.jsonl`, append-only hash-chained JSON lines, rotated at 16 MiB / 10000 lines, survive restarts; verify with `2native-ssh-mcp audit-verify --file <path>`. The `recent=` window in `list-servers` comes from memory (last `commandLogSize`, failures filtered when `commandLogOnlySuccess`), not from the file tail.
- MCP endpoint path: `/mcp`.
- No SSH zlib compression (x/crypto/ssh limitation); use TCP keepalive + SFTP concurrency for slow links.
