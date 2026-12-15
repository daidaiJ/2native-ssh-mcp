> [中文](FEATURES.md)

# Features & Known Limitations

Full field semantics live in the [AGENT_GUIDE](AGENT_GUIDE.en.md) (token-efficient) and [HUMAN_GUIDE](HUMAN_GUIDE.en.md) (readable); security design in [SECURITY.en.md](../SECURITY.en.md).

## Features

- **Dual transport modes**: stdio (MCP client subprocess) and streamable HTTP (persistent daemon)
- **Configuration hot reload**: `--config-file` is watched by default (`--hot-reload=false` disables), polling a content digest; edits atomically replace the connection table — invalid edits are logged and keep the running config until the next change. Transport changes (host/port/auth/transport) disconnect and reconnect as needed; pure policy changes (allow/deny lists, approval, redaction, etc.) leave live connections alone; removed connections have their sessions cleaned up, and command logs are reconfigured in place or retired
- **Five tools** (minimal necessary set, aligned with upstream classfang + session consolidation):
  - `list-servers` — List servers + active sessions
  - `execute-command` — Remote execution; optional `sessionName` to execute within a stateful session; `background: true` moves the command into a background job and returns `sessionName`/`logPath` immediately — **background long-running work is a special mode of this tool**, not a separate tool
  - `session` — Session lifecycle `action=open|read|close|list` (poll background logs with `read`; `waitMs` blocks for new output instead of empty polling)
  - `file-transfer` — Upload/download with progress notifications, deduplication, and resumable transfer (resume writes to remote `<target>.part`); **recursive directory transfer** (auto-creates remote parent dirs, per-file atomic landing, a single-file failure does not abort the batch, results aggregate `files`/`failed`); atomic upload (same-dir `.part` + posix-rename, failure does not truncate an existing target); sha256 check after single-file transfer (`unverified` if remote has no `sha256sum`, hard error on mismatch); single-file transfer rejects symlink targets via `Lstat`, preserves the mode of existing targets, and creates new files as `0600` (downloading a remote executable yields `0755`)
  - `file-edit` — `action=read|write|replace|rollback`: read a remote UTF-8 text file (≤256 KiB, returns sha256/mode); `write` creates a new file (omit `ifSha256`, mode `0600`) or atomically overwrites an existing one (requires `ifSha256`, preserves mode); `replace` requires `ifSha256` and swaps one unique exact `oldText` (0 or multiple matches → `FILE_CONFLICT`); writes use a same-directory temp file + `posix-rename` with hash/mode rechecks before and after commit; rollback by `changeId` (removes a created file); saves a local backup under `stateDir/file-backups` before overwriting (`0700`/`0600`, 7-day TTL, 200 entries/64 MiB cap); `read` stays redacted when `redactSecrets=true` while `write`/`replace` accept caller-supplied raw text; goes through the destructive-command approval prompt (showing path and content preview) and the audit log
