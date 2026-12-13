# Handoff: GPT-6.3 Astra inside Claude Code

GPT-6.3 Astra runs in Claude Code's `/model` picker next to Opus and Fable. Claude Code builds every request itself; a plugin hook reroutes the Astra ones over a Unix socket to a local Go gateway, which calls the ChatGPT Codex backend with the Codex CLI's ChatGPT login. Claude requests go to Anthropic as before. The design and its evidence are in `.work/plan/spec.md` (git-ignored); decisions are in `.work/ledger`.

## Shape

```
Claude Code engine ── Claude models ─────────────────────────────► api.anthropic.com
   │   (route hook strips Astra reasoning blocks first)
   └─ model gpt-6.3-astra: http.fetch hook reroutes the engine's own request
          └─ unix socket ─► gateway (Go, systemd user unit) ─ HTTPS SSE ─► chatgpt.com/backend-api/codex/responses
   turn.step hook: usage-limit fallback to Opus
   advisor tool: Claude advisors via $.model.complete; Astra advisor via curl --unix-socket
astra-media MCP (same binary, `mcp` argument) ── marker records ─► gateway expands them on Astra requests
```

Nothing spawns `codex`. The gateway keeps an auth cache, a model metadata cache, the quota state, a media expansion cache and two short-lived per-request memories (detached non-stream results, post-commit failures). Conversation threads are stateless: a `thread: continue` request gets the real API's `thread_not_found` 404 and the engine replays the full conversation.

## Files

Go, package main, one binary `claude-codex-proxy`:

| File | Holds |
|---|---|
| main.go | arguments (`mcp`, `--version`, none = serve), socket listener |
| contract.go | wire types, API errors |
| auth.go | `$CODEX_HOME/auth.json` read, expiry, refresh, persist (shared with the Codex CLI) |
| backend.go | headers, model metadata, POST /responses, SSE reader |
| backend_errors.go | backend error classification |
| translate.go | Anthropic Messages request → Responses input |
| gateway.go | HTTP handler, SSE writer, usage, quota state, keepalives |
| estimate.go | input token estimate (`count_tokens`, overflow messages) |
| media.go, media_mcp.go | astra-media MCP server, marker records, ffmpeg expansion |

Plugin `plugin/` (Claude Code plugin `astra-bridge`, hooks only):

| File | Holds |
|---|---|
| hooks/route.js | http.fetch reroute of Astra requests, scrub of Astra reasoning from Claude requests, side requests while limited; the `version` constant |
| hooks/fallback.js | usage-limit fallback to Opus and the return to Astra |
| hooks/index.js | registration, advisor tool, `/advisors` command |
| hooks/advice.js, advisors.js, provider.js, request.js, tools.js | independent advisors |

`plugin/README.md` is the user-facing description. `install/` holds the unit file, the install and restore tooling, the documented settings fragment and the `astra` subagent.

## Socket and version

The gateway listens on `$XDG_RUNTIME_DIR/claude-codex-proxy/gateway.sock` (mode 0600, directory 0700); `ASTRA_GATEWAY_SOCKET` overrides the path for the gateway and the plugin alike. At start, a socket that answers a connect means another gateway runs and the start fails; a stale socket owned by the user is removed; any other file type or owner fails the start.

The binary prints its commit with `claude-codex-proxy --version` and sends it as `x-astra-version` on every response. The plugin carries the same commit in `const version` in hooks/route.js and logs a mismatch once. Both read `dev` in the repo; the install stamps the commit.

## Build and test

```
go vet ./...
go test -race ./...
node --test test/
go build -ldflags "-X main.version=$(git rev-parse HEAD)" -o claude-codex-proxy .
install/test-install.sh
```

