#!/usr/bin/env bash
set -euo pipefail

repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
real_home=$(getent passwd "$(id -u)" | cut -d: -f6)
[ -n "$real_home" ] || {
  echo "test-install: cannot determine the real home directory" >&2
  exit 1
}

scratch=$(mktemp -d)
export HOME="$scratch/home"
mkdir -m 0700 "$HOME"
if [ "$(cd "$HOME" && pwd -P)" = "$(cd "$real_home" && pwd -P)" ]; then
  echo "test-install: HOME is the real home; refusing to run" >&2
  exit 1
fi

export XDG_RUNTIME_DIR="$scratch/r"
export XDG_CONFIG_HOME="$scratch/xdg/config" XDG_STATE_HOME="$scratch/xdg/state" XDG_CACHE_HOME="$scratch/xdg/cache" XDG_DATA_HOME="$scratch/xdg/data"
export CODEX_HOME="$HOME/.codex"
export GOCACHE="$scratch/gocache" GOPATH="$scratch/go" GOTOOLCHAIN=local
export ASTRA_LIVECHECK=1 ASTRA_BACKEND_URL=http://127.0.0.1:9 ASTRA_TOKEN_URL=http://127.0.0.1:9
unset ASTRA_GATEWAY_SOCKET
export STUB_LOG="$scratch/stub.log" STUB_STATE="$scratch/stub"
mkdir -m 0700 "$XDG_RUNTIME_DIR" "$STUB_STATE" "$scratch/bin"
touch "$STUB_LOG"
export PATH="$scratch/bin:$PATH"

socket="$XDG_RUNTIME_DIR/claude-codex-proxy/gateway.sock"
if [ "${#socket}" -ge 100 ]; then
  echo "test-install: $socket is too long for a Unix socket; set TMPDIR to a shorter directory" >&2
  exit 1
fi

passed=0
failed=0
ok() {
  passed=$((passed + 1))
  printf 'ok   %s\n' "$1"
}
bad() {
  failed=$((failed + 1))
  printf 'FAIL %s\n' "$1"
}
check() {
  local label=$1
  shift
  if "$@"; then ok "$label"; else bad "$label"; fi
}

cat >"$scratch/bin/systemctl" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf 'systemctl %s\n' "$*" >>"$STUB_LOG"
[ "${1-}" = --user ] || exit 1
shift
unit="$HOME/.config/systemd/user/claude-codex-proxy.service"
wants="$HOME/.config/systemd/user/default.target.wants/claude-codex-proxy.service"
pidfile="$STUB_STATE/gateway.pid"
running() { [ -f "$pidfile" ] && kill -0 "$(cat "$pidfile")" 2>/dev/null; }
stop() {
  if running; then
    kill "$(cat "$pidfile")"
    while running; do sleep 0.1; done
  fi
}
start() {
  local command
  command=$(sed -n 's/^ExecStart=//p' "$unit")
  command=${command//%h/$HOME}
  if grep -qx 'RuntimeDirectory=claude-codex-proxy' "$unit"; then
    mkdir -p -m 0700 "$XDG_RUNTIME_DIR/claude-codex-proxy"
  fi
  setsid "$command" >>"$STUB_STATE/gateway.log" 2>&1 </dev/null &
  echo "$!" >"$pidfile"
}
case "${1-}" in
  daemon-reload) ;;
  restart) stop; start ;;
  stop) stop ;;
  is-active) running ;;
  show)
    [ "$*" = "show -p MainPID --value claude-codex-proxy.service" ] || exit 1
    if running; then cat "$pidfile"; else echo 0; fi
    ;;
  enable) mkdir -p "$(dirname "$wants")"; ln -s "$unit" "$wants" ;;
  disable) mv "$wants" "$STUB_STATE/disabled-$(date +%s%N)" ;;
  *) exit 1 ;;
esac
STUB