- **Destructive-command approval (MCP elicitation, optional)**: per-connection `approvalMode: "ask-destructive"` — before `execute-command` runs a command classified as destructive, the human is prompted via MCP elicitation (decline/cancel means it is not executed and the agent is told). Classifier = built-in rules + `approvalPatterns` (user-added "ask" patterns) + `approvalExemptPatterns` (user "never ask" patterns, highest priority) — gray areas are entirely yours to decide. Clients without elicitation support fail **open**: the command runs with an advisory note. `list-servers` reports each connection's mode and whether the client can prompt. See [SECURITY.en.md approval gate](../SECURITY.en.md#approval-gate-destructive-commands)
- **Agent Skill**: [`skills/2native-ssh-mcp-helper`](../skills/2native-ssh-mcp-helper/SKILL.md) (installation & configuration), [`skills/2native-ssh-mcp-agent`](../skills/2native-ssh-mcp-agent/SKILL.md) (remote execution defense and output/token strategies)
- **Connection lifecycle**: Lazy connection (established on first call), kept alive after execution per the connection's `keepAliveMs` (default 10 minutes; `-1` closes right after each command), automatically disconnects when idle; in-flight commands are protected from accidental disconnection by idle/heartbeat cleanup
- **Reliability**: TCP keepalive + application-level heartbeat (OpenSSH semantics: any reply confirms liveness, single in-flight send); foreground timeouts kill the remote process group by PID (channel Signal is only a fallback — OpenSSH often ignores it); exec allocates no PTY by default (enable per connection with `pty: true`; background jobs follow the same setting when deciding whether to wrap the job in `script`); background tasks started on a separate PTY-less channel (setsid to detach from session), **survives connection interruptions**, and sessions can be automatically reconnected and reattached; non-zero exit codes are normal results (check `exitCode`), connection failures report `SSH_CONNECTION_LOST` (`retriable=false`, includes partial output, not safe to blindly replay); interrupted results also carry `executionState` (`started` = the command did run, outcome unknown; `unknown` = the connection dropped, so it may never have started, may be running, or may have finished) and a `guidance` string naming the next step; a panicking tool handler is caught in place and returned as that call's error response instead of leaving the request hanging; the HTTP transport sets header/idle timeouts and a request-body cap
- **Session retention**: Sessions and remote logs are retained for 60 minutes after background job completion; `read` can replay from `offset=0` (JSON includes `logPath`/`exitCode`), `close` is idempotent and can be called repeatedly; the remote log is capped (`backgroundLogMaxBytes`, default 8 MiB) — past the cap the oldest bytes are trimmed and counted (`read` reports `droppedBytes`) while the first 64 KiB of the output are kept aside, and a read that lands in the trimmed region returns the kept beginning, an omission marker and the newest bytes in one answer
- **Background idempotency and recovery**: the background job registry persists in the local state directory (precedence `--state-dir` > `$global.stateDir` > default `.ssh-mcp-state`, dir `0700`, file `0600`, 7-day TTL, stores command hashes only, never command text) and restores logical sessions after restart; `idempotencyKey` returns `reused=true` for the same key and command, `IDEMPOTENCY_CONFLICT` for the same key with a different command, and `JOB_PURGED` once cleaned up; submission failures return `submissionState=unknown` with `stage`/`admission`/`nextAction` so the caller checks remote state first
- **Stateful stream reading**: redaction and UTF-8 sanitization in `session action=read` keep state across chunks — split secrets/PEM blocks and multi-byte runes are neither missed nor misreported; overlong lines (>64 KiB) are masked whole; seeks, trim gaps, and head replays reset the stream state automatically
- **Output processing**: ANSI escape sequences (colors/progress bars) are stripped by default (`stripAnsi: false` to disable); large outputs are handled in layers — ≥4KB head/tail summarization (`outputCompressLight`/`outputCompressThreshold`), ≥8KB (`outputSpillThreshold`, `-1` to disable) spills the full output to a local directory (default `.ssh-mcp-out/`, `outputSpillDir` configurable, keeps the newest 32), MCP result keeps only a notice + a first-8/last-4-line preview (failures print last); Agent uses local Read/Grep for the full text without re-running remotely
- **Truncation is explicit**: hitting `maxOutputBytes` sets `truncated: true` and `clippedBytes` in the error JSON and states that the returned output is incomplete; compressed output names the omitted line count and says it is incomplete; a spill preview says it is not the complete output; a `session action=read` cut by `maxBytes` returns `truncated` / `remainingBytes` and tells the caller to continue from the returned `offset` — a prefix is never mistaken for the whole output
- **Result rendering**: successful execute-command results default to sectioned plain text (real newlines: stdout → `[stderr]` → `[exit code] N` → spill notice), directly readable by humans and models; set `resultFormat: "json"` per connection for structured CommandResult JSON; error paths always stay JSON (`code`/`message`/`retriable`/`partial`/`replaySafe`/`executionState`/`guidance`); `session action=read`/`list` and `list-servers` follow the same switch (text by default, never both payloads), and `$global.resultFormat` sets it for every connection at once
- **Audit log (tamper-evident)**: Appends executed commands per connection (excludes output) as a SHA-256 **hash chain** — any later tampering is pinpointed to the exact line by `audit-verify`; failed commands always reach disk, `commandLogOnlySuccess` only filters the list-servers display window; files rotate at 16 MiB / 10000 lines with the chain spanning rotations (configured via `commandLogSize` / `commandLogDir` / `commandLogOnlySuccess`, verified via `audit-verify --file|--config-file`)
- **Security**: Command whitelist/blacklist, path whitelisting (local/remote, configurable via `localPathMode` for local paths: cwd / list / any), credential isolation (SSH credentials stay local, never exposed to the model), output redaction (`redactSecrets`, off by default — scanning secret-bearing large output is expensive, enable per connection when needed), configuration permission checking (Unix `0600`/`0700`, Windows ACL; can be skipped with `--allow-insecure-config-perms` or `$global.allowInsecureConfigPerms`)
- **Authentication & Compatibility**: Password/private key/ssh-agent/Pageant/keyboard-interactive authentication (2FA: the server's challenge pops up live in the MCP session that triggered the dial, 2-minute timeout; declined/timed-out/unsupported prompts fall back to `SSH_MCP_2FA_CODE` and the server has the final say — never wedges or blocks other connections), proxy (SOCKS5/HTTP/HTTPS), cipher/kex algorithm configuration (compatible with older servers)
- **File transfer performance**: per-file SFTP pipelining (`sftpConcurrency`/`sftpChunkSize`) — uploads write chunks concurrently and downloads use pkg/sftp's pipelined reader, so any file larger than one chunk overlaps round trips; directory transfers move `sftpFileConcurrency` files at once (default 4), so a tree of small files is not serialized behind per-file round trips; SFTP clients pooled per connection (idle 5 min recycle), `sftpTimeoutMs` is a **no-progress timeout** rather than a wall-clock cap (healthy large transfers are no longer cut off by wall time), resumable transfer, deduplication, progress notifications; single-file verification can be disabled with `sftpVerifyChecksum: false` (saves a full remote read)
- **Dedicated SFTP connection**: `sftpDedicatedConn` (per connection or `$global` default) runs file transfers over their own SSH connection — gateways with a shadow container / session-scoped overlay in front of sshd discard files written over the reused shell session; the connection is created lazily (dialed on first transfer), recycled after 5 idle minutes, and keepalive-probed before reuse (auto-redials if the gateway dropped it)
- **Jump-host tunnel**: `via` (OpenSSH ProxyJump) performs the second SSH handshake through the jump host's `direct-tcpip` channel — jump host and target authenticate independently with their own host key checks, no agent forwarding; exec/shell/SFTP/background behave exactly as a direct connection, and `list-servers` labels targets with `via=`; cycles, self references, via+proxy conflicts, and multi-hop syntax fail at startup; compatible with standard OpenSSH jump hosts, not with menu-driven appliances (use `transportMode: shell` + `commandTemplate` for those)
- **HTTP daemon**: `start/stop/status/kill` subcommands + reference counting + PID file + health check endpoint; `install` registers Windows auto-startup with one click
- **Automated releases**: Pushing a tagged commit with a message triggers GitHub Actions to build 6-platform binaries and create a Release (uses tag message for release notes), see [DEVELOPMENT.md](DEVELOPMENT.en.md#automated-release)

## Mechanism Notes

Three mechanisms for special environments. Defaults are unchanged; enable per connection (or via `$global`).

### 1. Dedicated SFTP connection — `sftpDedicatedConn` (default off)

**Problem**: some gateways put a shadow container / session-scoped overlay in front of sshd — files written over the reused shell/exec session are discarded when it ends, showing up as "upload succeeded but the file is gone".

**Mechanism**: when enabled, file transfers stop reusing the SSH connection that runs commands and dial their own connection for SFTP:

| Stage | Behavior |
|---|---|
| Setup | **Lazy**: dialed on the first transfer, never pre-connected with the main connection |
| Keep-warm | Returned to a dedicated pool after each transfer; every use resets the 5-minute idle TTL, after which it closes (SSH connection included) |
| Liveness | Keepalive-probed before pool reuse; auto-redials if the gateway dropped it |
| Verify | The post-transfer sha256 check runs over that same dedicated connection, verifying exactly the bytes written |

Config: `"sftpDedicatedConn": true` (per connection or `$global`).

### 2. history log supplement — `historyFromLog` (default off)

**Problem**: exec-mode commands run in a throwaway non-interactive shell where the `history` builtin prints nothing; interactive sessions get truncated by HISTSIZE — an agent reconnecting to a session has no context to resume from.

**Mechanism**: when enabled, executing a **bare `history` / `history <n>`** (no pipes, no `-c`-style flags) that returns **fewer than 10 remote entries** appends this MCP's command log (which covers both exec and session executions) to the output in chronological order:

- **Tail-deduped**: commands already listed remotely are not repeated; duplicates keep only the most recent occurrence
- The supplement block carries a `# --- supplemented ... ---` header, one `  -  <command>` per line, and the result JSON gains `historySupplemented: N`
- No supplement when the output was spilled, truncated or interrupted, keeping previews honest

Config: `"historyFromLog": true` (per connection or `$global`).

### 3. Output encoding — `utf8Sanitize` (default on)

Remote output is **never assumed to be UTF-8** (GBK/Big5/latin-1 servers are common). Output passes a validity check first: invalid sequences become per-byte `\xNN` escapes — safe for JSON transport, original bytes recoverable — and the result JSON carries `nonUtf8: true`. For readable text, convert remotely with `iconv -f gbk`; set `false` to get raw bytes back (caller accepts the JSON-compatibility risk).

### 4. Command forms and the auditable equivalent — `args` / `scriptFile` / `lintMode` / `scriptCleanup`

**Problem**: when an agent hand-writes nested quoting, the mistake is silent — the outer shell eats the inner `$1`, the command still exits 0 with plausible output (measured on Ubuntu 24.04). The audit trail is unreadable too: wrap the command in base64 and the log holds an opaque blob.

**Mechanism**: `execute-command` accepts three command forms, and the **audit record always keeps a readable equivalent**:

| Form | What runs remotely | Audit record |
|---|---|---|
| `cmdString` | the text as written | the text as written |
| `cmdString` + `args` | each argument single-quoted by the server, with no shell parsing | the same command line with only the quoting a shell needs (e.g. `grep -rn 'foo bar' /etc`) |
| `scriptFile` | staged to `/tmp/.2native-ssh-mcp-<name>-<rand>.sh` over SFTP (0700, `.part`+rename), then run | the script text itself, headed by a comment naming the source, the staged path and the interpreter |

- The whitelist/blacklist, the destructive classifier, the approval prompt and the hash-chained audit record all see the readable equivalent; argv mode matches policy against the **original** arguments, so quoting cannot hide a hit. A `scriptFile` is uploaded only after those checks pass, so a refused call never leaves a remote temp file.
- `lintMode` (`off` / `warn` default / `strict`) checks structure before the command is sent: the `$1` an outer shell silently swallows (`sh -n` cannot see this), and unterminated quotes/backticks/heredocs (`strict` refuses them without a remote round trip). `strict` returns `COMMAND_LINT_FAILED` for error-class findings; `args`/`scriptFile` are not linted (the former is already quoted per argument, the latter is parsed by the remote interpreter itself). Background jobs go through the same lint. It is a **connection setting** (a policy switch the caller cannot override).
- `scriptCleanup` (connection setting, default on) removes the staged script once it finishes; the cleanup is written as `(exit $rc)` in a subshell so it **cannot lose the exit code** (a bare `exit` would skip the background starter's exit-code write). A run interrupted by timeout or the output limit skips the cleanup — a known trade-off.
- Once connected, the remote `base64`/`jq` capabilities are probed once (the `capabilities=` segment in `list-servers`). The probe is a plain one-line command; `autoProbe: false` turns it off for connections whose remote side records every command (bastion, session recording).

## Known Limitations

- Go's `x/crypto/ssh` does not support SSH zlib compression ([golang/go#22795](https://github.com/golang/go/issues/22795)); for high-latency/low-bandwidth scenarios, rely on TCP keepalive and SFTP concurrent transfers (`sftpConcurrency`) to mitigate
- Host key verification defaults to `accept-new` (records first connection to `known_hosts`, rejects subsequent key changes); for dynamic IP / frequently rotated keys, set `"hostKeyCheck": "none"`
- SFTP upload/download is not supported in shell transport mode
- Local WSL has **no** separate transport mode: treat it as a normal Linux SSH target (sshd inside the distro). Do not launch this process with `"command": "wsl"`; `file-transfer` `localPath` is a path on the OS running MCP. See [HUMAN_GUIDE Connecting to local WSL](HUMAN_GUIDE.en.md#connecting-to-local-wsl) for ports, localhost, and 9P paths
