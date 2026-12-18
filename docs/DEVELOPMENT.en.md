> [中文](DEVELOPMENT.md)

# Development & Release

## Project Structure

```
2native-ssh-mcp/
├── main.go                        # Entry point: subcommand dispatch (start/stop/status/install…) + stdio/HTTP dual transport
├── main_import.go / main_skills.go / main_hostkey.go  # Helper CLIs: import-ssh-config / install-skill / hostkey forget
├── internal/
│   ├── config/                    # SSH configuration types, defaults, CLI parsing, ${ENV_VAR} interpolation, hot-reload watcher
│   ├── approval/                  # Approval classification: Shell AST (ast.go/classify.go/paths.go/rules.go/services.go) + regex fallback on parse failure
│   ├── hostkey/                   # Host key fingerprints and explicit known_hosts cleanup (hostkey forget)
│   ├── importer/                  # ~/.ssh/config importer (host filter, conflict policy, via chain, atomic write)
│   ├── sshconfig/                 # ~/.ssh/config parsing (quotes/Key=Value/Match/Include depth/tokens/multi-hop ProxyJump/Unsupported)
│   ├── logger/                    # stderr logging (doesn't pollute stdio protocol)
│   ├── manager/                   # Connection management core
│   │   ├── manager.go             #   Lazy connection, idle keep-alive, path validation, command logging
│   │   ├── dial.go                #   Authentication (password/private key/agent/Pageant/2FA), proxy, via jump tunnel, cancelable in-flight dial
│   │   ├── hostkey.go             #   Host key verification (accept-new/strict/none, known_hosts; errors carry fingerprint/line)
│   │   ├── exec.go / startmarker.go # exec mode command execution (sh -s wrapper, PID/PGID startup marker, timeout/output limits/exit code)
│   │   ├── shell.go               #   shell mode (marker protocol, ANSI cleanup, serial queue)
│   │   ├── background.go / background_start.go # Background tasks (detached exec, log polling, bounded log, stopping)
│   │   ├── session.go             #   Named sessions (CWD preservation, reattachment after disconnect, idle TTL)
│   │   ├── heartbeat.go / traffic.go # Application-level heartbeat (keepalive semantics, traffic liveness, in-flight protection)
│   │   ├── kbdint.go              #   Keyboard-interactive auth (2FA challenge via MCP elicitation, env fallback)
│   │   ├── result.go / bastion.go # Structured result (exit code, status, ANSI stripping) and bastion rejection guidance
│   │   ├── compress.go            #   Large output head/tail compression
│   │   ├── redact.go              #   Output redaction
│   │   ├── sftp.go / sftp_op_pool.go / sftp_fallback.go / sftp_directory_limits.go # File transfer (concurrent copy, channel pool/fallback, directory cap, progress, dedup, resume)
│   │   ├── status.go              #   Remote system status collection (hostname/OS/memory/disk, etc.)
│   │   ├── commandlog.go / audit_canonical.go # Audit log (append-only JSONL, SHA-256 hash chain, hand-written canonical JSON, batched flush, rotation)
│   │   └── reload.go              #   Config hot reload (connection generation check, cancel in-flight dials, removed-connection cleanup)
│   ├── daemon/                    # HTTP daemon: PID file, refcount+guest lease, admin endpoints, Windows auto-start
│   └── tools/                     # MCP tools: list-servers / execute-command / session / file-transfer / file-edit
│                                  # plus approval_gate.go, similar_grants.go, file_diff.go (approval prompts, similar grants, diff previews)
├── skills/embed.go + install.go   # embedded skills via go:embed + install-skill install/refresh (symlink/ownership/conflict/atomic write)
├── SECURITY.en.md                 # Threat model, audit flush policy, tiered hardening (Chinese: SECURITY.md)
├── docs/                          # Guides and topic docs (Chinese by default; .en.md is the English version)
├── skills/                        # Agent Skills (installation / remote execution strategies)
├── .github/workflows/ci.yml       # push/PR → ubuntu-latest go test -race ./...
├── .github/workflows/release.yml  # tag push → 6-platform build + Release; "-registry" tag → publish to MCP Registry
├── LICENSE                        # ISC (includes upstream copyright notice)
└── README.md                      # Chinese (default); English version: README.en.md
```

