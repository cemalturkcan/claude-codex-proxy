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

say() { printf '%s\n' "$*"; }
fail() {
  printf 'install: %s\n' "$*" >&2
  exit 1
}

for command in git go python3 curl claude systemctl; do
  command -v "$command" >/dev/null || fail "$command is not on PATH"
done
if [ -z "${XDG_RUNTIME_DIR-}" ] || [ ! -d "$XDG_RUNTIME_DIR" ]; then
  fail "XDG_RUNTIME_DIR does not name the user manager's runtime directory"
fi
socket_dir="$XDG_RUNTIME_DIR/$name"
socket="$socket_dir/gateway.sock"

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

socket_owners() {
  python3 -I - "$socket" <<'PY'
import os, sys
path = sys.argv[1]
names = set()
with open("/proc/net/unix", encoding="utf-8") as table:
    next(table)
    for line in table:
        fields = line.split()
        if len(fields) >= 8 and fields[7] == path:
            names.add("socket:[" + fields[6] + "]")
owners = set()
for pid in filter(str.isdigit, os.listdir("/proc")):
    try:
        fds = os.listdir("/proc/" + pid + "/fd")
    except OSError:
        continue
    for fd in fds:
        try:
            if os.readlink("/proc/" + pid + "/fd/" + fd) in names:
                owners.add(pid)
        except OSError:
            pass
print(" ".join(sorted(owners)))
PY
}

check_socket() {
  [ -S "$socket" ] || return 0
  local owners main pid
  read -r -a owners <<<"$(socket_owners)"
  [ "${#owners[@]}" -gt 0 ] || return 0
  main=$(systemctl --user show -p MainPID --value "$name.service")
  for pid in "${owners[@]}"; do
    [ "$pid" = "$main" ] || fail "another gateway process (pid $pid) serves $socket; stop it first"
  done
}

