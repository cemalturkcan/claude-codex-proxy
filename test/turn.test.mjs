import assert from "node:assert/strict"
import test from "node:test"
import { buildRequest } from "../plugin/hooks/request.js"
import { register } from "../plugin/hooks/register.js"

const model = "gpt-6.3-astra"
const next = { signal: new AbortController().signal }
const step = { turnId: "turn", index: 3, model }
const start = { type: "message_start", message: { model } }
const text = value => ({ type: "content_block_delta", index: 0, delta: { type: "text_delta", text: value } })
const tool = { type: "content_block_start", index: 1, content_block: { type: "tool_use", id: "call", name: "Read", input: {} } }
const input = json => ({ type: "content_block_delta", index: 1, delta: { type: "input_json_delta", partial_json: json } })
const end = stop_reason => [
  { type: "message_delta", delta: { stop_reason }, usage: { input_tokens: 21, output_tokens: 8 } },
  { type: "message_stop" }
]
const sse = (...events) => events.map(event => `event: ${event.type}\ndata: ${JSON.stringify(event)}\n\n`).join("")

function response(parts, status = 200) {
  async function* body() {
    for (const text of parts) yield { text }
  }
  return Object.assign(body(), { result: Promise.resolve({ ok: status === 200, status }) })
}

function session(stream) {
  return {
    session: { messages: async () => [{ role: "user", content: [{ type: "text", text: "hello" }] }] },
    tool: { list: async () => [] },
    prompt: { compose: async () => ({ sections: [{ id: "intro", scope: "shared", text: "Example" }] }) },
    http: { stream }
  }
}

let run, recover
register((event, handler) => {
  assert.equal(event, "turn.step")
  run = handler
  return { catch(handler) { recover = handler } }
})

async function collect(stream) {
  const chunks = []
  while (true) {
    const { done, value } = await stream.next()
    if (done) return { chunks, result: value }
    chunks.push(value)
  }
}

test("passes Claude calls and replies through unchanged", async () => {
  const event = { ...step, model: "claude-opus-4-8" }
  const chunk = { kind: "engine", ref: 2 }
  const actual = await collect(run({}, event, async function* (request) {
    yield chunk
    return request
  }))
  assert.deepEqual(actual, { chunks: [chunk], result: event })
})

test("streams agent requests to the local gateway with the turn cancellation signal", async () => {
  const signal = new AbortController().signal
  let request
  const $ = session((url, init, options) => {
    request = { url, init, options }
    return response([sse(start, text("ok"), ...end("end_turn"))])
  })
  await collect(run($, { ...step, agentId: "worker" }, { signal }))
  assert.equal(request.url, "http://127.0.0.1:18463/v1/messages")
  assert.equal(request.init.method, "POST")
  assert.equal(request.init.redirect, "manual")
  assert.deepEqual(request.init.headers, { "Content-Type": "application/json" })
  assert.equal(JSON.parse(request.init.body).stream, true)
  assert.equal(request.options.signal, signal)
})

test("yields text before the rest of the stream arrives", async () => {
  let finished = false
  async function* body() {
    yield { text: sse(start, { type: "ping" }, text("A")) }
    finished = true
    yield { text: sse(text("B"), ...end("end_turn")) }
  }
  const stream = run(session(body), step, next)
  assert.deepEqual((await stream.next()).value, { kind: "text", index: 0, text: "A" })
  assert.equal(finished, false)
  await stream.return()
})

test("reassembles fragmented events, tool arguments and final usage", async () => {
  const body = sse(start, text("Read "), text("it"), { type: "content_block_stop", index: 0 },
    tool, input('{"file_path":'), input('"/a"}'), { type: "content_block_stop", index: 1 }, ...end("tool_use"))
  const actual = await collect(run(session(() => response([...body])), step, next))
  const usage = { model, input_tokens: 21, output_tokens: 8, cache_read_input_tokens: 0, cache_creation_input_tokens: 0 }
  assert.deepEqual(actual, {
    chunks: [
      { kind: "text", index: 0, text: "Read " },
      { kind: "text", index: 0, text: "it" },
      { kind: "tool", index: 1, id: "call", name: "Read" },
      { kind: "input", index: 1, json: '{"file_path":"/a"}' },
      { kind: "stop", stopReason: "tool_use", usage }
    ],
    result: {
      turnId: step.turnId, index: step.index, answer: "Read it", stopReason: "tool_use",
      toolUses: [{ name: "Read", input: { file_path: "/a" } }], usage
    }
  })
})

test("reports HTTP failure without disclosing gateway response bodies", async () => {
  const $ = session(() => response(['{"error":{"message":"private"}}\n'], 429))
  const { result } = await collect(run($, step, next))
  assert.equal(result.answer, "Astra gateway returned HTTP 429.")
})

test("drops pending tool calls on a truncated stream", async () => {
  const body = sse(start, tool, input("{}"), { type: "content_block_stop", index: 1 })
  const { chunks, result } = await collect(run(session(() => response([body])), step, next))
  assert.deepEqual(chunks.map(chunk => chunk.kind), ["text", "stop"])
  assert.deepEqual(result.toolUses, [])
})

