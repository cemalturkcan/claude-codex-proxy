import { buildRequest } from "./request.js"

const astra = "gpt-6.3-astra"
const gateway = "http://127.0.0.1:18463/v1/messages"
const httpLimit = 4 * 1024 * 1024

function openStream($, body, signal) {
  if (body.length > httpLimit || new TextEncoder().encode(body).byteLength > httpLimit) {
    return $.process.spawn({
      argv: [
        "/usr/bin/curl", "-q", "-sS", "-N", "--noproxy", "*", "--fail-with-body",
        "-H", "Content-Type: application/json", "--data-binary", "@-", gateway
      ],
      input: body
    })
  }
  return $.http.stream(gateway, {
    method: "POST",
    headers: { "Content-Type": "application/json" },
    redirect: "manual",
    timeoutMs: 600_000,
    body
  }, { signal })
}

async function* events(stream) {
  let pending = ""
  for await (const { stream: pipe, text } of stream) {
    if (pipe === "stderr") continue
    const lines = (pending + text).split("\n")
    pending = lines.pop()
    for (const line of lines) {
      if (line.startsWith("data:")) yield JSON.parse(line.slice(5))
    }
  }
}

function* finish(e, answer, stopReason, usage, toolUses) {
  yield { kind: "stop", stopReason, usage }
  return { turnId: e.turnId, index: e.index, answer, stopReason, usage, toolUses }
}

function* failure(e, signal, answer = "", message = "Astra gateway request failed.") {
  if (signal.aborted) return yield* finish(e, answer, null, null, [])
  const text = answer ? "\n" + message : message
  yield { kind: "text", index: 0, text }
  return yield* finish(e, answer + text, "end_turn", null, [])
}

async function* streamAstra($, e, signal) {
  if (signal.aborted) return yield* finish(e, "", null, null, [])
  let answer = ""
  const toolUses = []
  const calls = []
  let call, stopReason, usage, complete
  try {
    const request = await buildRequest($, e)
    if (signal.aborted) return yield* finish(e, "", null, null, [])
    const stream = openStream($, JSON.stringify({ ...request, stream: true }), signal)
    for await (const { type, index, content_block, delta, usage: counts } of events(stream)) {
      if (signal.aborted || type === "error" || complete) return yield* failure(e, signal, answer)
      if (call && type.startsWith("content_block_") && call.index !== index) return yield* failure(e, signal, answer)
      if (type === "content_block_start" && content_block.type === "tool_use") {
        call = { index, id: content_block.id, name: content_block.name, json: "" }
      } else if (type === "content_block_delta" && delta.type === "text_delta") {
        answer += delta.text
        yield { kind: "text", index, text: delta.text }
      } else if (type === "content_block_delta" && delta.type === "input_json_delta") {
        call.json += delta.partial_json
      } else if (type === "content_block_stop" && call) {
        toolUses.push({ name: call.name, input: JSON.parse(call.json) })
        calls.push(call)
        call = undefined
      } else if (type === "message_delta") {
        stopReason = delta.stop_reason
        usage = { model: astra, cache_read_input_tokens: 0, cache_creation_input_tokens: 0, ...counts }
      } else if (type === "message_stop") {
        complete = true
      }
    }
    const result = await stream.result
    if ("code" in result) {
      if (result.code !== 0) return yield* failure(e, signal, answer)
    } else if (!result.ok) {
      return yield* failure(e, signal, answer, `Astra gateway returned HTTP ${result.status}.`)
    }
  } catch {
    return yield* failure(e, signal, answer)
  }
  const expectsTools = stopReason === "tool_use"
  if (signal.aborted || !complete || !stopReason || call || expectsTools !== Boolean(calls.length)) {
    return yield* failure(e, signal, answer)
  }
  for (const { index, id, name, json } of calls) {
    yield { kind: "tool", index, id, name }
    yield { kind: "input", index, json }
  }
  return yield* finish(e, answer, stopReason, usage, toolUses)
}

export function register(on) {
  on("turn.step", async function* ($, e, next) {
    if (e.model !== astra) return yield* next(e)
    return yield* streamAstra($, e, next.signal)
  }).catch(async function* ($, e, next) {
    if (e.model !== astra) return yield* next(e)
    return yield* failure(e, next.signal)
  })
}
