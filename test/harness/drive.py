import json, subprocess, sys, uuid

claude, cwd, *args = sys.argv[1:]
prompts = args[args.index("--") + 1:]
args = args[:args.index("--")]
child = subprocess.Popen([claude, "-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose", *args],
                         stdin=subprocess.PIPE, stdout=subprocess.PIPE, stderr=subprocess.DEVNULL, text=True, cwd=cwd)


def send(message):
    print(json.dumps(message), file=child.stdin, flush=True)


def until(match):
    for line in child.stdout:
        try:
            message = json.loads(line)
        except ValueError:
            continue
        if match(message):
            return message


try:
    request = str(uuid.uuid4())
    send({"type": "control_request", "request_id": request, "request": {"subtype": "initialize"}})
    until(lambda m: m.get("type") == "control_response" and m["response"]["request_id"] == request)
    for prompt in prompts:
        send({"type": "user", "message": {"role": "user", "content": prompt}, "parent_tool_use_id": None, "session_id": ""})
        result = until(lambda m: m.get("type") == "result")
        print(json.dumps({"prompt": prompt, "is_error": result.get("is_error"), "result": result.get("result")}), flush=True)
finally:
    child.stdin.close()
    try:
        child.wait(timeout=20)
    except subprocess.TimeoutExpired:
        child.kill()