## Build & Test

```bash
go build ./...
go test -race ./...
```

### Integration tests (real environment required)

```bash
# ProxyJump dual-sshd container fixture: bastion publishes a host port,
# internal is reachable only through the compose network. Skips cleanly
# without Docker, so the default CI is unaffected.
go test -tags integration ./internal/manager/ -run ProxyJump -v

# The remaining integration tests use a reachable connection from the
# repo-root config.json (e.g. a WSL sshd)
go test -tags integration ./internal/manager/ -run ExecKill -v

# When config.json is not at the repo root (e.g. you reuse the MCP client's
# copy), point the tests at it
SSH_MCP_TEST_CONFIG=/path/to/config.json go test -tags integration ./internal/manager/ -v
```

`escape_integration_test.go` covers the escaping work: argv delivered byte-for-byte (against the naive join's splitting/globbing), `scriptFile` staging + run + cleanup, the background exit code surviving the cleanup subshell, lint warn/strict behavior, the readable equivalent in the audit record, and the capability probe (including `autoProbe: false`).

### Benchmarks

```bash
# Output pipeline (stripANSI / redact / compress, pure local, no SSH needed)
go test ./internal/manager/ -bench BenchmarkOutput -benchmem

# Audit log path (canonical JSON + hashing, append write-through vs batched
# buffering, legacy rewrite-model comparison; pure local, no SSH needed)
go test ./internal/manager/ -bench 'BenchmarkCommandLog|BenchmarkAuditCanonicalHash' -benchmem

# SFTP transfer throughput (integration tag; needs a reachable connection in
# config.json, e.g. a WSL sshd)
go test -tags integration ./internal/manager/ -bench BenchmarkTransfer -benchmem
```

**Measured data** (2026-09-11, Ryzen 5 4600H, WSL2 Ubuntu-22.04 localhost sshd; 1 MiB text for output benchmarks, 16 MiB file for transfers, median of 5 fixed rounds):

| Benchmark | Result |
|---|---|
| stripANSI, plain 1 MiB | ~15 µs (~70000 MB/s, 0 allocs) |
| stripANSI, ANSI-dense 1 MiB | ~1.9 ms (~550 MB/s, 1.9 MB allocs) |
| RedactSensitiveOutput, with secrets 1 MiB | ~4.7 ms (~220 MB/s) |
| SFTP upload 16 MiB (32KB chunks) | ~52 MB/s |
| SFTP download 16 MiB (32KB chunks) | ~95 MB/s |

**Before/after pprof optimization** (2026-12-18, same environment, `go test ./internal/manager/ -bench 'BenchmarkOutput|BenchmarkCommandLog|BenchmarkAuditCanonicalHash' -benchmem`, single sampling run):

| Benchmark | Before | After | Change |
|---|---|---|---|
| `BenchmarkAuditCanonicalHash` | 8085 ns, 2450 B / 48 allocs | 1049 ns, 448 B / 2 allocs | hand-written fixed-field-order canonical JSON + fixed-buffer hashing |
| `BenchmarkCommandLogAppendChain` | 13012 ns, 4112 B / 52 allocs | 5423 ns, 2126 B / 7 allocs | buffer reuse, no re-encoding/re-allocation per record |
| `BenchmarkCommandLogAppendBuffered` | 11151 ns, 4486 B / 51 allocs | 4053 ns, 2500 B / 6 allocs | same |
| `BenchmarkOutputCompress1MiB` | 624 µs, 632 KB / 19 allocs | 420 µs, 221 KB / 14 allocs | in-place reuse of compression buffer |
| `BenchmarkOutputStripANSIAnsi1MiB` | 1941 µs, 1.88 MB / 24 allocs | 1133 µs, 1.06 MB / 14 allocs | skip non-matching spans |
| `BenchmarkOutputRedactPlain1MiB` | 2042 µs, 9.7 KB / 22 allocs | 1172 µs, 5.4 KB / 12 allocs | single-pass byte-table scan and fast rejection |
| `BenchmarkOutputRedactWithSecrets1MiB` | 4283 µs, 1.08 MB / 45 allocs | 2386 µs, 1.07 MB / 26 allocs | same |
| `BenchmarkOutputBuildCommandResultPlain1MiB` | 682 µs, 632 KB / 19 allocs | 476 µs, 221 KB / 14 allocs | `strings.Builder` output |
| `BenchmarkOutputBuildCommandResultANSI1MiB` | 2776 µs, 2.56 MB / 47 allocs | 1637 µs, 1.30 MB / 30 allocs | same |
| `BenchmarkOutputBuildCommandResultRedact1MiB` | 5273 µs, 1.71 MB / 68 allocs | 3142 µs, 1.29 MB / 45 allocs | same |
| `BenchmarkOutputRedactKVScanner1MiB` | 2394 µs, 1.07 MB / 25 allocs | 1375 µs, 1.06 MB / 16 allocs | KV scanner walks bytes directly |

Canonical JSON compatibility is guarded by the differential test in `audit_canonical_test.go`: the same record is encoded by the new hand-written encoder and by a legacy `map+encoding/json` reference, asserting byte-for-byte equality. On Go 1.27 (WSL Ubuntu-22.04) that version's `encoding/json` emits a literal U+FFFD for invalid UTF-8, differing from old-chain bytes; the test normalizes only the reference while the **production encoder is unchanged**, so existing hash chains keep verifying.

Notes:

- On localhost, SFTP throughput is dominated by pkg/sftp protocol behavior; `sftpConcurrency`/`sftpChunkSize` pay off on high-latency links
- `UseConcurrentReads` showed no benefit on low-latency links (downloads -7%) and is not enabled
- `sftpChunkSize` caps at 32KB (the SSH session channel single-data-message limit, hard-rejected by pkg/sftp beyond it); larger configured values clamp

## Automated Release

Pushing an **annotated tag with a message** triggers GitHub Actions (`.github/workflows/release.yml`):

```bash
git tag -a v1.0.1 -m "Fixed xxx issue"
git push origin v1.0.1
```

**Important notes**:

- **Release notes = tag message**. The workflow reads the annotated tag object message via the GitHub API (avoids using the local git on runner — when runners checkout, they might only have a lightweight tag reference and `%(contents)` would fall back to the commit message, turning release notes into the last commit message)
- Builds **6 platforms**: Windows / Linux / macOS × amd64 / arm64 (`CGO_ENABLED=0`, version injected as tag name), outputs named `2native-ssh-mcp-<os>-<arch>[.exe]`
- Each binary includes an independent `.sha256` checksum file
- Each binary is also packaged as an **`.mcpb` bundle** (MCP Bundle: zip + `manifest.json`, `server.type: "binary"`) with its own `.sha256`
- Each platform additionally gets **`2native-ssh-mcp-<os>-<arch>-with-skills.tar.gz`** (`.zip` on Windows): the binary, both Agent Skills under `skills/`, plus README and LICENSE, with its own `.sha256`
- One CycloneDX SBOM (`2native-ssh-mcp.cdx.json`) is attached; SLSA provenance and SBOM attestations are published to the repo [Attestations](https://github.com/daidaiJ/2native-ssh-mcp/attestations) tab (not extra `.intoto` files on the release). Verify a downloaded binary with `gh attestation verify --repo daidaiJ/2native-ssh-mcp <file>`
- Use `git tag -a -m` to create an **annotated tag with a message**; lightweight tags (`git tag v1.0.1`) have no message, so release notes will fall back to the tag name

### Publishing to the official MCP Registry

Publishing to [registry.modelcontextprotocol.io](https://registry.modelcontextprotocol.io) is **explicit and separate**: a plain tag only builds the release; a tag with the `-registry` suffix additionally publishes the matching stable release to the official MCP Registry (via OIDC, no secrets needed):

```bash
git tag -a v1.0.1 -m "Publish v1.0.1 to MCP Registry"
git push origin v1.0.1-registry
```

The `v1.0.1-registry` tag triggers the `publish-registry` job, which downloads the `.mcpb` bundles from the existing `v1.0.1` release, generates `server.json` (6 platform packages), and publishes as `io.github.daidaiJ/2native-ssh-mcp`. Verify with:

```bash
curl "https://registry.modelcontextprotocol.io/v0.1/servers?search=2native-ssh-mcp"
```

### Rebuilding an Existing Release

To add assets to or rebuild an already published tag without moving it, dispatch the workflow from any branch that carries it:

```bash
gh workflow run release.yml --ref main -f tag=v1.9.3
```

The run builds from that tag (the packaging script comes from the triggering branch), then deletes and recreates the release under the same name; release notes still come from the annotated tag message. **This replaces the hashes of existing assets**; do not rebuild a version already published to the MCP Registry, whose entry pins each `.mcpb` `fileSha256`.

## Design decision: command results render as text by default (2026-09-07)

- **Background**: e4888a6 (2026-09-04, just before v1.5.0) switched the execute-command success path from `result.Text()` sectioned text to `commandResultJSON`. MCP clients render text content verbatim, and the `stdout` value inside that JSON is a single escaped string (newlines are literal `\n`), so long output gets soft-wrapped into an unreadable block in terminals; the sectioned text from v1.4.1 and earlier is the readable form for both humans and agents.
- **Decision**: the success path defaults back to `result.Text()`; a per-connection `resultFormat` config was added (`text` default / `json` opt-in, see `SSHConfig.GetResultFormat`). Error paths stay JSON (agents branch on `code`/`message`/`retriable`/`partial`/`replaySafe`); background/session-open info JSON and list-servers are unchanged.
- **Compatibility**: this is a default behavior change — consumers that depend on the JSON shape can set `"resultFormat": "json"` per connection to restore it.

## Design decision: SSHYard review absorption (2026-12-18)

The review notes live in [docs/topics/sshyard-design-review.md](topics/sshyard-design-review.md); landed details and benchmarks are in [FEATURES.en.md](FEATURES.en.md) sections 5–8. Key trade-offs:

- **The primary approval classifier is the AST**: parsed with `mvdan.cc/sh/v3/syntax` and structurally expanded through subcommands; legacy regexes run only as a parse-failure fallback. Dynamic commands and uncovered syntax grade `unknown` (only `medium` and above prompt). `approvalPatterns` raises low risk to `medium` and never lowers a higher risk.
- **Similar grants live only in memory per session**: the key includes connection, MCP session, config generation, connection generation, category and scope; disconnect, hot reload or reconnect invalidates them. File edits never offer `similar`. An elicitation timeout counts as deny; fail-open happens only when the client declared no capability or the transport failed.
- **File-edit diff previews never reach the audit body**: 3-line-context unified diff, LCS cap 250000 with block-diff degradation, truncated at 6000 runes, shared redaction path; the audit records only `diffSha256/diffAdded/diffRemoved`.
- **Canonical JSON is hand-written with fixed field order**: new fields are omitted when empty/zero, a differential test keeps it byte-identical to the legacy encoder so old hash chains keep verifying, and the audit directory is tightened to `0700`.
- **Streaming READDIR is deferred for very large trees**: a 100000-file guard per run prevents memory blowups first and keeps accurate total-byte progress and aggregate semantics; revisit as a threshold-triggered mode when a real huge-directory need appears.
- **SFTP channel pooling is benchmark-gated**: first land "fall back to the shared client when a new channel is refused or the pool is full", then pool per underlying connection (4 in-flight, 2 idle, 60 s TTL, idempotent retry, cancel isolation); `sftpDedicatedConn` keeps its own pool separate. The localhost benchmark only confirms no regression; high-latency (>50 ms RTT) gains still need measurement.
- **Keepalive uses traffic liveness**: any server traffic in the grace window counts as alive, keeping one probe in flight; hot reload cancels in-flight dials and checks the connection generation before write-back.
- **Validation matrix (v1.11.0)**: WSL Ubuntu-22.04 (Go 1.27.1) `go test -race ./...` green; `go test -tags integration ./internal/manager/` 320 PASS (50.6 s); `golangci-lint run ./...` 0 issues; `go vet -tags integration ./...` and `TestStructureGate` pass; MCP stdio e2e covers import/skill/hostkey/approval similar/file-edit diff/audit metadata/audit-verify.

## Design decision: stability and context convergence (2026-10-31)

Surveying comparable SSH MCP servers (Motty's built-in MCP server, TermBridge's execution-semantics ADRs, n0madic/ssh-mcp, remotessh-mcp) surfaced five gaps, each fixed here:

- **A panicking tool handler left the request hanging**: mcp-go's recovery middleware is opt-in and was not enabled — a panic inside a handler fell through to the transport, so the client just waited for its timeout. `newMCPServer` now registers `server.WithRecovery()` with `tools.LogToolCalls` outside it (tool name, duration, error), so a panic becomes that call's error response and is logged.
- **The HTTP transport had no timeouts or size bounds**: `http.Server` now sets `ReadHeaderTimeout` 10s, `IdleTimeout` 2m, `MaxHeaderBytes` 16 KiB, and `/mcp` request bodies are capped at 4 MiB (`limitBody`). DNS-rebinding protection on a loopback listener is built into mcp-go (a non-localhost Host is refused with 403).
- **A background job's remote log was unbounded**: new per-connection `backgroundLogMaxBytes` (default 8 MiB, `-1` keeps everything, settable once via `$global`). The starter pipes the job's output through a `capture()` loop: past the cap the oldest bytes are trimmed, the discarded count goes to a `.drop` file, and the first 64 KiB are copied to `.head`. Trimming happens inside the only writer of the log, so no output can be lost to a race. `session action=read` now treats `offset`/`totalBytes` as **absolute** bytes (counted from the job's first byte, trimmed bytes included) and, when the requested offset falls in the trimmed region, answers with the kept beginning, an omission marker and the newest bytes; the header also reports `droppedBytes`/`logMaxBytes`.
- **Interrupted calls had no actionable recovery semantics**: `CommandResult` gains `executionState` (`started` = the command did run, outcome unknown; `unknown` = the connection dropped, so it may never have started, may be running, or may have finished) and a `guidance` string naming the next step, present on interrupted results only. The session tool, `list-servers` and `skills/2native-ssh-mcp-agent` now state the same contract: a timeout is not a command that did not run — verify the remote state before retrying.
- **The same payload was sent twice**: `session action=read`/`list` and `list-servers` used to append `Raw JSON`/`Servers JSON` after the text. Both now follow `resultFormat` (text by default), settable for every connection with `$global.resultFormat`. The spill preview became a first-8/last-4-line preview (failures print last), and the initialize reply gained an `instructions` note carrying the cross-tool contract (connection choice, spill file, interruption semantics, background sessions).

**Compatibility**: session/list-servers responses no longer include the `Raw JSON`/`Servers JSON` sections by default (set `"resultFormat": "json"` for the structured shape); `offset` now means absolute bytes (old offsets stay valid, they just never rewind); the background log is capped at 8 MiB by default — set `"backgroundLogMaxBytes": -1` on connections that need the whole log.