cat >"$scratch/bin/claude" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail
printf 'claude %s\n' "$*" >>"$STUB_LOG"
exec python3 -I - "$PWD" "$@" <<'PY'
import json, os, sys
cwd, args = sys.argv[1], sys.argv[2:]
path = os.path.join(os.environ["HOME"], ".claude.json")
data = json.load(open(path, encoding="utf-8"))
servers = data.setdefault("mcpServers", {})

def save():
    with open(path, "w", encoding="utf-8") as out:
        out.write(json.dumps(data, indent=2) + "\n")

if args[:2] == ["mcp", "remove"]:
    rest = args[2:]
    assert rest == ["astra-media", "-s", "user"], rest
    if "astra-media" not in servers:
        sys.exit("No user-scoped MCP server named astra-media")
    del servers["astra-media"]
    save()
elif args[:2] == ["mcp", "add"]:
    rest = args[2:]
    split = rest.index("--")
    options, command = rest[:split], rest[split + 1:]
    scope, env, name, i = None, {}, None, 0
    while i < len(options):
        if options[i] == "-s":
            scope, i = options[i + 1], i + 2
        elif options[i] == "-e":
            key, _, value = options[i + 1].partition("=")
            env[key], i = value, i + 2
        else:
            name, i = options[i], i + 1
    assert scope == "user" and name == "astra-media", options
    if name in servers:
        sys.exit("MCP server astra-media already exists in user config")
    servers[name] = {"type": "stdio", "command": command[0], "args": command[1:], "env": env}
    save()
elif args[:2] == ["mcp", "list"]:
    print("Checking MCP server health…")
    for name, entry in servers.items():
        if entry.get("type") != "stdio":
            print(name + ": " + entry["url"] + " (HTTP) - ✔ Connected")
            continue
        line = name + ": " + " ".join([entry["command"]] + entry.get("args", []))
        if cwd != os.environ["HOME"]:
            print(line + " - - Not checked (folder not trusted; run `claude` here)")
        elif os.environ.get("STUB_MCP_FAIL") == "1" or not os.access(entry["command"], os.X_OK):
            print(line + " - ✗ Failed to connect")
        else:
            print(line + " - ✔ Connected")
else:
    sys.exit("stub claude: unexpected arguments " + " ".join(args))
PY
STUB
chmod 0755 "$scratch/bin/systemctl" "$scratch/bin/claude"
[ "$(command -v systemctl)" = "$scratch/bin/systemctl" ] || exit 1
[ "$(command -v claude)" = "$scratch/bin/claude" ] || exit 1

others=()
cleanup() {
  local status=$? pid
  "$scratch/bin/systemctl" --user stop claude-codex-proxy.service >/dev/null 2>&1 || true
  for pid in "${others[@]}"; do kill "$pid" 2>/dev/null || true; done
  if [ "$status" -eq 0 ] && [ "$failed" -eq 0 ]; then
    rm -rf -- "$scratch"
  else
    printf 'test-install: scratch kept at %s\n' "$scratch" >&2
  fi
}
trap cleanup EXIT

mkdir -p "$HOME/code/claude-codex-proxy" "$HOME/.config/systemd/user/default.target.wants" "$HOME/.claude/agents" \
  "$HOME/.claude/skills/astra-bridge/hooks" "$HOME/.claude/skills/astra-bridge/.claude-plugin"
old_binary="$HOME/code/claude-codex-proxy/claude-codex-proxy"
printf '#!/bin/sh\nexec sleep 600\n' >"$old_binary"
chmod 0755 "$old_binary"
cat >"$HOME/.config/systemd/user/claude-codex-proxy.service" <<'UNIT'
[Unit]
Description=Local Claude Code gateway to Codex

[Service]
ExecStart=%h/code/claude-codex-proxy/claude-codex-proxy
Restart=on-failure
UMask=0077