edit_settings() {
  python3 -I - "$1" "$2" "$3" <<'PY'
import json, os, sys, tempfile
source, output, record = os.path.realpath(sys.argv[1]), os.path.realpath(sys.argv[2]), sys.argv[3]
old_gateway = ("http://127.0.0.1:18463", "http://127.0.0.1:18463/")
if os.path.exists(source):
    raw = open(source, encoding="utf-8").read()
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

changes, undo = [], []

def previous(parent, key, path):
    had = key in parent
    return {"path": path, "had": had, "before": parent.get(key), "index": list(parent).index(key) if had else len(parent)}

def section(parent, key, path, empty):
    value = parent.get(key)
    if value is None:
        undo.append({"op": "section", **previous(parent, key, path)})
        value = parent[key] = empty
    if not isinstance(value, type(empty)):
        sys.exit("install: settings.json " + ".".join(path) + " is not " + ("a list" if isinstance(empty, list) else "an object"))
    return value

def put(parent, key, value, path):
    undo.append({"op": "set", **previous(parent, key, path)})
    parent[key] = value
    changes.append("set " + ".".join(path) + " to " + str(value))

env = section(data, "env", ["env"], {})
if "ANTHROPIC_BASE_URL" in env:
    if env["ANTHROPIC_BASE_URL"] not in old_gateway:
        sys.exit("install: settings.json env.ANTHROPIC_BASE_URL is not the old gateway's http://127.0.0.1:18463; remove or change it by hand first")
    undo.append({"op": "set", **previous(env, "ANTHROPIC_BASE_URL", ["env", "ANTHROPIC_BASE_URL"])})
    del env["ANTHROPIC_BASE_URL"]
    changes.append("removed env.ANTHROPIC_BASE_URL (restore puts it back)")
if env.get("CLAUDE_CODE_MAX_CONTEXT_TOKENS") != "828400":
    put(env, "CLAUDE_CODE_MAX_CONTEXT_TOKENS", "828400", ["env", "CLAUDE_CODE_MAX_CONTEXT_TOKENS"])

picker = section(data, "modelPicker", ["modelPicker"], {})
options = section(picker, "options", ["modelPicker", "options"], [])
if not any(isinstance(row, dict) and row.get("model") == "gpt-6.3-astra" for row in options):
    row = {"model": "gpt-6.3-astra", "label": "GPT-6.3 Astra"}
    options.append(row)
    undo.append({"op": "row", "path": ["modelPicker", "options"], "row": dict(row)})
    changes.append("added the gpt-6.3-astra modelPicker row")

model_settings = section(data, "modelSettings", ["modelSettings"], {})
astra = section(model_settings, "gpt-6.3-astra", ["modelSettings", "gpt-6.3-astra"], {})
if "effortLevel" not in astra:
    put(astra, "effortLevel", "high", ["modelSettings", "gpt-6.3-astra", "effortLevel"])

if "autoCompactWindow" not in data:
    put(data, "autoCompactWindow", 750000, ["autoCompactWindow"])

if data.get("promptSuggestionEnabled") is not False:
    print("  note: promptSuggestionEnabled is not false; each suggestion on Astra is a full Astra request")

text = json.dumps(data, indent=2, ensure_ascii=ascii_only) + "\n"
if text == raw:
    print("  settings.json already holds the Astra settings")
    sys.exit(0)
fd = os.open(record, os.O_WRONLY | os.O_CREAT | os.O_EXCL, 0o600)
with os.fdopen(fd, "w", encoding="utf-8") as out:
    json.dump({"created": raw is None, "undo": undo}, out, indent=2, ensure_ascii=False)
    out.write("\n")
directory = os.path.dirname(output)
os.makedirs(directory, exist_ok=True)
mode = os.stat(source).st_mode & 0o7777 if raw is not None else 0o600
fd, temp = tempfile.mkstemp(dir=directory, prefix=".settings.json.")
with os.fdopen(fd, "w", encoding="utf-8") as out:
    out.write(text)
os.chmod(temp, mode)
os.replace(temp, output)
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
    printf 'settings=%q\n' "$settings"
    printf 'unit=%q\n' "$unit"
    printf 'enabled_by_install=%q\n' "$enable_undo"
    cat <<'BODY'
undo="$backup/undone/$(date +%Y%m%d-%H%M%S)"
mkdir -p "$undo"
failures=()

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
    local label
    for label in old-binary binary unit astra-bridge astra.md; do
      printf 'put_back %q %q\n' "$label" "${targets[$label]}"
    done
    cat <<'BODY'

systemctl --user daemon-reload
if [ "$enabled_by_install" = 1 ]; then
  systemctl --user disable claude-codex-proxy.service
fi
if [ -e "$unit" ]; then
  systemctl --user restart claude-codex-proxy.service
else
  systemctl --user stop claude-codex-proxy.service || true
fi

if [ -f "$backup/settings-changes.json" ] && ! python3 -I - "$settings" "$backup/settings-changes.json" "$undo" <<'PY'
import json, os, sys, tempfile
path, record, undo = os.path.realpath(sys.argv[1]), sys.argv[2], sys.argv[3]
if not os.path.exists(path):
    sys.exit(0)
raw = open(path, encoding="utf-8").read()
data = json.loads(raw)
ascii_only = next((flag for flag in (False, True) if json.dumps(data, indent=2, ensure_ascii=flag) + "\n" == raw), None)
if not isinstance(data, dict) or ascii_only is None:
    sys.exit("restore: settings.json is not a 2-space JSON object")
changes = json.load(open(record, encoding="utf-8"))

def parent_of(path, create):
    node = data
    for key in path[:-1]:
        if not isinstance(node.get(key), dict):
            if not create:
                return None
            node[key] = {}
        node = node[key]
    return node

def put_previous(change):
    key = change["path"][-1]
    parent = parent_of(change["path"], change["had"])
    if parent is None:
        return
    if not change["had"]:
        parent.pop(key, None)
    elif key in parent:
        parent[key] = change["before"]
    else:
        items = list(parent.items())
        items.insert(min(change["index"], len(items)), (key, change["before"]))
        parent.clear()
        parent.update(items)

for change in reversed(changes["undo"]):
    if change["op"] == "set":
        put_previous(change)
    elif change["op"] == "section":
        parent = parent_of(change["path"], False)
        if parent is not None and parent.get(change["path"][-1]) in ({}, []):
            put_previous(change)
    elif change["op"] == "row":
        rows = (parent_of(change["path"], False) or {}).get(change["path"][-1])
        if isinstance(rows, list) and change["row"] in rows:
            rows.remove(change["row"])
if changes["created"] and data == {}:
    os.replace(path, os.path.join(undo, "settings.json"))
    sys.exit(0)
text = json.dumps(data, indent=2, ensure_ascii=ascii_only) + "\n"
if text != raw:
    mode = os.stat(path).st_mode & 0o7777
    fd, temp = tempfile.mkstemp(dir=os.path.dirname(path), prefix=".settings.json.")
    with os.fdopen(fd, "w", encoding="utf-8") as out:
        out.write(text)
    os.chmod(temp, mode)
    os.replace(temp, path)
PY
then
  failures+=("settings.json was not changed back; undo the changes listed in $backup/settings-changes.json by hand")
fi

has_entry() {
  python3 -I - "$claude_json" <<'PY'
import json, os, sys
path = sys.argv[1]
servers = json.load(open(path, encoding="utf-8")).get("mcpServers") or {} if os.path.exists(path) else {}
sys.exit(0 if "astra-media" in servers else 1)
PY
}

remove=(claude mcp remove astra-media -s user)
add=()
if [ -f "$backup/mcp-astra-media.json" ]; then
  if argv=$(python3 -I - "$backup/mcp-astra-media.json" <<'PY'
import json, sys
entry = json.load(open(sys.argv[1], encoding="utf-8"))
if entry.get("type", "stdio") != "stdio":
    sys.exit("restore: the saved astra-media entry is not stdio")
argv = []
for key, value in (entry.get("env") or {}).items():
    argv += ["-e", key + "=" + str(value)]
argv += ["--", entry["command"]] + [str(arg) for arg in entry.get("args") or []]
if any("\n" in arg for arg in argv):
    sys.exit("restore: the saved astra-media entry has a newline")
print("\n".join(argv))
PY
  ); then
    mapfile -t saved <<<"$argv"
    add=(claude mcp add -s user astra-media "${saved[@]}")
  else
    failures+=("put the astra-media entry from $backup/mcp-astra-media.json back by hand")
  fi
fi
mcp_failed=0
if has_entry && ! "${remove[@]}"; then
  mcp_failed=1
elif [ "${#add[@]}" -gt 0 ] && ! "${add[@]}"; then
  mcp_failed=1
fi
if [ "$mcp_failed" = 1 ]; then
  manual=$(printf '%q ' "${remove[@]}")
  if [ "${#add[@]}" -gt 0 ]; then
    manual="$manual; $(printf '%q ' "${add[@]}")"
  fi
  failures+=("claude mcp failed; run by hand: $manual")
fi

if [ "${#failures[@]}" -gt 0 ]; then
  printf 'restore: %s\n' "${failures[@]}" >&2
  printf 'Restored the gateway and plugin from %s, with the problems above; replaced files are in %s\n' "$backup" "$undo" >&2
  exit 1
fi
printf 'Restored from %s; replaced files are in %s\n' "$backup" "$undo"
BODY
  } >"$restore"
  chmod 0700 "$restore"
}

say "Checking settings.json and the socket"
settings_check=$(edit_settings "$settings" "$tmp/settings.json" "$tmp/settings-changes.json")
check_socket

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
  [settings.json]="$(realpath -m -- "$settings")"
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
  printf '%s\n' "$settings_check"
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
  edit_settings "$settings" "$settings" "$backup/settings-changes.json"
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
