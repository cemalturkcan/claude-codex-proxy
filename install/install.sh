#!/usr/bin/env bash
set -euo pipefail

dry=0
case "${1-}" in
  --dry-run) dry=1 ;;
  "") ;;
  *)
    echo "usage: install/install.sh [--dry-run]" >&2
    exit 2
    ;;
esac

name=claude-codex-proxy
repo=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
lib_dir="$HOME/.local/lib/$name"
binary="$lib_dir/$name"
old_binary="$HOME/code/$name/$name"
unit_dir="$HOME/.config/systemd/user"
unit="$unit_dir/$name.service"
wants_link="$unit_dir/default.target.wants/$name.service"
settings="$HOME/.claude/settings.json"
claude_json="$HOME/.claude.json"
plugin_dir="$HOME/.claude/skills/astra-bridge"
agent="$HOME/.claude/agents/astra.md"
socket_dir="${XDG_RUNTIME_DIR:?XDG_RUNTIME_DIR is not set}/$name"
socket="$socket_dir/gateway.sock"

say() { printf '%s\n' "$*"; }
fail() {
  printf 'install: %s\n' "$*" >&2
  exit 1
}

act() {
  printf '+'
  printf ' %q' "$@"
  printf '\n'
  if [ "$dry" = 0 ]; then
    "$@"
  fi
}

if [ "$(git -C "$repo" rev-parse --show-toplevel)" != "$repo" ]; then
  fail "$repo is not the top of a git checkout"
fi
if [ -n "$(git --no-optional-locks -C "$repo" status --porcelain --untracked-files=all)" ]; then
  fail "refusing to install: $repo has uncommitted or untracked changes"
fi
commit=$(git -C "$repo" rev-parse HEAD)
say "Installing commit $commit from $repo"
if [ "$dry" = 1 ]; then
  say "Dry run: nothing outside a temporary directory is written."
fi

tmp=$(mktemp -d)
rollback=0
backup=""

finish() {
  local status=$?
  if [ "$status" -ne 0 ] && [ "$rollback" = 1 ]; then
    printf 'install: failed, restoring from %s\n' "$backup" >&2
    bash "$backup/restore.sh" || printf 'install: restore.sh failed; the backup is in %s\n' "$backup" >&2
  fi
  rm -rf -- "$tmp"
  exit "$status"
}
trap finish EXIT

stamp_plugin() {
  cp -a "$repo/plugin" "$tmp/plugin"
  python3 -I - "$tmp/plugin/hooks/route.js" "$commit" <<'PY'
import sys
path, commit = sys.argv[1], sys.argv[2]
text = open(path, encoding="utf-8").read()
line = 'const version = "dev"\n'
if text.count(line) != 1:
    sys.exit("install: the plugin commit constant was not found exactly once in " + path)
open(path, "w", encoding="utf-8").write(text.replace(line, 'const version = "' + commit + '"\n'))
PY
}

plugin_commit() {
  python3 -I - "$1/hooks/route.js" <<'PY'
import re, sys
match = re.search(r'^const version = "([^"]*)"$', open(sys.argv[1], encoding="utf-8").read(), re.M)
print(match.group(1) if match else "")
PY
}

save() {
  local label=$1 target=$2
  if [ -e "$target" ] || [ -L "$target" ]; then
    cp -a "$target" "$backup/files/$label"
    say "  saved $target"
  else
    say "  absent $target"
  fi
}