[Install]
WantedBy=default.target
UNIT
ln -s "$HOME/.config/systemd/user/claude-codex-proxy.service" "$HOME/.config/systemd/user/default.target.wants/claude-codex-proxy.service"
chmod 0700 "$HOME/.claude/skills/astra-bridge"
printf 'export const old = 18463\n' >"$HOME/.claude/skills/astra-bridge/hooks/register.js"
printf '{"modules":["./register.js"]}\n' >"$HOME/.claude/skills/astra-bridge/hooks/hooks.json"
printf '{"name":"astra-bridge","version":"1.0.0"}\n' >"$HOME/.claude/skills/astra-bridge/.claude-plugin/plugin.json"
printf -- '---\nname: astra-reviewer\nmodel: gpt-6.3-astra\n---\n\nOwner agent text.\n' >"$HOME/.claude/agents/astra-reviewer.md"
chmod 0600 "$HOME/.claude/agents/astra-reviewer.md"
cp -a "$HOME/.claude/agents" "$scratch/agents-before"
python3 -I - "$HOME" "$old_binary" <<'PY'
import json, os, sys
home, old_binary = sys.argv[1], sys.argv[2]
settings = {
    "cleanupPeriodDays": 99,
    "env": {
        "CLAUDE_CODE_EXPERIMENTAL_CODE_MODE": "1",
        "ANTHROPIC_BASE_URL": "http://127.0.0.1:18463",
        "CLAUDE_CODE_MAX_CONTEXT_TOKENS": "500000",
    },
    "permissions": {"allow": ["Bash(git status)"], "defaultMode": "auto"},
    "model": "opus",
    "modelPicker": {"options": [{"model": "claude-opus-5-5", "label": "Opus"}]},
    "language": "Türkçe",
    "effortLevel": "xhigh",
    "modelSettings": {"claude-opus-5-5": {"effortLevel": "medium"}},
    "autoCompactWindow": 600000,
    "promptSuggestionEnabled": False,
}
path = os.path.join(home, ".claude", "settings.json")
with open(path, "w", encoding="utf-8") as out:
    out.write(json.dumps(settings, indent=2, ensure_ascii=False) + "\n")
os.chmod(path, 0o600)
claude = {
    "numStartups": 3,
    "projects": {home: {"allowedTools": []}},
    "mcpServers": {
        "context7": {"type": "http", "url": "https://example.invalid/mcp"},
        "astra-media": {"type": "stdio", "command": old_binary, "args": ["mcp"], "env": {}},
    },
}
path = os.path.join(home, ".claude.json")
with open(path, "w", encoding="utf-8") as out:
    out.write(json.dumps(claude, indent=2) + "\n")
os.chmod(path, 0o644)
PY

snapshot() {
  python3 -I - "$HOME" <<'PY'
import hashlib, os, stat, sys
home = sys.argv[1]
skip = {os.path.join(home, ".local", "state")}
for root, dirs, files in os.walk(home):
    dirs[:] = sorted(d for d in dirs if os.path.join(root, d) not in skip and not os.path.islink(os.path.join(root, d)))
    names = sorted(files + [d for d in os.listdir(root) if os.path.islink(os.path.join(root, d)) and os.path.isdir(os.path.join(root, d))])
    for name in names:
        path = os.path.join(root, name)
        info = os.lstat(path)
        rel = os.path.relpath(path, home)
        if stat.S_ISLNK(info.st_mode):
            print(rel, "link", os.readlink(path))
        else:
            print(rel, oct(info.st_mode & 0o7777), hashlib.sha256(open(path, "rb").read()).hexdigest())
PY
}

clone="$scratch/repo"
git clone -q "$repo" "$clone"
cp -a "$repo/install/." "$clone/install/"
if [ -n "$(git -C "$clone" status --porcelain)" ]; then
  git -C "$clone" add -A install
  git -C "$clone" -c user.name=test -c user.email=test@example.invalid -c commit.gpgsign=false commit -qm "Use the install scripts under test"
fi
commit=$(git -C "$clone" rev-parse HEAD)
install_sh="$clone/install/install.sh"
before="$scratch/before.txt"
snapshot >"$before"
cp -a "$HOME/.claude/settings.json" "$scratch/settings-before.json"

