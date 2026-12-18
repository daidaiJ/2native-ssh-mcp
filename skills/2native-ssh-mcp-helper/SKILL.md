---
name: 2native-ssh-mcp-helper
description: >-
  Use when the user wants to install, configure, or add a 2native-ssh-mcp MCP
  connection (e.g. "help me set up 2native-ssh-mcp", "configure SSH MCP in Cursor",
  "add a remote host to MCP", "write mcp.json for 2native-ssh-mcp"). Guides
  through binary discovery, config.json creation, credential handling, and
  writing the mcpServers JSON snippet for Cursor / Claude Code / other MCP clients.
---

<!-- managed-by: 2native-ssh-mcp skill=2native-ssh-mcp-helper -->

# 2native-ssh-mcp-helper

Interactive wizard for **2native-ssh-mcp** (Go SSH MCP server). Produces a locked `config.json` plus an MCP client snippet. **Never paste passwords into MCP client args** — use env refs in the config file.

## When to use

- Install or configure 2native-ssh-mcp for Cursor / Claude Code / Cline / Continue
- Add another SSH host to an existing setup
- User asks how to write `mcp.json` for this project

## When not to use

- User wants to change server source code → edit the repo directly
- User only wants to run a remote command → use existing MCP tools after setup

## Workflow

1. **Locate binary**
   - Prefer a release binary: `2native-ssh-mcp` / `2native-ssh-mcp.exe` on PATH or from [GitHub Releases](https://github.com/daidaiJ/2native-ssh-mcp/releases)
   - Or build: `go build -o 2native-ssh-mcp .` in the repo root
   - Confirm: `2native-ssh-mcp --version`
   - Optional: `2native-ssh-mcp install-skill --target all --status` shows the embedded skills' status per client (claude/codex/agents); `install-skill --target all` installs or refreshes stale copies into existing client roots only. Never creates `~/.claude` etc., refuses symlinks, never overwrites an unmarked same-name file (`conflict`).

2. **Choose MCP client** (AskQuestion if available)

   | Client | Config file |
   |---|---|
   | Cursor | `~/.cursor/mcp.json` |
   | Claude Code (global) | `~/.claude.json` → `mcpServers` |
   | Claude Code (project) | `<project>/.mcp.json` |
   | Other | Ask user for path |

3. **Single vs multi host** (AskQuestion)
   - **Single**: one entry in `config.json` keyed `"default"` or a custom name
   - **Multi**: object with multiple keys (`dev`, `prod`, …) + optional `aliases`

4. **Auth** (AskQuestion)
   - `password` → config `"password": "${SSH_MCP_PASSWORD}"`, set env in MCP client
   - `privateKey` → `"privateKey": "~/.ssh/id_ed25519"`, optional `"passphrase": "${SSH_MCP_PASSPHRASE}"`
   - `ssh-config alias` → `"host"` in config matches `~/.ssh/config` Host; CLI `--host alias` only for single-host mode
   - `agent` → `"agent": "/path/to/socket"` or `"pageant"` on Windows
   - `2FA` → `"tryKeyboard": true`. The OTP/challenge prompt pops up in the MCP client (elicitation, 2-minute timeout); unattended/headless setups also set the `SSH_MCP_2FA_CODE` env as fallback

5. **Security prompts** (AskQuestion yes/no each)
   - Command whitelist regexes (recommended for prod)
   - Command blacklist
   - `allowedLocalPaths` / `allowedRemotePaths` (+ `localPathMode`: `cwd` default, `list` = only `allowedLocalPaths`, `any` = unrestricted)
   - Server metadata: `description`, `business`, `aliases`, `notes` for list-servers
   - Jump host, standard OpenSSH bastion: declare the bastion as its own connection (with its own credentials, optional `proxy`), then add `"via": "<bastion-name>"` on the internal host; the target must not also set `proxy`/`socksProxy`. Details: [HUMAN_GUIDE Jump hosts](../../docs/HUMAN_GUIDE.md#跳板机viaopenssh-proxyjump)
   - Bastion with only an interactive menu / no exec: `"transportMode": "shell"` (no SFTP on shell mode); `via` does not apply there
   - Host key check: `"hostKeyCheck"` — default `accept-new` (records unknown keys, rejects changed ones); use `strict` for fixed hosts, `none` for dynamic IP / frequently reimaged machines. `known_hosts` and its directory are auto-created; override path with `"knownHostsFile"`. Both keys work inside the JSON connection object (an earlier mapping omission was fixed). After a legitimate server rekey, run `2native-ssh-mcp hostkey forget <host[:port]> [--config-file config.json]` to remove the stale line explicitly.
   - Destructive-command gate (optional): `"approvalMode": "ask-destructive"` prompts via MCP elicitation for `medium` risk and above (AST-based classification; regex fallback only on parse failure), with `once|similar|deny` options; `similar` grants are memory-only, session-scoped, and file edits never offer them. `"approvalPatterns"` adds what you consider dangerous (raises low to medium), `"approvalExemptPatterns"` exempts (highest priority). Prompt timeout counts as deny; fail-open only without client elicitation support or on transport failure.
   - Existing `~/.ssh/config` hosts can be bootstrapped instead of hand-copied: `2native-ssh-mcp import-ssh-config --config-file config.json --host '<pattern>'` previews; add `--write --conflict skip|overwrite|rename` to merge (keeps `$global` and unknown fields, backs up, atomic `0600`; never imports passwords or executable directives; multi-hop `ProxyJump` becomes a `via` chain).

6. **Write config.json**
   - Store outside the repo if it contains secrets; e.g. `~/.config/2native-ssh-mcp/config.json`
   - Unix: `chmod 600 config.json && chmod 700 $(dirname config.json)`
   - Windows: restrict ACL so other users cannot modify the file
   - Server refuses to start on insecure perms; dev-only escape hatches: CLI `--allow-insecure-config-perms` or `"$global": { "allowInsecureConfigPerms": true }` in the file itself
   - Example:

```json
{
  "dev": {
    "host": "10.0.0.1",
    "port": 22,
    "username": "deploy",
    "password": "${SSH_MCP_PASSWORD}",
    "description": "Dev jump host",
    "aliases": ["dev"],
    "commandWhitelist": ["^ls ", "^cat ", "^df "],
    "allowedRemotePaths": ["/tmp", "/home/deploy"],
    "localPathMode": "cwd"
  }
}
```

7. **Generate MCP client snippet**

   **stdio (default — MCP client spawns the process):**

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "command": "C:/path/to/2native-ssh-mcp.exe",
      "args": ["--config-file", "C:/Users/you/.config/2native-ssh-mcp/config.json"],
      "env": {
        "SSH_MCP_PASSWORD": "your-password-here"
      }
    }
  }
}
```

   **HTTP daemon (optional — shared long-running server):**

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "url": "http://127.0.0.1:8338/mcp"
    }
  }
}
```

   Start daemon once: `2native-ssh-mcp start --config-file /path/config.json --http-addr 127.0.0.1:8338`

   Token rules (v1.3.0+):
   - Loopback listen (default `127.0.0.1`) → no token needed, zero-config for local clients
   - Non-loopback listen (e.g. `0.0.0.0`) → **token required, server refuses to start without one** (fail closed)
   - Token sources, highest first: `--http-token` → env `SSH_MCP_HTTP_TOKEN` → `"$global": { "httpToken": "..." }` (supports `${VAR}` refs)
   - With a token, clients must send `Authorization: Bearer <token>`:

```json
{
  "mcpServers": {
    "2native-ssh-mcp": {
      "url": "http://host:8338/mcp",
      "headers": { "Authorization": "Bearer ${SSH_MCP_HTTP_TOKEN}" }
    }
  }
}
```

   Rules:
   - Use **absolute paths** for binary and config on Windows
   - Each CLI flag and value are **separate** `args` elements
   - Do not put passwords in `args`; use config env refs + `env` block

8. **Merge & write**
   - Read existing client JSON, merge under `mcpServers`
   - If key exists → AskQuestion: overwrite / rename / cancel
   - Show final snippet before write

9. **Verify**
   - Restart MCP client
   - Call `list-servers`, then `execute-command` with `cmdString: "whoami"`

## Quick reference

| Scenario | Config / CLI |
|---|---|
| Multi-host | `--config-file` with object of named connections |
| Alias for connectionName | `"aliases": ["prod-web"]` in config |
| Default connection (connectionName optional) | name a connection literally `"default"`; without it, every tool call must pass `connectionName` explicitly |
| Internal host behind a jump host | `"via": "<jump-connection-name>"` on the target; jump host declared as its own connection |
| 2FA / OTP login | `"tryKeyboard": true` (elicitation popup); `SSH_MCP_2FA_CODE` env for unattended runs |
| Verify audit log | `2native-ssh-mcp audit-verify --file <path>` or `--config-file config.json` |
| Long-running logs | `session action=open` + `background=true`, poll `session action=read` |
| Stateful shell (exec mode) | `session action=open` → `execute-command` with `sessionName` |
| File upload/download | `file-transfer` (exec mode only) |
| Skip config perm check (dev) | `--allow-insecure-config-perms` or `"$global": { "allowInsecureConfigPerms": true }` |
| Host key verification | `"hostKeyCheck": "accept-new"` (default) / `"strict"` / `"none"`; `"knownHostsFile"` to override path; `hostkey forget <host[:port]>` for rekeyed servers |
| Install/refresh embedded skills | `2native-ssh-mcp install-skill --target claude\|codex\|agents\|all [--status] [--remove]` |
| Import OpenSSH hosts | `2native-ssh-mcp import-ssh-config [--ssh-config-file <path>] [--config-file <path>] [--host <pattern>...] [--write] [--conflict skip\|overwrite\|rename]` |
| Approval gate | `"approvalMode": "ask-destructive"`, `"approvalPatterns"`, `"approvalExemptPatterns"` |
| Result shape | `"resultFormat": "text"` (default) or `"json"`, also settable via `$global.resultFormat` |
| SFTP tuning | `"sftpConcurrency"`, `"sftpChunkSize"`, `"sftpFileConcurrency"` (default 4), `"sftpVerifyChecksum"`, `"sftpDedicatedConn"` |
| Background log cap | `"backgroundLogMaxBytes"` (default 8 MiB; `-1` unlimited) |
| Lint / script staging | `"lintMode": "off"\|"warn"\|"strict"`, `"scriptCleanup"`, `"scriptInterpreter"` |
| Audit hardening | `"commandLogFlushMs"` (0 = write-through), `"commandLogDir"`, `"commandLogSize"` (0 disables) |
| HTTP token (non-loopback) | `--http-token` / `SSH_MCP_HTTP_TOKEN` / `"$global": { "httpToken": "..." }` |

