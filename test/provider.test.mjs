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

test("does not attribute an Opus answer to Fable", async () => {
  await assert.rejects(ask(claude({...answer, model:"claude-opus-5-5"}), "fable", prompt, signal), failure)
})

test("accepts the requested version of Fable", async () => {
  assert.equal(await ask(claude({...answer,model:"claude-fable-5-2"}),"fable",prompt,signal),answer.text)
})

const message = {
  type: "message", stop_reason: "end_turn",
  content: [{ type: "thinking", signature: "astra1.payload" }, { type: "text", text: "Ye" }, { type: "text", text: "s." }]
}

function gateway(body = message, code = 0) {
  const calls = []
  async function* chunks() {
    yield { stream: "stderr", text: "diagnostic" }
    const output = typeof body === "string" ? body : JSON.stringify(body)
    yield { stream: "stdout", text: output.slice(0, 3) }
    yield { stream: "stdout", text: output.slice(3) }
  }
  const $ = {
    env: { get: async key => key === "ASTRA_GATEWAY_SOCKET" ? "/gateway.sock" : undefined },
    session: { id: async () => "session" },
    process: { spawn(command) {
      calls.push(command)
      return Object.assign(chunks(), { result: Promise.resolve({ code }) })
    } }
  }
  return { $, calls }
}

test("reads only the answer from fragmented gateway JSON", async () => {
  assert.equal(await ask(gateway().$, "astra", prompt, signal), "Yes.")
})

test("sends the non-streaming advisor body on stdin without tools", async () => {
  const { $, calls } = gateway()
  await ask($, "astra", prompt, signal)
  assert.deepEqual(JSON.parse(calls[0].input), {
    model: "gpt-6.3-astra", system, messages, output_config: { effort: "high" }, tool_choice: { type: "none" }, stream: false
  })
})

test("curl uses the socket and per-call loop keys with a shared advisor cache", async () => {
  const { $, calls } = gateway()
  await Promise.all([ask($, "astra", prompt, signal), ask($, "astra", prompt, signal)])
  const loops = calls.map(({ argv }) => {
    assert.equal(argv[argv.indexOf("--unix-socket") + 1], "/gateway.sock")
    assert.equal(argv[argv.indexOf("--data-binary") + 1], "@-")
    assert.ok(argv.includes("http://astra.local/v1/messages"))
    assert.ok(argv.includes("x-astra-cache-key: session/advisor"))
    return argv.find(arg => arg.startsWith("x-astra-loop-key: session/advisor/"))
  })
  assert.ok(loops.every(Boolean) && loops[0] !== loops[1])
})

test("curl is resolved from PATH", async () => {
  const { $, calls } = gateway()
  await ask($, "astra", prompt, signal)
  assert.equal(calls[0].argv[0], "curl")
})

test("curl gives up after twenty minutes", async () => {
  const { $, calls } = gateway()
  await ask($, "astra", prompt, signal)
  const { argv } = calls[0]
  assert.equal(argv[argv.indexOf("--max-time") + 1], "1200")
})

test("Astra reads a prompt over four MiB through stdin", async () => {
  const { $, calls } = gateway()
  const large = "ş".repeat(2 * 1024 * 1024)
  await ask($, "astra", { system: large, messages }, signal)
  assert.equal(JSON.parse(calls[0].input).system.length, large.length)
})

test("reports the gateway's reset in local time", async () => {
  const date = new Date("2030-01-02T03:04:05Z")
  const { $ } = gateway({ type: "error", error: {
    type: "invalid_request_error", message: "Astra usage limit reached until 2030-01-02T03:04:05Z."
  } }, 22)
  assert.equal(await ask($, "astra", prompt, signal), "Astra advisor unavailable until " + date.toTimeString().slice(0, 5))
})

for (const [name, body, code] of [
  ["tool calls", { ...message, content: [...message.content, { type: "tool_use" }] }],
  ["cutoff", { ...message, stop_reason: "max_tokens" }],
  ["blank answer", { ...message, content: [{ type: "text", text: " " }] }],
  ["truncated JSON", '{"type":'],
  ["failed curl", message, 22],
  ["unrelated error", { type: "error", error: { message: "private" } }, 22]
]) {
  test("rejects an Astra reply with " + name, async () => {
    const { $, calls } = gateway(body, code)
    await assert.rejects(ask($, "astra", prompt, signal), failure)
    assert.equal(calls.length, 1)
  })
}

test("cancelling the consultation closes the child before another pull", async () => {
  const controller = new AbortController()
  const { $ } = gateway()
  const events = []
  $.process.spawn = async function* () {
    try {
      controller.abort()
      yield { stream: "stdout", text: "{" }
      events.push("read after abort")
    } finally {
      events.push("closed")
    }
  }
  await assert.rejects(ask($, "astra", prompt, controller.signal), cancelled)
  assert.deepEqual(events, ["closed"])
})
