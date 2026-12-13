#!/usr/bin/env bash
set -euo pipefail

here=$(cd "$(dirname "$0")" && pwd)
plugin=$(cd "$here/../plugin" && pwd)
claude=${CLAUDE_BIN:-$(command -v claude)}
work=$(mktemp -d "${TMPDIR:-/tmp}/astra-smoke.XXXXXX")
mkdir -p "$work/config" "$work/home" "$work/project"

python3 -I "$here/harness/fake.py" "$work" "$work/gw.sock" >"$work/port" &
fake=$!
trap 'kill "$fake" 2>/dev/null || true' EXIT
for _ in $(seq 50); do
  [ -s "$work/port" ] && break
  sleep 0.1
done
port=$(cat "$work/port")

echo "engine: $("$claude" --version)"
echo "work: $work"

drive() {
  local name=$1 model=$2
  shift 2
  mkdir -p "$work/$name"
  env -i PATH="$PATH" HOME="$work/home" LANG=C.UTF-8 \
    CLAUDE_CONFIG_DIR="$work/$name" \
    ANTHROPIC_API_KEY=sk-ant-smoke-dummy \
    ANTHROPIC_BASE_URL="http://127.0.0.1:$port" \
    ASTRA_GATEWAY_SOCKET="$work/gw.sock" \
    DISABLE_AUTOUPDATER=1 DISABLE_TELEMETRY=1 CLAUDE_CODE_DISABLE_NONESSENTIAL_TRAFFIC=1 \
    timeout 240 python3 -I "$here/harness/drive.py" "$claude" "$work/project" \
    --model "$model" --setting-sources "" --strict-mcp-config --settings "$here/harness/settings.json" \
    --plugin-dir "$plugin" --no-session-persistence --tools Read --allowedTools mcp__astra-bridge__advisor \
    --debug-file "$work/$name.log" -- "$@" >"$work/$name.jsonl"
}

drive astra gpt-6.3-astra "MODE=carrier first" "MODE=limit second"
drive advisor claude-opus-5-5 "MODE=advisor third"

python3 -I - "$work" <<'PY'
import json, re, sys

work = sys.argv[1]


def raw(name):
    try:
        return open(f"{work}/{name}", "rb").read()
    except FileNotFoundError:
        return b""


def rows(name):
    return [json.loads(line) for line in raw(name).splitlines()]


debug = (raw("astra.log") + raw("advisor.log")).decode("utf-8", "replace").splitlines()
requests = rows("requests.jsonl")
results = rows("astra.jsonl")
advice = rows("advisor.jsonl")
gateway_bodies = raw("gateway-bodies.txt").splitlines()
anthropic = raw("anthropic-bodies.txt")
gateway = [r for r in requests if r["server"] == "gateway" and r["path"].startswith("/v1/messages") and "count_tokens" not in r["path"]]
limit = next((i for i, r in enumerate(requests) if r["server"] == "gateway" and r.get("did") == "limit"), None)
checks = [
    ("the hooks module loaded", any(re.search(r"hooks module astra-bridge@\S+ loaded", line) for line in debug)),
    ("no load failure for the module", not any("astra-bridge" in line and re.search(r"failed to load|did not load", line) for line in debug)),
    ("no failed astra-bridge hook", not any("astra-bridge" in line and "hook failed" in line for line in debug)),
    ("the gateway received the Astra request with cache and loop keys", any(
        r["model"] == "gpt-6.3-astra" and r["headers"].get("x-astra-cache-key") and r["headers"].get("x-astra-loop-key") for r in gateway)),
    ("the first turn was answered by the gateway", len(results) > 0 and results[0]["result"] == "ASTRA-CARRIER" and not results[0]["is_error"]),
    ("Anthropic received no body naming gpt-6.3-astra outside the engine's model sentence", b"gpt-6.3-astra" not in anthropic.replace(b"You are powered by the model gpt-6.3-astra.", b"")),
    ("Anthropic received no body carrying astra1.", b"astra1." not in anthropic),
    ("the gateway answered the second turn with the usage limit", limit is not None),
    ("the limited step was sent to Opus", limit is not None and any(
        r["server"] == "anthropic" and r["model"] == "claude-opus-5-5" and r["mode"] == "limit" for r in requests[limit + 1:])),
    ("the second turn ended with the Opus answer", len(results) > 1 and results[1]["result"] == "ANTHROPIC-ANSWER limit" and not results[1]["is_error"]),
    ("the limited step's history carried a carrier to the gateway", limit is not None and b"astra1." in gateway_bodies[limit]),
    ("the Astra advisor reached the gateway through curl", any(
        r["server"] == "gateway" and r["mode"] == "advisor" and r["agent"].startswith("curl/") and r["headers"].get("x-astra-cache-key", "").endswith("/advisor") for r in requests)),
    ("the advisor result reached the main model", len(advice) > 0 and "GATEWAY-ANSWER advisor" in (advice[0]["result"] or "")),
]
for name, ok in checks:
    print(("ok   " if ok else "FAIL ") + name)
print("requests:", ", ".join(f"{r['server']}:{r['model']}:{r['mode']}:{r.get('did')}" for r in requests))
sys.exit(0 if all(ok for _, ok in checks) else 1)
PY
