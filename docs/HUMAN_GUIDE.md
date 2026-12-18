> [English](HUMAN_GUIDE.en.md)

# HUMAN_GUIDE — 配置与部署指南（人类阅读版）

本指南面向**人类用户**，详细讲解 2native-ssh-mcp 的配置、部署与使用。给 AI Agent 看的省 token 版见 [AGENT_GUIDE.md](AGENT_GUIDE.md)。

## 安全配置（重要）

**不要把服务器地址和密码写进 MCP 客户端的配置参数里**——命令行参数在进程列表里可见，MCP 配置也容易被分享或提交到仓库。推荐以下三种方式（任选其一）：

### 方式一：配置文件 + 环境变量引用（推荐）

配置文件里用 `${环境变量名}` 引用凭据，密码不落盘：

```json
{
  "dev": {
    "host": "10.0.0.1",
    "port": 22,
    "username": "root",
    "password": "${SSH_MCP_PASSWORD}"
  }
}
```

```bash
# 设置环境变量（Windows: setx SSH_MCP_PASSWORD xxx）
export SSH_MCP_PASSWORD='你的密码'
```

MCP 客户端配置里只出现配置文件路径：

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "command": "D:/CODE/ai/ssh-mcp/2native-ssh-mcp/2native-ssh-mcp.exe",
      "args": ["--config-file", "D:/CODE/ai/ssh-mcp/2native-ssh-mcp/config.json"]
    }
  }
}
```

### 方式二：配置文件 + 文件权限锁定

密码明文写在 `config.json` 里，但收紧文件权限（Linux/macOS：`chmod 600 config.json`；Windows：右键属性 → 安全 → 仅当前用户），MCP 配置同样只写 `--config-file`。

### 方式三：复用 ~/.ssh/config 别名

凭据全部放在你已有的 SSH 配置/agent 里，MCP 配置零敏感信息：

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "command": "2native-ssh-mcp",
      "args": ["--host", "myserver"]
    }
  }
}
```

> 如果仍通过 `--password`/`--privateKey` 传凭据，程序会在 stderr 打印安全警告。

## 快速开始

### stdio 模式（MCP 客户端直接拉起）

按上面的安全配置方式准备好 `config.json` 后：

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "command": "D:/CODE/ai/ssh-mcp/2native-ssh-mcp/2native-ssh-mcp.exe",
      "args": ["--config-file", "D:/CODE/ai/ssh-mcp/2native-ssh-mcp/config.json"]
    }
  }
}
```

### HTTP 常驻服务

```bash
# 启动（引用计数 +1；已运行则直接 +1）
2native-ssh-mcp.exe start --config-file config.json --http-addr 127.0.0.1:8338

# 查看状态 / 停止（引用计数归零才退出）/ 强制停止
2native-ssh-mcp.exe status
2native-ssh-mcp.exe stop
2native-ssh-mcp.exe kill

# Windows 开机自启（生成 config.json 模板 + 启动文件夹快捷方式）
2native-ssh-mcp.exe install
2native-ssh-mcp.exe uninstall
```

`install` 生成的 `autostart.vbs` 经 WMI 创建 daemon 进程，并给 `Win32_ProcessStartup` 设上 `DETACHED_PROCESS`，进程**完全没有控制台窗口**；只用 WMI 不带 startup 信息还不够——那样控制台窗口是按显示状态创建的，会被默认终端（Windows Terminal）接手弹出来。WMI 调用失败时回退到隐藏窗口启动（隐藏的 conhost 窗口，肉眼不可见）。手工重启 daemon 用 `wscript autostart.vbs`，不要用 `cscript`。

**引用计数与租约**：第一个 `start` 是 owner（与 daemon 进程同寿，永不过期）；额外的 `start` 是 **guest 租约**，空闲 **15 分钟**没有 `/mcp` 请求就会被回收（计数自动 -1）。任何通过鉴权的 `/mcp` 请求（无论来自哪个客户端/凭证、无论 MCP 层是否成功）都会**刷新全部** guest 租约的到期时间——只要 daemon 还在被用，任何 guest 都不会掉。`stop` 优先减一个 guest，没有 guest 才减 owner；计数归零 daemon 退出。daemon 进程本身不会因空闲退出（owner 不过期）。`kill` / Ctrl-C 直接关，不看计数。

MCP 客户端配置：

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "url": "http://127.0.0.1:8338/mcp"
    }
  }
}
```