save_mcp_entry() {
  python3 -I - "$claude_json" "$backup/mcp-astra-media.json" <<'PY'
import json, os, sys
source, target = sys.argv[1], sys.argv[2]
if not os.path.exists(source):
    sys.exit(0)
servers = json.load(open(source, encoding="utf-8")).get("mcpServers") or {}
if "astra-media" in servers:
    fd = os.open(target, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as out:
        json.dump(servers["astra-media"], out, indent=2)
        out.write("\n")
PY
}

user_mcp_has_entry() {
  python3 -I - "$claude_json" <<'PY'
import json, os, sys
path = sys.argv[1]
servers = json.load(open(path, encoding="utf-8")).get("mcpServers") or {} if os.path.exists(path) else {}
sys.exit(0 if "astra-media" in servers else 1)
PY
}

edit_settings() {
  python3 -I - "$1" "$2" <<'PY'
import json, os, sys, tempfile
path, backup = sys.argv[1], sys.argv[2]
if os.path.exists(path):
    raw = open(path, encoding="utf-8").read()
    data = json.loads(raw)
    if not isinstance(data, dict):
        sys.exit("install: settings.json is not a JSON object")
    ascii_only = None
    for flag in (False, True):
        if json.dumps(data, indent=2, ensure_ascii=flag) + "\n" == raw:
            ascii_only = flag
            break
    if ascii_only is None:
        sys.exit("install: settings.json is not in 2-space JSON form; edit it by hand or reformat it first")
else:
    raw, data, ascii_only = None, {}, False

changes = []

def section(parent, key, where):
    value = parent.get(key)
    if value is None:
        value = parent[key] = {}
    if not isinstance(value, dict):
        sys.exit("install: settings.json " + where + " is not an object")
    return value

env = section(data, "env", "env")
if "ANTHROPIC_BASE_URL" in env:
    fd = os.open(os.path.join(backup, "anthropic-base-url"), os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
    with os.fdopen(fd, "w", encoding="utf-8") as out:
        out.write(str(env.pop("ANTHROPIC_BASE_URL")) + "\n")
    changes.append("removed env.ANTHROPIC_BASE_URL (old value saved in the backup)")
if env.get("CLAUDE_CODE_MAX_CONTEXT_TOKENS") != "828400":
    env["CLAUDE_CODE_MAX_CONTEXT_TOKENS"] = "828400"
    changes.append("set env.CLAUDE_CODE_MAX_CONTEXT_TOKENS to 828400")

picker = section(data, "modelPicker", "modelPicker")
options = picker.get("options")
if options is None:
    options = picker["options"] = []
if not isinstance(options, list):
    sys.exit("install: settings.json modelPicker.options is not a list")
if not any(isinstance(row, dict) and row.get("model") == "gpt-6.3-astra" for row in options):
    options.append({"model": "gpt-6.3-astra", "label": "GPT-6.3 Astra"})
    changes.append("added the gpt-6.3-astra modelPicker row")

astra = section(section(data, "modelSettings", "modelSettings"), "gpt-6.3-astra", "modelSettings.gpt-6.3-astra")
if "effortLevel" not in astra:
    astra["effortLevel"] = "high"
    changes.append("set modelSettings.gpt-6.3-astra.effortLevel to high")

if "autoCompactWindow" not in data:
    data["autoCompactWindow"] = 750000
    changes.append("set autoCompactWindow to 750000")

if data.get("promptSuggestionEnabled") is not False:
    print("  note: promptSuggestionEnabled is not false; each suggestion on Astra is a full Astra request")

text = json.dumps(data, indent=2, ensure_ascii=ascii_only) + "\n"
if text == raw:
    print("  settings.json already holds the Astra settings")
    sys.exit(0)
directory = os.path.dirname(path)
os.makedirs(directory, exist_ok=True)
mode = os.stat(path).st_mode & 0o7777 if raw is not None else 0o600
fd, temp = tempfile.mkstemp(dir=directory, prefix=".settings.json.")
with os.fdopen(fd, "w", encoding="utf-8") as out:
    out.write(text)
os.chmod(temp, mode)
os.replace(temp, path)
for change in changes:
    print("  " + change)
PY
}

write_restore() {
  local restore="$backup/restore.sh" enable_undo=$1
  {
    printf '#!/usr/bin/env bash\nset -euo pipefail\n\n'
    printf 'backup=%q\n' "$backup"
    printf 'claude_json=%q\n' "$claude_json"
    printf 'unit=%q\n' "$unit"
    printf 'enabled_by_install=%q\n' "$enable_undo"
    cat <<'BODY'
undo="$backup/undone/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$undo"

put_back() {
  local saved="$backup/files/$1" target=$2
  if [ -e "$target" ] || [ -L "$target" ]; then
    mv "$target" "$undo/$1"
  fi
  if [ -e "$saved" ] || [ -L "$saved" ]; then
    mkdir -p "$(dirname "$target")"
    cp -a "$saved" "$target"
  fi
}

BODY
    local label target
    for label in "${!targets[@]}"; do
      target=${targets[$label]}
      printf 'put_back %q %q\n' "$label" "$target"
    done
    cat <<'BODY'

if python3 -I - "$claude_json" <<'PY'
import json, os, sys
path = sys.argv[1]
servers = json.load(open(path, encoding="utf-8")).get("mcpServers") or {} if os.path.exists(path) else {}
sys.exit(0 if "astra-media" in servers else 1)
PY
then
  claude mcp remove astra-media -s user
fi
if [ -f "$backup/mcp-astra-media.json" ]; then
  mapfile -t add < <(python3 -I - "$backup/mcp-astra-media.json" <<'PY'
import json, sys
entry = json.load(open(sys.argv[1], encoding="utf-8"))
if entry.get("type", "stdio") != "stdio":
    sys.exit("restore: the saved astra-media entry is not stdio; restore it from files/claude.json by hand")
argv = []
for key, value in (entry.get("env") or {}).items():
    argv += ["-e", key + "=" + str(value)]
argv += ["--", entry["command"]] + [str(arg) for arg in entry.get("args") or []]
if any("\n" in arg for arg in argv):
    sys.exit("restore: the saved astra-media entry has a newline; restore it from files/claude.json by hand")
print("\n".join(argv))
PY
  )
  claude mcp add -s user astra-media "${add[@]}"
fi

systemctl --user daemon-reload
if [ "$enabled_by_install" = 1 ]; then
  systemctl --user disable claude-codex-proxy.service
fi
if [ -e "$unit" ]; then
  systemctl --user restart claude-codex-proxy.service
else
  systemctl --user stop claude-codex-proxy.service || true
fi
printf 'Restored from %s; replaced files are in %s\n' "$backup" "$undo"
BODY
  } >"$restore"
  chmod 0700 "$restore"
}

say "Building the gateway"
if [ "$dry" = 1 ]; then
  printf '+ (cd %q && go build -trimpath -ldflags %q -o %q .)\n' "$repo" "-X main.version=$commit" "$tmp/$name"
else
  (cd "$repo" && go build -trimpath -ldflags "-X main.version=$commit" -o "$tmp/$name" .)
  [ "$("$tmp/$name" --version)" = "$commit" ] || fail "the built binary does not report $commit"
fi

say "Stamping the plugin"
stamp_plugin
[ "$(plugin_commit "$tmp/plugin")" = "$commit" ] || fail "the plugin copy does not carry $commit"

if [ "$dry" = 1 ]; then
  backup="$tmp/backup"
  mkdir -m 0700 "$backup"
else
  backups="$HOME/.local/state/$name/backups"
  mkdir -p -m 0700 "$backups"
  backup="$backups/$(date +%Y%m%d-%H%M%S)-direct"
  mkdir -m 0700 "$backup" || fail "$backup already exists; run the install again in a second"
fi
mkdir -m 0700 "$backup/files"
say "Backing up to $backup"

declare -A targets=(
  [old-binary]="$old_binary"
  [binary]="$binary"
  [unit]="$unit"
  [settings.json]="$settings"
  [claude.json]="$claude_json"
  [astra-bridge]="$plugin_dir"
  [astra.md]="$agent"
)
for label in "${!targets[@]}"; do
  save "$label" "${targets[$label]}"
done
save_mcp_entry
enable_undo=0
if [ ! -e "$wants_link" ]; then
  enable_undo=1
fi
write_restore "$enable_undo"
say "  wrote $backup/restore.sh"

if [ "$dry" = 1 ]; then
  say "Settings changes that would be made:"
  cp -a "$backup/files/settings.json" "$tmp/settings.json" 2>/dev/null || true
  edit_settings "$tmp/settings.json" "$backup"
  say "Restore script that would be kept in the backup:"
  cat "$backup/restore.sh"
fi

rollback=$((1 - dry))

say "Installing the gateway"
act mkdir -p -m 0700 "$lib_dir"
act install -m 0755 "$tmp/$name" "$binary.new"
act mv -f "$binary.new" "$binary"
act mkdir -p "$unit_dir"
act install -m 0644 "$repo/install/$name.service" "$unit"
act systemctl --user daemon-reload
if [ "$enable_undo" = 1 ]; then
  act systemctl --user enable "$name.service"
fi
act systemctl --user restart "$name.service"

say "Installing the plugin"
act mkdir -p "$(dirname "$plugin_dir")"
if [ -e "$plugin_dir" ] || [ -L "$plugin_dir" ]; then
  act mv "$plugin_dir" "$backup/replaced-astra-bridge"
fi
act cp -a "$tmp/plugin" "$plugin_dir"

say "Registering the astra-media MCP server"
if user_mcp_has_entry; then
  act claude mcp remove astra-media -s user
fi
act claude mcp add -s user astra-media -- "$binary" mcp

say "Installing the astra agent"
act mkdir -p "$(dirname "$agent")"
act install -m 0600 "$repo/install/astra.md" "$agent"

say "Editing settings.json"
if [ "$dry" = 1 ]; then
  say "+ edit $settings (changes listed above)"
else
  edit_settings "$settings" "$backup"
fi

say "Verifying"
if [ "$dry" = 1 ]; then
  say "+ systemctl --user is-active --quiet $name.service"
  say "+ check $socket is a socket with mode 600 in a 700 directory"
  say "+ curl --unix-socket $socket http://astra.local/v1/messages/count_tokens: 200 and x-astra-version $commit"
  say "+ check $plugin_dir/hooks/route.js carries $commit"
  say "+ cd $HOME && claude mcp list: astra-media connected"
  say "Dry run done."
  exit 0
fi

for _ in $(seq 50); do
  [ -S "$socket" ] && break
  sleep 0.2
done
systemctl --user is-active --quiet "$name.service" || fail "$name.service is not active"
[ -S "$socket" ] || fail "$socket was not created"
[ "$(stat -c %a "$socket")" = 600 ] || fail "$socket is not mode 600"
[ "$(stat -c %a "$socket_dir")" = 700 ] || fail "$socket_dir is not mode 700"
[ "$("$binary" --version)" = "$commit" ] || fail "$binary does not report $commit"

status=$(curl -sS --max-time 10 --unix-socket "$socket" -o "$tmp/count.json" -D "$tmp/count.headers" -w '%{http_code}' \
  -H 'content-type: application/json' \
  --data '{"model":"gpt-6.3-astra","messages":[{"role":"user","content":"ping"}]}' \
  http://astra.local/v1/messages/count_tokens) || fail "count_tokens over $socket failed"
[ "$status" = 200 ] || fail "count_tokens answered HTTP $status"
served=$(tr -d '\r' <"$tmp/count.headers" | sed -n 's/^[Xx]-[Aa]stra-[Vv]ersion: //p')
[ "$served" = "$commit" ] || fail "the gateway reports version '$served', expected $commit"

[ "$(plugin_commit "$plugin_dir")" = "$commit" ] || fail "the installed plugin does not carry $commit"

mcp_line=$(cd "$HOME" && claude mcp list 2>&1 | grep '^astra-media: ' || true)
case "$mcp_line" in
  "astra-media: $binary mcp "*Connected*) ;;
  *) fail "claude mcp list does not show astra-media connected to $binary: $mcp_line" ;;
esac

rollback=0
say "Installed $commit."
say "Backup and rollback script: $backup/restore.sh"
say "Restart open Claude Code sessions; they keep the previous plugin until then."
