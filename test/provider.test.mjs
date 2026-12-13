import assert from "node:assert/strict"
import test from "node:test"
import { ask } from "../plugin/hooks/provider.js"

const signal = new AbortController().signal
const system = "Review this proposal."
const messages = [{ role: "user", content: [{ type: "text", text: "Ready?" }] }]
const prompt = { system, messages }
const answer = { isAnswered: true, text: "Yes.", content: [{ type: "text", text: "Yes." }] }
const failure = { message: "Advisor request failed." }
const cancelled = { message: "Advisor request cancelled." }

function claude(result) {
  return { model: { complete: async () => result } }
}

for (const model of ["opus", "fable"]) {
  test(`asks ${model} directly with high effort and no tools`, async () => {
    let request
    const $ = { model: { async complete(...args) { request = args; return answer } } }
    assert.equal(await ask($, model, prompt, signal), answer.text)
    assert.deepEqual(request, [{ model, system, prompt: messages, effort: "high" }, { signal }])
  })
}

test("rejects unknown advisors without passing them to Claude", async () => {
  await assert.rejects(ask(claude(answer), "other", prompt, signal), { message: "Unknown advisor." })
})

test("does not expose provider exceptions", async () => {
  const $ = { model: { async complete() { throw new Error("private") } } }
  await assert.rejects(ask($, "opus", prompt, signal), failure)
})

for (const [name, result] of [
  ["API errors", { isAnswered: false, reason: "api-error", status: 429 }],
  ["blank text", { ...answer, text: "  " }],
  ["client tool calls", { ...answer, content: [...answer.content, { type: "tool_use" }] }],
  ["tool results", { ...answer, content: [...answer.content, { type: "tool_result" }] }],
  ["server tool calls", { ...answer, content: [...answer.content, { type: "server_tool_use" }] }]
]) {
  test(`rejects Claude replies with ${name}`, async () => {
    await assert.rejects(ask(claude(result), "fable", prompt, signal), failure)
  })
}

test("does not send a cancelled request", async () => {
  let calls = 0
  const $ = { model: { complete() { calls++ } } }
  await assert.rejects(ask($, "opus", prompt, AbortSignal.abort()), cancelled)
  assert.equal(calls, 0)
})

test("discards an answer received after cancellation", async () => {
  const controller = new AbortController()
  const $ = { model: { async complete() { controller.abort(); return answer } } }
  await assert.rejects(ask($, "opus", prompt, controller.signal), cancelled)
})

const start = { type: "message_start" }
const block = { type: "content_block_start", index: 0, content_block: { type: "text", text: "" } }
const text = value => ({ type: "content_block_delta", index: 0, delta: { type: "text_delta", text: value } })
const close = { type: "content_block_stop", index: 0 }
const reason = stop_reason => ({ type: "message_delta", delta: { stop_reason } })
const stop = { type: "message_stop" }
const reply = [start, block, text("Ye"), text("s."), close, reason("end_turn"), stop]
const sse = events => events.map(event => `data: ${JSON.stringify(event)}\n\n`).join("")

function stream(events, result = { ok: true, status: 200 }) {
  async function* chunks() {
    for (const text of sse(events)) yield { text }
  }
  return Object.assign(chunks(), { result: Promise.resolve(result) })
}

test("reads a fragmented Astra reply from the local gateway with tools disabled", async () => {
  let request
  const $ = { http: { stream(url, init, options) {
    request = { url, body: JSON.parse(init.body), options }
    return stream(reply)
  } } }
  assert.equal(await ask($, "astra", prompt, signal), answer.text)
  assert.deepEqual(request, {
    url: "http://127.0.0.1:18463/v1/messages",
    body: { model: "gpt-6.3-astra", system, messages, output_config: { effort: "high" }, tool_choice: { type: "none" }, stream: true },
    options: { signal }
  })
})

for (const [name, events] of [
  ["tool use mixed with text", [start, block, text("partial"), close, { type: "content_block_start", index: 1, content_block: { type: "tool_use" } }, reason("end_turn"), stop]],
  ["tool arguments", [start, block, text("partial"), { type: "content_block_delta", delta: { type: "input_json_delta" } }, close, reason("end_turn"), stop]],
  ["truncated messages", reply.slice(0, -1)],
  ["an unfinished text block", [start, block, text("partial"), reason("end_turn"), stop]],
  ["a token cutoff", [start, block, text("partial"), close, reason("max_tokens"), stop]],
  ["a missing stop reason", [start, block, text("partial"), close, stop]],
  ["a gateway error", [start, block, text("partial"), { type: "error", error: { message: "private" } }]],
  ["late events", [...reply, text("extra")]],
  ["blank text", [start, block, text("  "), close, reason("end_turn"), stop]]
]) {
  test(`rejects Astra replies with ${name}`, async () => {
    const $ = { http: { stream: () => stream(events) } }
    await assert.rejects(ask($, "astra", prompt, signal), failure)
  })
}

test("rejects an unsuccessful HTTP response even with a complete message", async () => {
  const $ = { http: { stream: () => stream(reply, { ok: false, status: 503 }) } }
  await assert.rejects(ask($, "astra", prompt, signal), failure)
})

const largePrompt = { system: "ş".repeat(2 * 1024 * 1024), messages }

test("passes oversized Astra requests on stdin", async () => {
  let command
  const $ = { process: { spawn(request) { command = request; return stream(reply, { code: 0 }) } } }
  assert.equal(await ask($, "astra", largePrompt, signal), answer.text)
  assert.equal(JSON.parse(command.input).system, largePrompt.system)
})

test("discards a complete answer when curl fails", async () => {
  const $ = { process: { spawn: () => stream(reply, { code: 22 }) } }
  await assert.rejects(ask($, "astra", largePrompt, signal), failure)
})

test("closes a large request on cancellation", async () => {
  const controller = new AbortController()
  let closed = false
  let readPastAbort = false
  async function* spawn() {
    try {
      yield { text: sse([start, block]) }
      controller.abort()
      yield { text: sse([text("partial")]) }
      readPastAbort = true
    } finally {
      closed = true
    }
  }
  await assert.rejects(ask({ process: { spawn } }, "astra", largePrompt, controller.signal), cancelled)
  assert.equal(closed, true)
  assert.equal(readPastAbort, false)
})

test("does not attribute an Opus answer to Fable", async () => {
  await assert.rejects(ask(claude({...answer, model:"claude-opus-5-5"}), "fable", prompt, signal), failure)
})

test("accepts the requested version of Fable", async () => {
  assert.equal(await ask(claude({...answer,model:"claude-fable-5-2"}),"fable",prompt,signal),answer.text)
})