same_as_before() { snapshot | cmp -s - "$before"; }
agents_untouched() { diff -r -- "$scratch/agents-before" "$HOME/.claude/agents" >/dev/null; }
log_has() { grep -qxF -- "$1" "$STUB_LOG"; }
latest_backup() {
  local dir newest=""
  for dir in "$HOME/.local/state/claude-codex-proxy/backups/"*; do newest=$dir; done
  printf '%s\n' "$newest"
}
settings_value() {
  python3 -I - "$HOME/.claude/settings.json" "$1" <<'PY'
import json, sys
value = json.load(open(sys.argv[1], encoding="utf-8"))
for key in sys.argv[2].split("/"):
    value = value.get(key, "<absent>") if isinstance(value, dict) else "<absent>"
print(json.dumps(value, ensure_ascii=False))
PY
}

echo "== dirty checkout"
touch "$clone/untracked-file"
if out=$("$install_sh" 2>&1); then bad "a dirty checkout is refused"; else ok "a dirty checkout is refused"; fi
check "the refusal names uncommitted changes" grep -q "uncommitted" <<<"$out"
check "a refused run changes nothing" same_as_before
rm -- "$clone/untracked-file"

echo "== dry run"
: >"$STUB_LOG"
if out=$("$install_sh" --dry-run 2>&1); then ok "dry run exits 0"; else bad "dry run exits 0"; printf '%s\n' "$out"; fi
check "dry run prints the commit" grep -qF "Installing commit $commit" <<<"$out"
check "dry run lists the settings changes" grep -qF "removed env.ANTHROPIC_BASE_URL" <<<"$out"
check "dry run shows the restore script" grep -qF "put_back astra-bridge" <<<"$out"
check "dry run writes nothing in HOME" same_as_before
check "dry run calls neither systemctl nor claude" test ! -s "$STUB_LOG"