test("keeps partial output and replaces gateway error details with a safe message", async () => {
  const body = sse(start, text("partial"), { type: "error", error: { message: "private" } })
  const { result } = await collect(run(session(() => response([body])), step, next))
  assert.equal(result.answer, "partial\nAstra gateway request failed.")
})

test("stops quietly on cancellation", async () => {
  const controller = new AbortController()
  const $ = session(() => {
    controller.abort()
    throw new Error("cancelled")
  })
  const { result } = await collect(run($, step, { signal: controller.signal }))
  assert.deepEqual(result, { turnId: step.turnId, index: step.index, answer: "", stopReason: null, usage: null, toolUses: [] })
})

test("answers hook failures locally even when the engine interrupts the hook", async () => {
  const { result } = await collect(recover({}, step, next))
  assert.equal(result.answer, "Astra gateway request failed.")
})

test("does not dispatch a tool when the gateway ends the turn without requesting tools", async () => {
  const body = sse(start, tool, input("{}"), { type: "content_block_stop", index: 1 }, ...end("end_turn"))
  const { chunks } = await collect(run(session(() => response([body])), step, next))
  assert.deepEqual(chunks.map(chunk => chunk.kind), ["text", "stop"])
})

test("does not send an already cancelled turn", async () => {
  let requests = 0
  const $ = session(() => { requests++ })
  await collect(run($, step, { signal: AbortSignal.abort() }))
  assert.equal(requests, 0)
})

test("rejects tool arguments belonging to another block", async () => {
  const body = sse(start, tool, { ...input("{}"), index: 2 }, { type: "content_block_stop", index: 1 }, ...end("tool_use"))
  const { chunks } = await collect(run(session(() => response([body])), step, next))
  assert.deepEqual(chunks.map(chunk => chunk.kind), ["text", "stop"])
})

const httpLimit = 4 * 1024 * 1024

async function sizedSession(bytes) {
  const $ = session()
  let content = "ş🍵"
  $.session.messages = async () => [{ role: "user", content: [{ type: "text", text: content }] }]
  const body = JSON.stringify({ ...await buildRequest($, step), stream: true })
  content += "a".repeat(bytes - Buffer.byteLength(body))
  return $
}

function child(parts, code = 0) {
  async function* output() {
    for (const part of parts) yield part
  }
  return Object.assign(output(), { result: Promise.resolve({ code, signal: null }) })
}

test("uses native HTTP up to and including four MiB of UTF-8 JSON", async () => {
  const $ = await sizedSession(httpLimit)
  let bytes
  $.http.stream = (_, { body }) => {
    bytes = Buffer.byteLength(body)
    return response([sse(start, text("ok"), ...end("end_turn"))])
  }
  await collect(run($, step, next))
  assert.equal(bytes, httpLimit)
})

test("sends one byte over the HTTP limit to the local gateway on stdin and reads only stdout", async () => {
  const $ = await sizedSession(httpLimit + 1)
  let command
  const body = sse(start, text("ok"), ...end("end_turn"))
  $.process = {
    spawn(request) {
      command = request
      return child([
        { stream: "stdout", text: body.slice(0, 27) },
        { stream: "stderr", text: sse(text("private")) },
        { stream: "stdout", text: body.slice(27) }
      ])
    }
  }
  const { result } = await collect(run($, step, next))
  assert.equal(result.answer, "ok")
  assert.deepEqual(command.argv, [
    "/usr/bin/curl", "-q", "-sS", "-N", "--noproxy", "*", "--fail-with-body",
    "-H", "Content-Type: application/json", "--data-binary", "@-", "http://127.0.0.1:18463/v1/messages"
  ])
  assert.equal(Buffer.byteLength(command.input), httpLimit + 1)
  assert.equal(JSON.parse(command.input).stream, true)
})

test("rejects a tool response when curl exits unsuccessfully", async () => {
  const $ = await sizedSession(httpLimit + 1)
  const body = sse(start, text("partial"), tool, input("{}"), { type: "content_block_stop", index: 1 }, ...end("tool_use"))
  $.process = { spawn: () => child([{ stream: "stdout", text: body }], 22) }
  const { chunks, result } = await collect(run($, step, next))
  assert.equal(result.answer, "partial\nAstra gateway request failed.")
  assert.deepEqual(chunks.map(chunk => chunk.kind), ["text", "text", "stop"])
})

test("hides malformed output after a partial curl response", async () => {
  const $ = await sizedSession(httpLimit + 1)
  const body = sse(start, text("partial")) + "data: private\n\n"
  $.process = { spawn: () => child([{ stream: "stdout", text: body }]) }
  const { result } = await collect(run($, step, next))
  assert.equal(result.answer, "partial\nAstra gateway request failed.")
})

test("closes the running child when the turn is cancelled", async () => {
  const $ = await sizedSession(httpLimit + 1)
  const controller = new AbortController()
  let closed = false
  async function* output() {
    try {
      yield { stream: "stdout", text: sse(start, text("partial")) }
      controller.abort()
      yield { stream: "stdout", text: sse(text("discarded")) }
    } finally {
      closed = true
    }
  }
  $.process = { spawn: output }
  const { result } = await collect(run($, step, { signal: controller.signal }))
  assert.equal(closed, true)
  assert.equal(result.stopReason, null)
  assert.equal(result.answer, "partial")
})