`install/test-install.sh` runs the install against a scratch HOME with stub `systemctl` and `claude`, starts the real gateway on a scratch socket, then checks the restore script (keys written after the install survive, the install's keys return, the systemd steps run when `claude mcp` fails, a symlinked `settings.json`), the refusals that happen before any change and the rollback on a failed verification. It never touches the real HOME. Media needs `ffmpeg` and `ffprobe` on PATH.

## Live-check seams

| Variable | Effect |
|---|---|
| `ASTRA_GATEWAY_SOCKET` | socket path for a scratch gateway; the plugin follows it too |
| `ASTRA_LIVECHECK=1` | enables the two URL overrides below; without it they are ignored |
| `ASTRA_BACKEND_URL` | backend base URL instead of chatgpt.com (a fake backend, for example one that returns `usage_limit_reached`) |
| `ASTRA_TOKEN_URL` | token refresh endpoint instead of auth.openai.com |
| `CODEX_HOME` | directory holding `auth.json` (default `~/.codex`) |

Real-session checks run in `~/code/claude-astra-checks` with `claude --plugin-dir <worktree>/plugin` and a scratch gateway on its own socket.

## Install

Run from a clean checkout of the commit to install:

```
install/install.sh --dry-run
install/install.sh
```

The script refuses a checkout with uncommitted or untracked changes and prints the commit. Before it changes anything it checks that `git`, `go`, `python3`, `curl`, `claude` and `systemctl` are on PATH, that `XDG_RUNTIME_DIR` names the user manager's runtime directory, that the settings edit below succeeds on a copy of `settings.json`, and that no process other than the unit's main process serves the socket. It builds the binary with the commit stamped, then backs up every file it touches to `~/.local/state/claude-codex-proxy/backups/<YYYYmmdd-HHMMSS>-direct/` and writes `restore.sh` there. Then it:

- installs the binary to `~/.local/lib/claude-codex-proxy/claude-codex-proxy`, outside the checkout, so a later build or branch switch does not change the running gateway;
- installs `install/claude-codex-proxy.service` to `~/.config/systemd/user/`, reloads and restarts it (the unit's `RuntimeDirectory` gives the socket directory);
- moves the old `~/.claude/skills/astra-bridge` into the backup and copies `plugin/` there with the commit stamped;
- replaces the user-scope `astra-media` MCP entry with `claude mcp remove` / `claude mcp add`, pointing at the installed binary;
- installs `install/astra.md` to `~/.claude/agents/astra.md`;
- edits `~/.claude/settings.json`: the Astra `modelPicker` row (other rows kept), `modelSettings["gpt-6.3-astra"].effortLevel` `high` if absent, `env.CLAUDE_CODE_MAX_CONTEXT_TOKENS` `828400`, `autoCompactWindow` `750000` if absent, and removes `env.ANTHROPIC_BASE_URL` when it is the old gateway's `http://127.0.0.1:18463` (with or without a trailing slash; any other value stops the install before it changes anything). Each key it sets or removes is recorded with its previous value or absence in `settings-changes.json` in the backup. A symlinked `settings.json` is edited at its target; the link stays. `model`, `effortLevel`, other model settings, permissions and `CLAUDE_CODE_EXPERIMENTAL_CODE_MODE` are left alone. `install/settings.json` shows the fragment.

It then checks that the unit is active, the socket is 0600 in a 0700 directory, `count_tokens` answers 200 with `x-astra-version` equal to the commit, the installed plugin carries the commit, and `claude mcp list` shows `astra-media` connected. Any failed check runs `restore.sh` and exits non-zero.

828400 is the gateway's context limit (the overflow message uses the same constant); 750000 leaves room for auto-compaction below it. `promptSuggestionEnabled` should stay false: a suggestion on an Astra session is a full Astra request per turn.

After an install, restart open Claude Code sessions: they keep the plugin they loaded at start.

## Rollback

```
bash ~/.local/state/claude-codex-proxy/backups/<timestamp>-direct/restore.sh
```

It moves the installed binary, unit file, plugin directory and agent file into `undone/` inside the backup and copies the saved ones back, then reloads systemd, disables the unit if the install enabled it and restarts it. Then it puts back, with the same order-preserving editor, only the `settings.json` keys listed in `settings-changes.json` (a removed key returns to its old position; a section the install created is removed only if it is empty), and last restores the old `astra-media` entry with `claude mcp remove` / `claude mcp add`. Every other key of `settings.json` and all of `~/.claude.json` stay as they are now, so changes made since the install survive; the copies of both files in `files/` are for manual recovery only. A failed `claude mcp` call or settings step does not stop the earlier steps: the script finishes, prints the exact command to run by hand and exits non-zero.

## Known boundaries

- If the plugin is not loaded (load error, organization guard), the picker still lists Astra, and an Astra request goes to Anthropic with its history, reasoning carriers included, and fails there as an unknown model. The plugin cannot prevent this.
- Code Mode is decided at session start. Start on a Claude model that supports it (Opus 5.5) and switch to Astra; a session started on Astra gets ordinary tools.
- On a usage limit the session continues on Opus and returns to Astra on the first user message after the reset. To go back earlier: close the affected sessions, delete the plugin store key `limitedUntil/<account hash>` (the hash is in `astraAccount`), restart the gateway with `systemctl --user restart claude-codex-proxy`, then reopen Claude Code. This clears only the local record.
- A Codex re-login to another account while limited keeps the old limit until its reset, because the account hash is learned from gateway responses.
- Once any plugin hooks `http.fetch`, every plugin's `$.http.stream` response arrives in one piece.
- Using the ChatGPT subscription login outside Codex may conflict with OpenAI's terms; the owner is aware.