echo "== install"
: >"$STUB_LOG"
if out=$("$install_sh" 2>&1); then ok "install exits 0"; else bad "install exits 0"; printf '%s\n' "$out"; fi
binary="$HOME/.local/lib/claude-codex-proxy/claude-codex-proxy"
check "the installed binary reports the commit" test "$("$binary" --version 2>/dev/null)" = "$commit"
check "the unit file is the repo's unit" cmp -s "$clone/install/claude-codex-proxy.service" "$HOME/.config/systemd/user/claude-codex-proxy.service"
check "the unit was reloaded and restarted" eval 'log_has "systemctl --user daemon-reload" && log_has "systemctl --user restart claude-codex-proxy.service"'
check "the socket is mode 600" test "$(stat -c %a "$socket" 2>/dev/null)" = 600
check "the installed plugin carries the commit" grep -qxF "const version = \"$commit\"" "$HOME/.claude/skills/astra-bridge/hooks/route.js"
check "the old plugin files are gone from the installed copy" test ! -e "$HOME/.claude/skills/astra-bridge/hooks/register.js"
check "the MCP entry was replaced with claude mcp" eval 'log_has "claude mcp remove astra-media -s user" && log_has "claude mcp add -s user astra-media -- $binary mcp"'
check "the install leaves ~/.claude/agents untouched" agents_untouched
check "settings: ANTHROPIC_BASE_URL removed" test "$(settings_value env/ANTHROPIC_BASE_URL)" = '"<absent>"'
check "settings: context tokens set" test "$(settings_value env/CLAUDE_CODE_MAX_CONTEXT_TOKENS)" = '"828400"'
check "settings: Code Mode untouched" test "$(settings_value env/CLAUDE_CODE_EXPERIMENTAL_CODE_MODE)" = '"1"'
check "settings: model untouched" test "$(settings_value model)" = '"opus"'
check "settings: effortLevel untouched" test "$(settings_value effortLevel)" = '"xhigh"'
check "settings: other modelSettings untouched" test "$(settings_value modelSettings/claude-opus-5-5/effortLevel)" = '"medium"'
check "settings: Astra effort added" test "$(settings_value modelSettings/gpt-6.3-astra/effortLevel)" = '"high"'
check "settings: existing autoCompactWindow kept" test "$(settings_value autoCompactWindow)" = 600000
check "settings: picker keeps other rows and adds Astra" test "$(settings_value modelPicker/options)" = '[{"model": "claude-opus-5-5", "label": "Opus"}, {"model": "gpt-6.3-astra", "label": "GPT-6.3 Astra"}]'
check "settings: key order, 2-space form and mode kept" python3 -I - "$scratch/settings-before.json" "$HOME/.claude/settings.json" <<'PY'
import json, os, sys
before, after = (open(p, encoding="utf-8").read() for p in sys.argv[1:3])
b, a = json.loads(before), json.loads(after)
ok = list(a) == list(b) and list(a["env"]) == ["CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "CLAUDE_CODE_MAX_CONTEXT_TOKENS"]
ok = ok and after == json.dumps(a, indent=2, ensure_ascii=False) + "\n" and "Türkçe" in after
ok = ok and os.stat(sys.argv[2]).st_mode & 0o777 == 0o600
sys.exit(0 if ok else 1)
PY
backup=$(latest_backup)
check "the backup holds a restore script" test -x "$backup/restore.sh"
check "the backup records the old ANTHROPIC_BASE_URL" python3 -I - "$backup/settings-changes.json" <<'PY'
import json, sys
undo = json.load(open(sys.argv[1], encoding="utf-8"))["undo"]
sys.exit(0 if {"op": "set", "path": ["env", "ANTHROPIC_BASE_URL"], "had": True, "before": "http://127.0.0.1:18463", "index": 1} in undo else 1)
PY
check "the old plugin was moved into the backup" test -f "$backup/replaced-astra-bridge/hooks/register.js"
check "the backup keeps a copy of ~/.claude.json" test -f "$backup/files/claude.json"

echo "== restore"
: >"$STUB_LOG"
if out=$(bash "$backup/restore.sh" 2>&1); then ok "restore.sh exits 0"; else bad "restore.sh exits 0"; printf '%s\n' "$out"; fi
check "every file is byte-identical to before the install" same_as_before
check "restore leaves ~/.claude/agents untouched" agents_untouched
check "restore re-added the old MCP entry with claude mcp" log_has "claude mcp add -s user astra-media -- $old_binary mcp"
check "restore restarted the unit" log_has "systemctl --user restart claude-codex-proxy.service"
check "restore copies neither claude.json nor settings.json back" bash -c '! grep -qE "^put_back (claude|settings)\.json" "$1"' _ "$backup/restore.sh"

session_writes() {
  python3 -I - "$HOME/.claude.json" "$HOME/.claude/settings.json" <<'PY'
import json, sys
claude, settings = sys.argv[1], sys.argv[2]
d = json.load(open(claude, encoding="utf-8"))
d["numStartups"] = 99
d["mcpServers"]["added-after-install"] = {"type": "http", "url": "https://example.invalid/new"}
d["projects"]["/tmp/trusted-after-install"] = {"hasTrustDialogAccepted": True}
open(claude, "w", encoding="utf-8").write(json.dumps(d, indent=2) + "\n")
s = json.load(open(settings, encoding="utf-8"))
s["permissions"]["allow"].append("Bash(added after install)")
s["model"] = "fable"
s["env"]["ADDED_AFTER_INSTALL"] = "1"
open(settings, "w", encoding="utf-8").write(json.dumps(s, indent=2, ensure_ascii=False) + "\n")
PY
}
claude_value() {
  python3 -I - "$HOME/.claude.json" "$1" <<'PY'
import json, sys
value = json.load(open(sys.argv[1], encoding="utf-8"))
for key in sys.argv[2].split("|"):
    value = value.get(key, "<absent>") if isinstance(value, dict) else "<absent>"
print(json.dumps(value, ensure_ascii=False))
PY
}

echo "== restore keeps what sessions wrote after the install"
sleep 1
"$install_sh" >/dev/null 2>&1 || bad "install before the session writes exits 0"
backup=$(latest_backup)
session_writes
if out=$(bash "$backup/restore.sh" 2>&1); then ok "restore.sh exits 0"; else bad "restore.sh exits 0"; printf '%s\n' "$out"; fi
check "claude.json: a counter written after the install survives" test "$(claude_value numStartups)" = 99
check "claude.json: a server added after the install survives" test "$(claude_value 'mcpServers|added-after-install|url')" = '"https://example.invalid/new"'
check "claude.json: a project trusted after the install survives" test "$(claude_value 'projects|/tmp/trusted-after-install|hasTrustDialogAccepted')" = true
check "claude.json: the old astra-media entry is back" test "$(claude_value 'mcpServers|astra-media|command')" = "\"$old_binary\""
check "settings: a model chosen after the install survives" test "$(settings_value model)" = '"fable"'
check "settings: a permission added after the install survives" test "$(settings_value permissions/allow)" = '["Bash(git status)", "Bash(added after install)"]'
check "settings: an env key added after the install survives" test "$(settings_value env/ADDED_AFTER_INSTALL)" = '"1"'
check "settings: ANTHROPIC_BASE_URL is back in its place" python3 -I - "$HOME/.claude/settings.json" <<'PY'
import json, sys
env = json.load(open(sys.argv[1], encoding="utf-8"))["env"]
sys.exit(0 if list(env)[:2] == ["CLAUDE_CODE_EXPERIMENTAL_CODE_MODE", "ANTHROPIC_BASE_URL"] and env["ANTHROPIC_BASE_URL"] == "http://127.0.0.1:18463" else 1)
PY
check "settings: context tokens are back to 500000" test "$(settings_value env/CLAUDE_CODE_MAX_CONTEXT_TOKENS)" = '"500000"'
check "settings: the Astra picker row is gone" test "$(settings_value modelPicker/options)" = '[{"model": "claude-opus-5-5", "label": "Opus"}]'
check "settings: the Astra model settings are gone" test "$(settings_value modelSettings)" = '{"claude-opus-5-5": {"effortLevel": "medium"}}'
check "settings: autoCompactWindow is still 600000" test "$(settings_value autoCompactWindow)" = 600000
cp -a "$scratch/settings-before.json" "$HOME/.claude/settings.json"
python3 -I - "$HOME/.claude.json" <<'PY'
import json, sys
d = json.load(open(sys.argv[1], encoding="utf-8"))
d["numStartups"] = 3
del d["mcpServers"]["added-after-install"], d["projects"]["/tmp/trusted-after-install"]
open(sys.argv[1], "w", encoding="utf-8").write(json.dumps(d, indent=2) + "\n")
PY
check "the scratch HOME is back to its first state" same_as_before

echo "== restore runs the systemd steps when claude mcp fails"
sleep 1
"$install_sh" >/dev/null 2>&1 || bad "install before the failing restore exits 0"
backup=$(latest_backup)
: >"$STUB_LOG"
mv "$scratch/bin/claude" "$scratch/claude.works"
printf '#!/bin/sh\nprintf "claude %%s\\n" "$*" >>"$STUB_LOG"\necho "claude: simulated failure" >&2\nexit 1\n' >"$scratch/bin/claude"
chmod 0755 "$scratch/bin/claude"
if out=$(bash "$backup/restore.sh" 2>&1); then bad "a failing claude mcp makes restore exit non-zero"; else ok "a failing claude mcp makes restore exit non-zero"; fi
check "the unit was reloaded and restarted" eval 'log_has "systemctl --user daemon-reload" && log_has "systemctl --user restart claude-codex-proxy.service"'
check "the old unit file is back" grep -qxF 'ExecStart=%h/code/claude-codex-proxy/claude-codex-proxy' "$HOME/.config/systemd/user/claude-codex-proxy.service"
check "the old plugin is back" test -f "$HOME/.claude/skills/astra-bridge/hooks/register.js"
old_runs() {
  local _
  for _ in $(seq 50); do
    [ "$(tr '\0' ' ' <"/proc/$(cat "$STUB_STATE/gateway.pid")/cmdline")" = "sleep 600 " ] && return 0
    sleep 0.1
  done
  return 1
}
check "the old binary runs" old_runs
check "the failure names the commands to run by hand" grep -qF "run by hand: claude mcp remove astra-media -s user ; claude mcp add -s user astra-media -- $old_binary mcp" <<<"$out"
mv "$scratch/claude.works" "$scratch/bin/claude"
claude mcp remove astra-media -s user
claude mcp add -s user astra-media -- "$old_binary" mcp
check "the scratch HOME is back to its first state" same_as_before

echo "== a symlinked settings.json"
sleep 1
mkdir -p "$scratch/dotfiles"
mv "$HOME/.claude/settings.json" "$scratch/dotfiles/settings.json"
ln -s "$scratch/dotfiles/settings.json" "$HOME/.claude/settings.json"
if out=$("$install_sh" 2>&1); then ok "install through a symlink exits 0"; else bad "install through a symlink exits 0"; printf '%s\n' "$out"; fi
check "settings.json is still a symlink after the install" test -L "$HOME/.claude/settings.json"
check "the link target has the Astra row" grep -qF '"model": "gpt-6.3-astra"' "$scratch/dotfiles/settings.json"
check "the link target keeps its mode" test "$(stat -c %a "$scratch/dotfiles/settings.json")" = 600
backup=$(latest_backup)
if out=$(bash "$backup/restore.sh" 2>&1); then ok "restore through a symlink exits 0"; else bad "restore through a symlink exits 0"; printf '%s\n' "$out"; fi
check "settings.json is still a symlink after the restore" test -L "$HOME/.claude/settings.json"
check "the link target is back to its first bytes" cmp -s "$scratch/settings-before.json" "$scratch/dotfiles/settings.json"
mv "$HOME/.claude/settings.json" "$scratch/settings-link"
mv "$scratch/dotfiles/settings.json" "$HOME/.claude/settings.json"
check "the scratch HOME is back to its first state" same_as_before

refused() {
  local label=$1 message=$2
  shift 2
  : >"$STUB_LOG"
  local backups_before
  backups_before=$(ls "$HOME/.local/state/claude-codex-proxy/backups" | wc -l)
  if out=$("$@" 2>&1); then bad "$label: install exits non-zero"; else ok "$label: install exits non-zero"; fi
  check "$label: the refusal says why" grep -qF -- "$message" <<<"$out"
  check "$label: no service step ran" bash -c '! grep -qE "systemctl --user (daemon-reload|restart|enable|disable|stop)|^claude " "$1"' _ "$STUB_LOG"
  check "$label: no backup was made" test "$(ls "$HOME/.local/state/claude-codex-proxy/backups" | wc -l)" = "$backups_before"
  check "$label: nothing in HOME changed" same_as_before
}

echo "== settings.json without the trailing newline"
sleep 1
printf '%s' "$(cat "$scratch/settings-before.json")" >"$HOME/.claude/settings.json"
snapshot >"$before"
refused "unformatted settings" "is not in 2-space JSON form" "$install_sh"
cp -a "$scratch/settings-before.json" "$HOME/.claude/settings.json"
snapshot >"$before"

echo "== ANTHROPIC_BASE_URL that is not the old gateway's"
python3 -I - "$HOME/.claude/settings.json" <<'PY'
import json, sys
s = json.load(open(sys.argv[1], encoding="utf-8"))
s["env"]["ANTHROPIC_BASE_URL"] = "https://proxy.example.invalid"
open(sys.argv[1], "w", encoding="utf-8").write(json.dumps(s, indent=2, ensure_ascii=False) + "\n")
PY
snapshot >"$before"
refused "another base URL" "is not the old gateway's" "$install_sh"
cp -a "$scratch/settings-before.json" "$HOME/.claude/settings.json"
snapshot >"$before"

echo "== the old gateway's URL with a trailing slash is removed"
python3 -I - "$HOME/.claude/settings.json" <<'PY'
import json, sys
s = json.load(open(sys.argv[1], encoding="utf-8"))
s["env"]["ANTHROPIC_BASE_URL"] = "http://127.0.0.1:18463/"
open(sys.argv[1], "w", encoding="utf-8").write(json.dumps(s, indent=2, ensure_ascii=False) + "\n")
PY
sleep 1
if out=$("$install_sh" 2>&1); then ok "install exits 0"; else bad "install exits 0"; printf '%s\n' "$out"; fi
check "settings: the slashed old URL was removed" test "$(settings_value env/ANTHROPIC_BASE_URL)" = '"<absent>"'
bash "$(latest_backup)/restore.sh" >/dev/null 2>&1 || bad "restore after the slashed URL exits 0"
check "settings: the slashed old URL is back" test "$(settings_value env/ANTHROPIC_BASE_URL)" = '"http://127.0.0.1:18463/"'
cp -a "$scratch/settings-before.json" "$HOME/.claude/settings.json"

echo "== another process serves the socket"
"$scratch/bin/systemctl" --user stop claude-codex-proxy.service
mkdir -p -m 0700 "$XDG_RUNTIME_DIR/claude-codex-proxy"
if [ -e "$socket" ]; then mv "$socket" "$scratch/stale.sock"; fi
python3 -I -c 'import os, socket, sys, time
s = socket.socket(socket.AF_UNIX)
s.bind(sys.argv[1])
s.listen()
time.sleep(600)' "$socket" &
others+=("$!")
for _ in $(seq 50); do [ -S "$socket" ] && break; sleep 0.1; done
snapshot >"$before"
refused "a foreign socket" "serves $socket" "$install_sh"
kill "${others[0]}"
wait "${others[0]}" 2>/dev/null || true
others=()
mv "$socket" "$scratch/foreign.sock"

echo "== a missing command"
mkdir "$scratch/minbin"
for tool in bash git go python3 mktemp dirname cat rm mkdir cp mv date chmod install seq sleep stat tr sed grep realpath setsid kill; do
  ln -s "$(command -v "$tool")" "$scratch/minbin/$tool"
done
ln -s "$scratch/bin/systemctl" "$scratch/minbin/systemctl"
ln -s "$scratch/bin/claude" "$scratch/minbin/claude"
snapshot >"$before"
refused "no curl" "curl is not on PATH" env PATH="$scratch/minbin" "$install_sh"

echo "== XDG_RUNTIME_DIR unset"
refused "no runtime dir" "XDG_RUNTIME_DIR" env -u XDG_RUNTIME_DIR "$install_sh"

echo "== failed verification rolls back"
sleep 1
"$scratch/bin/systemctl" --user restart claude-codex-proxy.service
snapshot >"$before"
if out=$(STUB_MCP_FAIL=1 "$install_sh" 2>&1); then bad "a failed verification exits non-zero"; else ok "a failed verification exits non-zero"; fi
check "the failure is reported" grep -qF "does not show astra-media connected" <<<"$out"
check "the rollback ran" grep -qF "Restored from" <<<"$out"
check "every file is byte-identical after the rollback" same_as_before

echo "== install twice"
sleep 1
if "$install_sh" >/dev/null 2>&1; then ok "first install exits 0"; else bad "first install exits 0"; fi
cp -a "$HOME/.claude/settings.json" "$scratch/settings-first.json"
sleep 1
if out=$("$install_sh" 2>&1); then ok "second install exits 0"; else bad "second install exits 0"; printf '%s\n' "$out"; fi
check "the second install leaves settings.json unchanged" cmp -s "$scratch/settings-first.json" "$HOME/.claude/settings.json"
check "the second install reports nothing to change" grep -qF "settings.json already holds the Astra settings" <<<"$out"

printf '%d passed, %d failed\n' "$passed" "$failed"
[ "$failed" -eq 0 ]
