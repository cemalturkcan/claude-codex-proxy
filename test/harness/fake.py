import gzip, json, os, re, socket, sys, threading, time
from http.server import BaseHTTPRequestHandler, ThreadingHTTPServer

out, sock = sys.argv[1], sys.argv[2]
lock = threading.Lock()
usage = {"input_tokens": 1200, "output_tokens": 9, "cache_read_input_tokens": 0, "cache_creation_input_tokens": 0}
limit = "Astra usage limit reached until 2030-01-01T00:00:00Z."


def record(entry, raw):
    with lock:
        with open(os.path.join(out, "requests.jsonl"), "a") as f:
            f.write(json.dumps(entry) + "\n")
        with open(os.path.join(out, entry["server"] + "-bodies.txt"), "ab") as f:
            f.write(raw + b"\n")


def events(model, blocks):
    stream = [{"type": "message_start", "message": {"id": f"msg_fake_{time.time_ns()}", "type": "message", "role": "assistant", "model": model, "content": [], "stop_reason": None, "stop_sequence": None, "usage": dict(usage)}}]
    for i, block in enumerate(blocks):
        if block["type"] == "thinking":
            stream += [
                {"type": "content_block_start", "index": i, "content_block": {"type": "thinking", "thinking": "", "signature": ""}},
                {"type": "content_block_delta", "index": i, "delta": {"type": "thinking_delta", "thinking": block["thinking"]}},
                {"type": "content_block_delta", "index": i, "delta": {"type": "signature_delta", "signature": block["signature"]}},
            ]
        else:
            stream += [
                {"type": "content_block_start", "index": i, "content_block": {"type": "text", "text": ""}},
                {"type": "content_block_delta", "index": i, "delta": {"type": "text_delta", "text": block["text"]}},
            ]
        stream.append({"type": "content_block_stop", "index": i})
    return stream + [{"type": "message_delta", "delta": {"stop_reason": "end_turn", "stop_sequence": None}, "usage": dict(usage)}, {"type": "message_stop"}]


def handler(server):
    class Handler(BaseHTTPRequestHandler):
        protocol_version = "HTTP/1.1"

        def log_message(self, *args):
            pass

        def identity(self):
            if server == "gateway":
                self.send_header("x-astra-account", "account")
                self.send_header("x-astra-version", "dev")

        def json(self, status, value, headers=()):
            body = json.dumps(value).encode()
            self.send_response(status)
            self.send_header("content-type", "application/json")
            self.send_header("content-length", str(len(body)))
            self.identity()
            for name, header in headers:
                self.send_header(name, header)
            self.end_headers()
            self.wfile.write(body)

        def answer(self, model, stream, blocks):
            if not stream:
                return self.json(200, {"id": f"msg_fake_{time.time_ns()}", "type": "message", "role": "assistant", "model": model, "content": blocks, "stop_reason": "end_turn", "stop_sequence": None, "usage": dict(usage)})
            self.send_response(200)
            self.send_header("content-type", "text/event-stream")
            self.send_header("connection", "close")
            self.identity()
            self.end_headers()
            for event in events(model, blocks):
                self.wfile.write(f"event: {event['type']}\ndata: {json.dumps(event)}\n\n".encode())
                self.wfile.flush()
            self.close_connection = True

        def tool(self, model, name, arguments):
            self.send_response(200)
            self.send_header("content-type", "text/event-stream")
            self.send_header("connection", "close")
            self.end_headers()
            start = events(model, [])[0]
            for event in [start,
                          {"type": "content_block_start", "index": 0, "content_block": {"type": "tool_use", "id": f"toolu_fake_{time.time_ns()}", "name": name, "input": {}}},
                          {"type": "content_block_delta", "index": 0, "delta": {"type": "input_json_delta", "partial_json": json.dumps(arguments)}},
                          {"type": "content_block_stop", "index": 0},
                          {"type": "message_delta", "delta": {"stop_reason": "tool_use", "stop_sequence": None}, "usage": dict(usage)},
                          {"type": "message_stop"}]:
                self.wfile.write(f"event: {event['type']}\ndata: {json.dumps(event)}\n\n".encode())
                self.wfile.flush()
            self.close_connection = True

        def do_POST(self):
            raw = self.rfile.read(int(self.headers.get("content-length") or 0))
            if self.headers.get("content-encoding") == "gzip":
                raw = gzip.decompress(raw)
            try:
                body = json.loads(raw)
            except ValueError:
                body = {}
            messages = body.get("messages", []) if isinstance(body, dict) else []
            modes = re.findall(r"MODE=(\w+)", json.dumps(messages))
            mode = modes[-1] if modes else "plain"
            model = body.get("model", "unknown")
            headers = {k.lower(): v for k, v in self.headers.items() if k.lower().startswith("x-astra") or k.lower() == "x-claude-code-agent-id"}
            entry = {"server": server, "path": self.path, "model": model, "mode": mode, "stream": body.get("stream"), "headers": headers, "agent": self.headers.get("user-agent", "")}
            if "count_tokens" in self.path:
                record(dict(entry, did="count"), raw)
                return self.json(200, {"input_tokens": 777})
            if server == "gateway" and mode == "limit":
                record(dict(entry, did="limit"), raw)
                return self.json(400, {"type": "error", "error": {"type": "invalid_request_error", "message": limit}}, [("x-astra-limit-reset", str(int(time.time()) + 3600))])
            if server == "gateway" and mode == "carrier":
                record(dict(entry, did="carrier"), raw)
                return self.answer(model, body.get("stream"), [{"type": "thinking", "thinking": "reasoned", "signature": "astra1.CARRIER"}, {"type": "text", "text": "ASTRA-CARRIER"}])
            tools = [tool.get("name") for tool in body.get("tools", [])] if isinstance(body, dict) else []
            results = [block for message in messages if isinstance(message.get("content"), list) for block in message["content"] if block.get("type") == "tool_result"]
            if mode == "advisor" and "mcp__astra-bridge__advisor" in tools:
                if results:
                    record(dict(entry, did="advised"), raw)
                    return self.answer(model, body.get("stream"), [{"type": "text", "text": json.dumps(results)}])
                record(dict(entry, did="consult"), raw)
                return self.tool(model, "mcp__astra-bridge__advisor", {"question": "Is this fine?"})
            record(dict(entry, did="answer"), raw)
            return self.answer(model, body.get("stream"), [{"type": "text", "text": f"{server.upper()}-ANSWER {mode}"}])

    return Handler


class UnixServer(ThreadingHTTPServer):
    address_family = socket.AF_UNIX

    def server_bind(self):
        self.socket.bind(self.server_address)

    def get_request(self):
        connection, _ = self.socket.accept()
        return connection, ("unix", 0)


gateway = UnixServer(sock, handler("gateway"))
os.chmod(sock, 0o600)
anthropic = ThreadingHTTPServer(("127.0.0.1", 0), handler("anthropic"))
threading.Thread(target=anthropic.serve_forever, daemon=True).start()
print(anthropic.server_address[1], flush=True)
gateway.serve_forever()