**/mcp 鉴权（token）**：监听地址是 loopback（默认 `127.0.0.1`）时不需要 token，本机客户端零配置。监听非 loopback 地址（如 `0.0.0.0`）时**必须**配置 token，否则拒绝启动（fail closed）。token 来源按优先级：`--http-token` → 环境变量 `SSH_MCP_HTTP_TOKEN` → 配置文件 `$global.httpToken`（支持 `${VAR}` 展开）。带 token 时客户端加请求头：

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "url": "http://0.0.0.0:8338/mcp",
      "headers": { "Authorization": "Bearer ${SSH_MCP_HTTP_TOKEN}" }
    }
  }
}
```

Admin API（`/__admin/*`）不用这个 token，仍只限本机访问（loopback 来源 + loopback `Host` 头）；`/__admin/shutdown` 额外要求 **POST + `Content-Type: application/json`**，防止本地网页用 GET 触发关停。

### 多服务器配置（config.json）

```json
{
  "$global": {
    "allowInsecureConfigPerms": true
  },
  "dev": {
    "host": "10.0.0.1", "port": 22, "username": "root", "password": "${SSH_MCP_PASSWORD}",
    "description": "开发环境跳板机",
    "business": "订单/支付联调",
    "aliases": ["dev-box", "开发"],
    "notes": "只读为主；高峰期勿跑重查询",
    "commandWhitelist": ["^ls ", "^cat ", "^df "],
    "commandBlacklist": ["^rm -rf"],
    "allowedRemotePaths": ["/tmp", "/home"],
    "commandLogSize": 50,
    "commandLogDir": "logs",
    "commandLogOnlySuccess": true
  },
  "prod": {
    "host": "10.0.0.2", "username": "deploy",
    "privateKey": "~/.ssh/id_rsa", "passphrase": "${SSH_MCP_PASSPHRASE}",
    "transportMode": "shell"
  }
}
```

`$global` 是保留的顶层键（对象格式专属，数组格式不支持），存放作用于整个配置文件的设置：

| 配置 | 默认 | 说明 |
|---|---|---|
| `allowInsecureConfigPerms` | false | 跳过本配置文件的权限检查（等价于命令行 `--allow-insecure-config-perms`，但声明在文件内部；不推荐，仅开发用） |
| `httpToken` | 空 | `/mcp` 的 Bearer token（优先级低于 `--http-token` 和 `SSH_MCP_HTTP_TOKEN`；支持 `${VAR}` 引用） |
| `httpAddr` | 空 | HTTP daemon 的监听地址（优先级低于 `--http-addr`；不写则用 `127.0.0.1:8338`）。daemon 端口写在配置文件里，`install` 生成的 `autostart.vbs` 就不必再手工加端口 |
| `stateDir` | `.ssh-mcp-state` | 本地状态目录：后台任务幂等/恢复登记表与 file-edit 备份（`--state-dir` 优先；注意备份可能含明文内容） |
| `scriptCleanup` / `scriptInterpreter` / `lintMode` / `keepAliveMs` / `autoProbe` / `backgroundLogMaxBytes` / `resultFormat` / `sftpFileConcurrency` / `sftpVerifyChecksum` | 同上表 | 这些按连接配置项的全局默认值；连接级设置优先 |

## 连接本地 WSL

本项目**没有**单独的 `wsl` 传输模式。把 WSL 当普通 Linux SSH 目标即可：MCP 跑在 Windows 上，发行版里开 sshd，用密钥连 `127.0.0.1`。不要用 MCP 配置里的 `"command": "wsl"` 把本进程塞进发行版（`wsl.exe` 非交互启动不读 login shell，还会混进 Windows PATH）。

发行版内启用并启动 sshd 后，配置示例：

```json
{
  "wsl": {
    "host": "127.0.0.1",
    "port": 2222,
    "username": "your-linux-user",
    "privateKey": "~/.ssh/id_ed25519",
    "hostKeyCheck": "accept-new",
    "pty": false,
    "description": "本机 WSL",
    "allowedRemotePaths": ["/home", "/tmp"]
  }
}
```

注意：

- **端口**：Windows 若已开启 OpenSSH Server（占用 22），WSL sshd 换端口（如 2222）。mirrored networking 下 Windows 与 WSL **不能各听同一端口**；从局域网进 WSL 还要加 Hyper-V 防火墙入站规则。
- **localhost**：Windows → WSL 的 localhost 转发在多数机器上可用。默认 NAT 下，**WSL 里的 `127.0.0.1` 不是 Windows 的 loopback**。MCP HTTP daemon 若绑在 Windows 的 `127.0.0.1:8338`，WSL 内的客户端打不通；反过来也一样。需要跨侧访问时用 mirrored networking（`.wslconfig` 里 `networkingMode=mirrored`，必要时 `hostAddressLoopback=true`），或把 daemon 绑在对方能路由到的地址并配 `--http-token`。
- **路径**：`file-transfer` 的 `localPath` 是 **MCP 进程所在 OS** 的路径。Windows 上跑就用 `D:\\proj\\a.tar`，不要传 `/mnt/c/...` 或 `\\\\wsl$\\Ubuntu\\...`。`remotePath` 仍是发行版内的 POSIX 路径（如 `/home/you/a.tar`）。
- **文件放哪**：SFTP 落到 Linux 的 `/home`（ext4）是快路径。不要把构建目录放在 `/mnt/c`，也不要从 Windows 经 `\\\\wsl$\\` 扫整棵树（9P 跨文件系统，I/O 很慢）。
- **PTY**：WSL 上跑 docker/npm/构建时建议该连接 `"pty": false`（与其它 Linux 目标相同）。

## 配置热加载

使用 `--config-file` 时默认开启（`--hot-reload=false` 关闭）：约每秒按内容摘要检查配置文件，变化后用与启动相同的解析/校验/权限检查重建连接表并原子发布，**无需重启**。

- 新增连接立即可用；删除连接会断开并移除其命名会话（远端后台进程可能仍在运行，日志里会警告）；修改连接时，主机/端口/凭据/跳板/代理/算法/host key/保活等传输层变化会断开旧连接，命名会话保留为 `disconnected` 并在下次调用自动重连；白名单/黑名单、审批、输出、别名、描述、命令日志窗口等策略类变化即时生效且不断连。
- 配置写错（JSON 语法、非法正则、alias 冲突、`via` 非法、文件权限不合规等）会记录错误并继续使用旧配置；改对后保存即重试。
- `$global.resultFormat` 等默认值随重载生效；`--http-addr`、`--http-token`、`$global.httpAddr`/`httpToken` 以及 `--state-dir` 需要重启 daemon 才能改变。
- 同一连接的审计日志不会因重载重新打开（窗口/刷盘参数原地更新），避免写入中的待刷盘记录破坏哈希链。
- 重载、删除或修改连接时会取消对应在飞的 SSH dial（可取消 context）；dial 完成写回前校验连接代际与配置表，被新配置取代的旧连接会关闭客户端并返回可重试错误。

## 工具说明

### execute-command

| 参数 | 必填 | 说明 |
|---|---|---|
| `cmdString` | | 要执行的命令；argv 模式下是程序本身。`cmdString` 与 `scriptFile` 至少给一个 |
| `args` | | argv 模式：每个参数由服务端逐字引用后交给程序，不经 shell 解析（空格/引号/`$`/反斜杠/`*` 原样送达）；与 `scriptFile` 互斥 |
| `scriptFile` | | 本地脚本：读取后经 SFTP 暂存 `/tmp` 再执行（有 shebang 直接运行，否则用 `scriptInterpreter`，默认 `sh`）；与 `cmdString`/`args` 互斥 |
| `directory` | | 工作目录（argv 模式下改工作目录的唯一手段） |
| `connectionName` | | 连接名或 list-servers 中的别名 |
| `timeout` | | 超时（毫秒），默认取连接的 `commandTimeoutMs`（120000）；超时后按远端 PID 杀掉进程组 |
| `background` | | `true` 时命令转入后台会话立即返回 `sessionName`/`logPath`，用 `session read` 轮询（分钟级任务用它，别调大 timeout） |
| `idempotencyKey` | | 仅后台模式：可选 1–128 字节幂等键；同键同命令/目录返回已有任务（`reused=true`），换命令报 `IDEMPOTENCY_CONFLICT`，已关闭报 `JOB_PURGED`；启动结果不确定时错误带 `submissionState:"unknown"`、会话/日志路径以及 `stage`/`admission`/`nextAction`，重试同键即可核对/接管 |

`pty`、`keepAlive`/`keepAliveDuration`、`lintMode`、`scriptCleanup` 等「配一次长期不变」的开关已下推到连接配置（见配置表）：它们不再出现在工具参数里。命令在 POSIX `sh` 下执行（内部包装脚本以 `sh -s` 下发，登录 Shell 是 fish/csh 也不影响）；依赖 bash/zsh 语法的命令请显式写 `bash -c '...'`。退出码 0 却未见合法启动标记时返回 `COMMAND_START_UNCONFIRMED`（`status: start_unconfirmed`、`executionState: unknown`、带 `guidance`），可据此先核对远端状态。

### file-transfer

| 参数 | 必填 | 说明 |
|---|---|---|
| `action` | ✅ | `upload` 或 `download` |
| `localPath` | ✅ | 本地路径（受 `localPathMode` 限制，默认 cwd + `allowedLocalPaths`） |
| `remotePath` | ✅ | 远端绝对路径（配置了 `allowedRemotePaths` 时须在其内） |
| `connectionName` | | 连接名或 list-servers 中的别名 |
| `force` | | 跳过去重/续传，强制全量传输 |

- `localPath`/`remotePath` 是**目录**时递归传输整棵树（自动建远端父目录，空目录不重建）；逐文件走原子上传/去重/续传，单文件失败收集进 `failed` 不中断整批，结果带 `files` 计数；目录模式不做整体 sha256
- 单文件传输完成后 sha256 双端校验：一致标 `verified`，远端无 `sha256sum` 标 `unverified`（不算失败），mismatch 硬报错提示 `force` 重传
- 进度通知只发给发起请求的客户端（HTTP 多客户端不再互相串扰）；约 100ms 节流，结束必报 100%
- 目标文件与源文件大小、mtime 一致 → 直接跳过（去重）
- 上传**原子落盘**：先写同目录 `<目标>.part`，字节数校验通过后 posix-rename 替换目标；失败不触碰已有目标，`<目标>.part` 保留供续传（服务端不支持 posix-rename 且目标已存在时报错提示手动 mv）
- 远端已有 `<目标>.part` 且头部匹配 → 从断点续传（并发写失败会截回已确认前缀再保留）；下载走临时文件 + 原子改名
- 传输前即拒绝目录目标（`IsDir` 提前报错）
- 符号链接目标明确拒绝（上传/下载远端目标、本地下载目标、`.part` 路径），不会静默穿过链接写入
- 权限：覆盖已有文件保留其 mode；新建远端文件默认 `0600`；下载新文件保守 `0600`（远端可执行文件 `0755`）；上传/下载临时文件均以 `0600` 创建
- 传输中源文件继续增长 → 自动补传尾部
- 本地路径不在允许范围内（`localPathMode` 决定范围）→ `LOCAL_PATH_NOT_ALLOWED`，提示「not within the allowed local paths for this connection」；含 `..` 的路径逃逸单独报「Path traversal rejected」
- SFTP 通道池与回退：并发传输按操作借用独立 SFTP 通道（底层 `*ssh.Client` 粒度有界池：在途打开上限 4、空闲上限 2、空闲 60 秒关闭）；复用到的空闲通道若损坏且操作幂等（读/列目录/下载）会在新通道重试一次，上传提交/`posix-rename`/续传写等副作用操作不自动重试。新通道被拒（如 `MaxSessions 1`）或池满时回退到已打开的基础 SFTP 客户端（上传退回顺序写），结果带 `fallbackShared: true`，日志可见。
- 目录传输单次上限 **100000 个文件**（先规划任务数），超限直接失败并提示拆分目录或打包。keepalive 以宽限窗口内收到的任意服务器流量（数据、窗口更新）判活，慢链路或大传输中不误判。

### file-edit

小体积 UTF-8 文本文件（≤ 256 KiB）的读/写/替换/回滚（仅 exec 模式，走 SFTP）。`action` 参数：`read` | `write` | `replace` | `rollback`。

| 参数 | 必填 | 说明 |
|---|---|---|
| `action` | ✅ | `read` / `write` / `replace` / `rollback` |
| `remotePath` | ✅ | 远端绝对路径（受 `allowedRemotePaths` 限制）；符号链接/目录直接拒绝 |
| `connectionName` | | 连接名或别名；默认连接规则同 execute-command |
| `ifSha256` | replace ✅；write 覆盖时 ✅ | 读取时拿到的 64 位十六进制 sha256。`write` 省略表示新建，覆盖已有文件必须匹配；`replace` 必须提供；不匹配返回 `FILE_CONFLICT`，不写任何内容 |
| `content` | write ✅ | 完整 UTF-8 文件内容；可为空字符串（新建/清空） |
| `oldText` | replace ✅ | 被替换的精确文本，必须在文件中恰好出现一次（0 次或多次返回 `FILE_CONFLICT` 并带 `occurrences`） |
| `newText` | | 替换后的文本；可为空，表示删除 `oldText` |
| `changeId` | rollback ✅ | write/replace 返回的变更 ID |
| `idempotencyKey` | | write/replace 可选幂等键；同键同路径/同 ifSha256/同请求返回已记录结果（`reused=true`），参数不同报 `IDEMPOTENCY_CONFLICT` |

- `read` 返回原始 `sha256`、`mode`（如 `"0644"`）、`size`、`text`；非 UTF-8 或超过 256 KiB 直接失败（`FILE_NOT_UTF8` / `FILE_TOO_LARGE`）。连接开了 `redactSecrets` 时 `text` 被脱敏（`redacted: true`），`sha256` 仍是原文哈希；`write`/`replace` 仍可基于调用方提供的 `content`/`oldText` 执行（不要把脱敏文本当作原文回写，除非这就是目的）。
- `write`：省略 `ifSha256` 新建文件（mode `0600`）；提供匹配的 `ifSha256` 原子覆盖已有文件（保留原 mode）。目标已存在但省略 hash、目标不存在却提供 hash，均返回 `FILE_CONFLICT`。
- `replace`：在已有文件中替换唯一一处 `oldText`，必须提供 `ifSha256`，结果非 UTF-8 或超过 256 KiB 直接拒绝。`write`/`replace` 都走同目录隐藏临时文件（先 chmod 0600 再写入）→ 校验临时文件 sha256 → 提交前重读目标状态（已有文件的哈希+mode，或新建时目标仍不存在）→ `posix-rename` 原子替换 → 校验最终哈希与 mode。目标变了返回 `FILE_CONFLICT`；rename 结果不确定返回 `REMOTE_STATE_UNKNOWN`（带 `changeId`/哈希，别盲目重试）。
- 备份：已有文件的写入/替换会在本地状态目录（默认 `.ssh-mcp-state`，可用 `--state-dir` 或 `$global.stateDir` 改；目录 0700、文件 0600、7 天过期、数量/容量上限）提交前保存备份；新建文件没有备份文件。**备份可能包含明文密钥**，请按凭据同等保护状态目录。
- `rollback`：已有文件只在远端仍匹配 `afterSha256`+mode 时恢复备份；`write` 新建的文件只在远端仍匹配 `afterSha256`+mode 时删除（结果带 `deleted: true`）。成功后重复 rollback 幂等，不匹配返回 `FILE_CONFLICT`。
- `approvalMode: "ask-destructive"` 下 `write`/`replace`/`rollback`（以及新建文件）会弹窗确认：展示路径 + 3 行上下文 unified diff 预览（LCS 超过 250000 单元格退化为块级 diff 并标注不完整、6000 runes 截断、与输出共用脱敏入口）、新建文件展示全文、rollback 展示 changeId；拒绝或超时不修改文件。**文件编辑永不提供 `similar` 同类授权**。
- 审计记录包含 `remotePath`、`changeId`、`beforeSha256`、`afterSha256`、`mode` 与 diff 统计 `diffSha256`/`diffAdded`/`diffRemoved`（不记录文件内容与 diff 正文）。

### list-servers

列出所有连接及活动会话：服务器元数据、连接状态、系统摘要 + 当前 session 列表。

### session

`action` 参数：`open` | `read` | `close` | `list`（仅 exec 模式）。

| action | 说明 |
|---|---|
| `open` | 打开会话；`background=true` + `cmdString` 启动后台任务（连接配了 `"pty": true` 时为后台任务包一层 TTY）；可选 `idempotencyKey`（1–128 字节）支持幂等启动与重启恢复 |
| `read` | 轮询后台会话输出（`offset` 省略/负值=续读，`0`=从头重读；`waitMs` 无新输出时最多阻塞 30s 等数据或作业结束） |
| `close` | 关闭会话并停止后台进程（**幂等**，可重复调用） |
| `list` | 列出所有会话（可选 `connectionName` 过滤） |

### execute-command

增加可选 `sessionName`：在已打开的命名会话中执行（CWD 保持），此时忽略 `connectionName`。

**后台任务：** `session open` → 多次 `session read` → `session close`

**有状态操作：** `session open` → 多次 `execute-command`（带 sessionName）→ `session close`

**长任务 / 无输出任务：用 `execute-command` 带 `background: true`（自动建 `bg-*` 会话并返回 `sessionName`/`logPath`），或 `session background=true` + `cmdString`；用 `read` 轮询（`waitMs` 阻塞等新输出，别空转）。不要在前台 `execute-command` 里跑 `nohup ... &` 或 `setsid`**——后者会随 exec 通道关闭而消亡。后台任务以无 PTY 的独立通道启动（新会话、脱离 sshd 进程组），**连接闪断后仍然存活**：断连后 `list-servers` 里会话显示 `disconnected=true`，`read` 或带 `sessionName` 的 `execute-command` 会自动重连；只有 `action=close` 才会杀掉远端后台进程。

**后台作业结束后会话仍然保留**（含远端日志，60 分钟 retain TTL），必须 `close` 才释放；`close` 可重复调用。`read` 可带 `offset=0` 从头重读；返回 JSON 带 `logPath`（远端日志路径）和 `exitCode`（作业结束后）。shell/CWD 只在内存中；**后台任务记录会持久化**到本地状态目录（默认 `.ssh-mcp-state`，`--state-dir` / `$global.stateDir` 可改）：进程重启后 `session action=list/read/close` 与同 `idempotencyKey` 重试都能从登记表恢复逻辑会话（只存命令哈希和路径，不存命令正文；7 天后清理）。启动结果不确定时错误带 `submissionState:"unknown"`、`idempotencyKey`/`sessionName`/日志与 pid/exit 路径以及 `stage`/`admission`/`nextAction`，用同键重试核对或接管，别重复启动作业。后台读取的脱敏按流式计算：跨读取的半行/未闭合 PEM 块会被扣留到下一块或作业结束，超过 64 KiB 的无换行超长行整行遮挡，UTF-8 多字节字符跨块不会拆坏，`offset` 仍按原始字节计。对已结束的会话重复 `open background=true` 会被拒绝并提示 `logPath`——先 `close` 或先读旧日志。**连接不可用时 `close` 无法确认远端作业已停**：会话会留在列表里并标记 `orphaned=true`（`background` 仍为 true），报可重试错误，等连接恢复后再 `close` 一次即可。后台日志/pid/exit 文件路径带一次性随机后缀（`/tmp/.2native-ssh-mcp-<会话名>-<id>.log` 等），`logPath` 字段始终给出实际路径。

**命令结果说明：**
- 非 0 退出码是**正常结果**（不是错误）：成功结果是 JSON，看 `exitCode` / `status`（`ok`/`exited`）/ `stdout` / `stderr` 字段；只有校验失败、连不上、超时、输出超限、连接中断才报错误 JSON（带 `code`/`message`/`retriable` + 部分 `stdout`/`stderr`）
- 连接中断报 `SSH_CONNECTION_LOST`（`retriable=false`），远端进程可能还在跑，**不要盲目重放**；错误 JSON 里带部分 `stdout`/`stderr` 和 `replaySafe: false`
- 前台命令的 `timeout` 必须大于真实耗时（连接的 `commandTimeoutMs` 默认 120000 仍然生效）；超时后会按远端 PID 杀掉整个进程组（channel Signal 仅作补充），不会留下远端泄漏进程
- 输出 ≥8KB（`outputSpillThreshold`，`-1` 关闭）会把完整输出落到本地 `.ssh-mcp-out/`（`outputSpillDir` 可改，保留最近 32 个，Unix 0600），结果只带通知+短预览；Agent 应该 Grep/Read 本地文件，不要远程重跑同一命令
- **截断会显式标注**：命中 `maxOutputBytes` 时错误 JSON 标 `truncated: true` 与 `clippedBytes`，消息写明返回内容不完整；轻压缩的正文写明省略行数；`session action=read` 被 `maxBytes` 截断时返回 `truncated` / `remainingBytes` 并在头尾提示用返回的 `offset` 继续读——不要把这些结果当成完整输出
- exec 默认**不分配 PTY**（避免 docker/npm 等误以为有交互终端）；交互命令用连接配置 `"pty": true` 开启（后台任务同样按此配置决定是否包 `script`）

**Agent 安装 Skill**：Release 的 `2native-ssh-mcp-<os>-<arch>-with-skills.tar.gz`（Windows 为 `.zip`）把 `skills/` 与二进制放在同一个归档里，解压后直接可用；也可以从仓库复制 [`skills/2native-ssh-mcp-helper/SKILL.md`](../skills/2native-ssh-mcp-helper/SKILL.md) 到 `.cursor/skills/` 后说「帮我配置 2native-ssh-mcp」。

## 命令行参数

```
2native-ssh-mcp [command] [options] [host port username password]

Commands:
  (none)      stdio 模式（默认，供 MCP 客户端拉起）
  start       启动 HTTP daemon（引用计数管理）
  stop        停止（引用计数 -1，归零退出）
  kill        强制停止
  status      查看状态
  install     安装 Windows 开机自启
  uninstall   卸载开机自启
  version     版本号
  help        帮助
  audit-verify 校验审计哈希链（--file <path> 或 --config-file <path>）
  import-ssh-config 预览或导入 ~/.ssh/config 主机到配置文件（--ssh-config-file, --config-file, --host, --write, --conflict skip|overwrite|rename）
  install-skill 安装内嵌 Skill 到已存在的客户端目录（--target claude|codex|agents|all, --status, --remove）
  hostkey forget <host[:port]> 显式删除 known_hosts 匹配行（--known-hosts-file / --config-file）

Connection options:
  --config-file <path>             从 JSON 文件加载服务器配置
  --ssh-config-file <path>         读取 SSH config 别名（默认 ~/.ssh/config）
  --ssh <config>                   追加一个配置（JSON 或 key=value，可重复）
  -h, --host / -p, --port / -u, --username / -w, --password
  -k, --privateKey / -P, --passphrase / -a, --agent
  -W, --whitelist / -B, --blacklist
  --proxy <url> / -s, --socksProxy <url>
  --allowed-local-paths / --allowed-remote-paths
  --local-path-mode <cwd|list|any>  本地路径限制：cwd（默认）/ list / any
  --transport-mode <exec|shell>
  --command-template <template>
  --pty / --try-keyboard
  --command-log-size <n> / --command-log-dir <dir> / --command-log-only-success
  审计校验：2native-ssh-mcp audit-verify --file <path> 或 --config-file <path>
  --pre-connect                     启动前预连接所有服务器（任一失败即退出，fail-fast）

  --allow-insecure-config-perms    跳过配置文件权限检查（不推荐，仅开发用；也可在配置文件的 $global 里声明）

Server options:
  --transport <stdio|http>         默认 stdio；start 隐含 http
  --http-addr <host:port>          监听地址（回退：配置文件里的 $global.httpAddr；默认 127.0.0.1:8338）
  --http-token <token>             /mcp 的 Bearer token（非 loopback 监听必填；也可用 SSH_MCP_HTTP_TOKEN 或 $global.httpToken）
  --version, -v / --help
```

## 配置项速查

| 配置 | 默认 | 说明 |
|---|---|---|
| `$global.allowInsecureConfigPerms` | false | 跳过本配置文件权限检查（等价 `--allow-insecure-config-perms`，仅开发用） |
| `description` / `business` / `aliases` / `notes` | 空 | 给 list-servers 展示的元数据：用途、业务、别名、注意事项 |
| `transportMode` | `exec` | `shell` 用于堡垒机/跳板机场景；**要求远端是 POSIX `sh` 兼容的交互式 shell**（依赖 `PS1`、`stty`、`printf`、`export`），csh/tcsh/fish 堡垒机请用 `exec` + `commandTemplate` |
| `commandWhitelist` / `commandBlacklist` | 空 | 命令正则白/黑名单 |
| `approvalMode` | `auto` | `ask-destructive`：execute-command（`medium` 及以上风险）与 file-edit 执行前弹 MCP elicitation 征询人类确认（拒绝则不执行）；分类以 Shell AST + 子命令语义为主，正则仅解析失败兜底；选项 `decision: once\|similar\|deny`（兼容旧 `confirm`），弹窗超时按拒绝；客户端不支持 elicitation 或传输失败才 fail-open（结果附提示） |
| `approvalPatterns` / `approvalExemptPatterns` | 空 | 用户追加"要问"的 regex（把低风险抬为 `medium`，不降低已有更高风险）/ 用户豁免"不问"的 regex（最高优先级）；支持 `$global` 全局默认，连接级覆盖 |
| `allowedLocalPaths` / `allowedRemotePaths` | 空 | 文件传输路径白名单 |
| `localPathMode` | `cwd` | 本地路径限制：`cwd`（进程工作目录 + `allowedLocalPaths`）/ `list`（仅 `allowedLocalPaths`）/ `any`（不限制） |
| `commandLogSize` | 20 | recent 展示窗口条数（0 关闭审计日志） |
| `commandLogDir` | `.ssh-mcp-logs` | 审计日志目录（`<dir>/<连接名>.jsonl`） |
| `commandLogOnlySuccess` | false | 展示窗口只显示成功命令（磁盘始终记录失败） |
| `commandLogFlushMs` | 5000 | 审计落盘策略：缓冲最长等待毫秒数；0 = 每条写穿 |
| `sftpConcurrency` / `sftpChunkSize` | 16 / 32768 | 单个文件的 SFTP 在途请求数与分块大小 |
| `sftpFileConcurrency` | 4 | 目录传输同时移动的文件数（1 = 严格串行）；大量小文件在高延迟链路上收益明显，`$global` 可设全局默认 |
| `sftpVerifyChecksum` | true | 单文件传输后双端 sha256 校验；关掉可省一次远端整文件读取，代价是没有内容校验（目录传输本来就不做单文件校验） |
| `sftpDedicatedConn` | false | SFTP 走独立 SSH 连接（懒创建、空闲 5 分钟回收、复用前探活）；sshd 前有影子容器/会话级 overlay 导致文件丢失时开启，`$global` 可设全局默认 |
| `historyFromLog` | false | 远程 `history` 输出过少（<10 条）时自动从 MCP 命令日志补充（尾部去重），机制见 [FEATURES](FEATURES.md#机制详解) |
| `utf8Sanitize` | true | 输出不假设 UTF-8：无效序列转为 `\xNN` 字节转义并标记 `nonUtf8`；设 false 保留原始字节 |
| `algorithms` | 空 | kex/cipher/serverHostKey/hmac 协商 |
| `hostKeyCheck` | `accept-new` | 主机密钥校验：`accept-new`（未知记录后接受）/ `strict`（未知拒绝）/ `none`（不校验）；`known_hosts` 文件及其目录（如 `~/.ssh`）不存在时自动创建。JSON 连接对象里的 `hostKeyCheck`/`knownHostsFile` 均已生效（此前映射遗漏已修复） |
| `knownHostsFile` | `~/.ssh/known_hosts` | 主机密钥校验用的 known_hosts 文件 |
| `keepaliveIntervalMs` / `keepaliveCountMax` | 10000 / 3 | SSH 心跳；宽限窗口内收到任意服务器流量（数据、窗口更新）即判活 |
| `commandTimeoutMs` / `connectionTimeoutMs` / `sftpTimeoutMs` | 120000 / 30000 / 300000 | 各类超时（`commandTimeoutMs` 是前台命令超时；`sftpTimeoutMs` 为无进展超时，进度每刷新一次就重新计时） |
| `maxOutputBytes` | 10485760 | 单命令 stdout+stderr 合计输出上限，0 为不限；命中时结果标 `truncated`/`clippedBytes`，并明确告知输出不完整 |
| `outputCompressLight` / `outputCompressThreshold` | true / 4096 | 大输出头尾压缩与阈值；压缩后的正文会标注省略行数、说明内容不完整 |
| `outputSpillThreshold` / `outputSpillDir` | 8192 / `.ssh-mcp-out` | 输出达到阈值落盘到本地目录（`-1` 关闭） |
| `stripAnsi` | true | 输出剥离 ANSI 转义序列（false 保留颜色/进度条） |
| `scriptCleanup` | true | `execute-command` 的 `scriptFile` 暂存脚本跑完后删除远端 `/tmp` 文件（被超时/输出上限打断时可能残留） |
| `scriptInterpreter` | `sh` | 无 shebang 的暂存脚本用哪个解释器（有 shebang 的脚本直接执行，忽略此项） |
| `lintMode` | `warn` | 命令下发前的结构检查：`off` 不跑 / `warn` 报告并照常执行 / `strict` 拒绝 error 级问题（`COMMAND_LINT_FAILED`）；只作用于 `cmdString`（argv/scriptFile 形态不适用），只有配置文件能改 |
| `keepAliveMs` | 600000 | 执行完保活连接多久（毫秒）；`-1` 表示执行完立即断开。named session 始终占住连接，不受此项影响 |
| `autoProbe` | true | 连接建立后探一次远端 `base64`/`jq` 能力，结果在 `list-servers` 的 `capabilities=` 段展示；探测命令是明文单行命令，远端会记录每条命令（堡垒机/会话录制）时建议关掉 |
| `backgroundLogMaxBytes` | 8388608 | 后台会话远端日志的字节上限；超出后从最早处裁剪并计数（`session action=read` 的 `droppedBytes`），输出开头 64 KiB 另行保留，`-1` 表示不裁剪 |
| `resultFormat` | `text` | 结果形态：`text`（默认，分节文本）或 `json`（结构化 JSON）。同时作用于 execute-command 成功结果、`session action=read`/`list` 与 `list-servers` |
| `commandTemplate` | 空 | 命令包装模板（`<command>` / `<quotedCommand>`） |
| `pty` | false | exec 模式分配伪终端（默认关闭，交互命令按需开启） |
| `redactSecrets` | false | 输出脱敏（password/token/Bearer/PEM），开启有扫描开销 |
| `resultFormat` | text | execute-command 成功结果渲染：text=分节纯文本（真实换行），json=结构化 JSON |
| `tryKeyboard` | false | 键盘交互认证（服务器 2FA 挑战弹窗到 MCP 客户端；无人值守场景用 `SSH_MCP_2FA_CODE` 兜底） |
| `via` | 空 | 跳板机连接名（OpenSSH ProxyJump）：本机经跳板 `direct-tcpip` 隧道连目标，目标不可再配 `proxy` |

> 配置文件中的字符串支持 `${环境变量名}` 引用，凭据可放在环境变量里而不落盘。

## 认证方式

- 密码：`password`
- 私钥：`privateKey`（可带 `passphrase`，或环境变量 `SSH_MCP_PASSPHRASE`）
- ssh-agent：`agent`（Unix socket 路径；Windows 填 `pageant` 使用 Pageant）
- 键盘交互：`tryKeyboard: true`。密码提示自动用配置的密码回答；OTP/验证码提示**实时弹窗到触发连接的 MCP 客户端**（2 分钟内作答，只弹给发起连接的那个会话，不影响其它连接）。弹窗被拒绝/取消/超时，或客户端不支持弹窗（后台任务、无头运行）时，自动回退到环境变量 `SSH_MCP_2FA_CODE`；连它也没配，则以空答案交由服务器拒绝——认证失败只会让本次连接失败，不会中断其它连接或挂死进程。

## 跳板机（via，OpenSSH ProxyJump）

内网机器对本机不可达、只能先登录跳板时，给目标连接配置 `via` 指向跳板连接。本机从不直接 TCP 连接目标——SSH 握手走跳板的 `direct-tcpip` 隧道（标准 OpenSSH ProxyJump 语义）：

```json
{
  "bastion": {
    "host": "bastion.example.com",
    "username": "deploy",
    "agent": "pageant"
  },
  "internal-db": {
    "host": "10.0.1.50",
    "username": "dbadmin",
    "privateKey": "~/.ssh/db_key",
    "via": "bastion"
  }
}
```

- 跳板和目标**各自认证**（各自的密码/密钥/2FA、各自的 hostKeyCheck/known_hosts），不转发 agent。
- 跳板连接是普通连接，可以带 `proxy`、可以复用给多个 `via` 目标；但**目标本身不能再配 `proxy`/`socksProxy`**（语义冲突，配置校验会报错）。跳板自引用或循环依赖（A→B→A）在启动时即报错。
- `list-servers` 的目标条目带 `via=bastion`，提醒 agent 该机器不可直连。
- 执行命令、shell 模式、SFTP、后台任务全部与直连相同——隧道只替换 TCP 层；跳板挂了会报出明确的跳板错误，下次调用自动先重连跳板再打隧道。
- `~/.ssh/config` 里的 `ProxyJump <别名>` 会被解析映射到 `via`（仅支持单个别名；`a,b` 多跳、`user@host`、`host:port` 会报错）。别名必须在配置文件里已声明为连接，不会静默新建。
- **兼容标准 OpenSSH 跳板；不兼容只提供交互菜单 / 禁止 exec 的堡垒机**——那种场景继续用已有的 `transportMode: shell` + `commandTemplate`。

与 `commandTemplate: "ssh jumphost <quotedCommand>"` 的区别：后者是「登录跳板后在远端再敲一次 ssh」，超时、杀进程、SFTP 语义都发生在跳板上，目标机器拿不到本地的密钥；`via` 是真正的隧道，目标拿到的是它自己的认证与会话语义。两者按场景选用，不要混用。

## 审计日志（防篡改命令记录，哈希链）

审计日志默认开启（`"commandLogSize": 0` 关闭）。每个连接的执行记录以**追加写入**的 JSON 行保存在 `<commandLogDir>/<连接名>.jsonl`（Unix 审计目录权限 `0700`、文件 `0600`），每行带前一行记录的 SHA-256（`prevHash`），形成**哈希链**：事后改动任何一行，校验都会在该行失败。**不记录命令输出与文件 diff 正文**，只记录谁在何时执行了什么、结果如何：

```json
{"v":1,"type":"command","ts":"2026-08-22T02:00:00.123Z","connection":"prod","tool":"execute-command","command":"ls -la /tmp","approval":"auto","exitCode":0,"success":true,"prevHash":"000...000","hash":"e3b0..."}
```

- 记录范围：`execute-command`（成功/失败/超时/被杀，审批拒绝也记 `approval=declined`）、`file-transfer`（每次调用一条摘要，只含远端路径）、命名会话 `session` open/close、file-edit 变更
- 新增可选字段（仅非空/非零时写入 canonical JSON）：`risk` / `category` / `decider` / `approval` / `durationMs` / `outputBytes`，file-edit 另有 `diffSha256` / `diffAdded` / `diffRemoved`（不记 diff 正文）。canonical JSON 改为固定字段顺序的手写编码，差分测试保证与旧 `map+encoding/json` 输出逐字节一致，**旧哈希链继续可校验**
- 落盘策略 `commandLogFlushMs`（毫秒，全局 CLI `--command-log-flush-ms`）：默认 5000 = 记录先进缓冲，按 5 秒 / 32 条 / 256 KiB 先到批量落盘，优雅退出会补写（硬崩溃最多丢最后 ≤5 秒）；`0` = 写穿，每条命令的结果返回前记录已在磁盘上（最严格，单条约 13µs，批量约 8µs，量级可忽略）。分级加固建议见 [SECURITY.md](../SECURITY.md#加固分级)
- **失败记录始终落盘**（内审需要失败痕迹）；`commandLogOnlySuccess: true` 只影响 `list-servers` 里 `recent=` 展示窗口（仍只展示成功命令）
- `commandLogSize` 只决定内存展示窗口（默认 20 条）和重启后加载的窗口，**不再裁剪磁盘文件**——文件按 16 MiB 或 10000 行先到为准滚动为 `<连接名>.jsonl.<UTC时间戳>`，新文件以 `chain-start` 记录衔接旧文件尾哈希，跨文件链不断
- 单文件校验：`2native-ssh-mcp audit-verify --file .ssh-mcp-logs/prod.jsonl`；校验配置里所有连接（含滚动文件）：`2native-ssh-mcp audit-verify --config-file config.json`。退出码：0=链完整或无日志，2=链损坏/旧格式（stderr 打印文件、行号、期望与实际哈希），1=程序错误
- 升级兼容：启动时发现旧版 `<连接名>.log` 会自动改名为 `<连接名>.log.legacy` 并开新链（stderr 提示一次），旧行不会混入新链
- 全局默认：`--command-log-size <n>` / `--command-log-dir <dir>`；单连接覆盖：`commandLogSize` / `commandLogDir` / `commandLogOnlySuccess`

## 辅助 CLI 用法

```bash
# 预览 ~/.ssh/config 里的主机，确认后再写入配置文件（先备份、原子替换、0600）
2native-ssh-mcp import-ssh-config --ssh-config-file ~/.ssh/config --config-file config.json --host 'prod-*'
2native-ssh-mcp import-ssh-config --config-file config.json --host 'prod-*' --write --conflict skip

# 安装/刷新内嵌 Skill（只处理已存在的客户端目录；--status 查看，--remove 卸载）
2native-ssh-mcp install-skill --target all --status
2native-ssh-mcp install-skill --target all

# 服务端换钥后删除 known_hosts 里的旧行
2native-ssh-mcp hostkey forget example.com:2222 --config-file config.json

# 校验审计哈希链
2native-ssh-mcp audit-verify --file .ssh-mcp-logs/prod.jsonl
2native-ssh-mcp audit-verify --config-file config.json
```

- `import-ssh-config`：默认只预览；`--write` 前校验目标 JSON、保留 `$global` 与未涉及连接/未知字段、先备份再原子替换（`0600`）；`IdentityFile` 只取第一个存在且可读的文件，多跳 `ProxyJump` 逐跳解析为已有或本次导入的连接并建立 `via` 链；不导入密码、`ProxyCommand`、`LocalCommand` 等可执行指令，未知指令列在预览里。
- `install-skill`：两个 Skill 内嵌于二进制；只写入已存在的客户端根目录（不创建 `~/.claude` 等）；逐级 `Lstat` 拒绝 symlink；已有文件按 `<!-- managed-by: 2native-ssh-mcp skill=... -->` 判断归属，内容不同标 `stale` 自动刷新，无标记同名文件报 `conflict` 不覆盖；写入用同目录临时文件 + rename。
- `hostkey forget`：显式删除 `known_hosts` 匹配行（`--config-file` 可按连接名/别名解析主机端口与 `knownHostsFile`）；服务端绝不自动改写已有密钥。
- `audit-verify`：退出码 2 表示断链或旧格式日志；退出码 1 为程序错误。

## 安全

- 启动时检查 `--config-file` 权限（Unix：`chmod 600` 文件 / `chmod 700` 目录；Windows：限制 ACL 修改权限），可用 `--allow-insecure-config-perms` 或配置文件内 `$global.allowInsecureConfigPerms: true` 跳过（不推荐，仅开发用）
- 输出脱敏默认关闭（`redactSecrets: true` 按连接开启）：Bearer token、PEM 私钥块、`password=`/`token=` 等；开启后落盘的 spill 文件也是脱敏后的内容
- 超时或输出超限时按远端 PID 向进程组发送 SIGTERM/SIGKILL（exec；channel Signal 仅作补充）或 Ctrl-C（shell/会话）
- MCP 工具标注 `readOnlyHint` / `destructiveHint`，客户端可据此限制危险操作
- 可选的破坏性命令审批闸门：`approvalMode: "ask-destructive"`（按连接或 `$global`），分类以 Shell AST + 子命令语义为主（解析失败才回退正则），风险 `readonly/low/medium/high/critical/unknown`，`medium` 及以上在 execute-command 与 file-edit 执行前经 MCP elicitation 弹窗征询（file-edit 展示脱敏的 3 行上下文 diff）；`similar` 同类授权仅对 `medium` 且 scope 合法的命令开放、内存保存、断连/热重载/重连失效，文件编辑永不提供；弹窗超时按拒绝，只有客户端未声明 elicitation 或传输失败才 fail-open；`approvalPatterns` 追加你认为危险的（把低风险抬为 medium）、`approvalExemptPatterns` 豁免你认为安全的（优先级最高）——灰色地带完全由用户决定
- 主机密钥不匹配错误带收到/期望密钥类型与 SHA-256 指纹、`known_hosts` 文件与行号、`nextAction`；用 `hostkey forget` 显式清理旧行

详见 [SECURITY.md](../SECURITY.md)。

## 自动发布 Release

推送**带消息的 tag** 即触发 GitHub Actions（`.github/workflows/release.yml`）：

```bash
git tag -a v1.0.1 -m "修复了 xxx"
git push origin v1.0.1
```

工作流会：
1. 交叉编译 6 个平台二进制：Windows / Linux / macOS × amd64 / arm64（`CGO_ENABLED=0`，版本号注入为 tag 名）
2. 每个二进制生成独立的 `.sha256` 校验和文件
3. 创建 GitHub Release，**日志内容 = tag 的 message**（通过 GitHub API 读取 annotated tag 对象，避免 runner 本地 lightweight tag 回退成 commit message 的问题），附件为全部二进制 + 校验和 + `.mcpb` + 一份 CycloneDX SBOM（`2native-ssh-mcp.cdx.json`）
4. 把 SLSA provenance 和 SBOM 证明发到仓库 Attestations 页。校验下载的文件：

```bash
gh attestation verify --repo daidaiJ/2native-ssh-mcp 2native-ssh-mcp-linux-amd64
```