## Pitfalls

- **Do not let long terminal output flood the context window.** Avoid commands that dump huge output (`cat` on large files, `tail -f`, recursive `grep`/`find`). Output is capped (`maxOutputBytes`, default 10 MB); at 8KB+ (`outputSpillThreshold`) it is spilled to a local file (default `.ssh-mcp-out/`) with only a notice + preview in the result, and 4-8KB output is head/tail-compressed (`outputCompressLight`), but even compressed output consumes tokens. For long-running or chatty commands use `session action=open` + `background=true` and poll with `session action=read` (bounded by `maxBytes`); to inspect a large remote file, download it with `file-transfer` and read locally instead of `cat`-ing it.
- **Omitting `connectionName` is only valid with a connection named `default`.** There is no silent fallback to the first configured connection: without a `default` connection the call fails with the list of available names. Emphasize this to agents — always pick `connectionName` from `list-servers`.
- Do not use `--password` in MCP `args` (visible in process list)
- `transportMode: shell` disables SFTP file-transfer
- User commands run under POSIX `sh` regardless of the remote login shell — bash/zsh-only syntax needs an explicit `bash -c '...'`; `transportMode: shell` still requires a POSIX-compatible interactive shell
- Config file must be mode 0600 on Unix or server refuses to start
- Named sessions require `transportMode: exec` (default)
- **Local WSL**: SSH to sshd inside the distro (`host: 127.0.0.1`); do not set MCP `"command": "wsl"`. `localPath` is the OS running this binary (Windows paths if the exe is on Windows). If Windows OpenSSH already uses port 22, use another port for WSL sshd. Details: [HUMAN_GUIDE Connecting to local WSL](../../docs/HUMAN_GUIDE.md#connecting-to-local-wsl)

## More docs

- Human guide: [docs/HUMAN_GUIDE.md](../../docs/HUMAN_GUIDE.md)
- Agent guide: [docs/AGENT_GUIDE.md](../../docs/AGENT_GUIDE.md)
- Security: [SECURITY.en.md](../../SECURITY.en.md)
