import { alias as modelAlias } from "./advisors.js"
import { astra, openStream, events, transportFailure } from "./stream.js"

async function askAstra($, { system, messages }, signal) {
  const stream = openStream($, {
    model: astra, system, messages, output_config: { effort: "high" }, tool_choice: { type: "none" }
  }, signal)
  let answer = ""
  let state = "start"
  let index = 0
  for await (const event of events(stream)) {
    if (signal.aborted || state === "done") return
    const { type, content_block, delta } = event
    if (type === "ping") continue
    if (type.startsWith("content_block_") && event.index !== index) return
    if (type === "message_start" && state === "start") {
      state = "message"
    } else if (type === "content_block_start" && state === "message") {
      if (content_block.type !== "text") return
      state = "text"
    } else if (type === "content_block_delta" && state === "text") {
      if (delta.type !== "text_delta" || typeof delta.text !== "string") return
      answer += delta.text
    } else if (type === "content_block_stop" && state === "text") {
      index++
      state = "message"
    } else if (type === "message_delta" && state === "message" && delta.stop_reason === "end_turn") {
      state = "stop"
    } else if (type === "message_stop" && state === "stop") {
      state = "done"
    } else {
      return
    }
  }
  if (await transportFailure(stream)) return
  if (state === "done") return answer
}

async function askClaude($, model, { system, messages }, signal) {
  const result = await $.model.complete({ model, system, prompt: messages, effort: "high" }, { signal })
  if (!result.isAnswered || (result.model && modelAlias(result.model) !== model)) return
  if (result.content?.some(({ type }) => !["text", "thinking", "redacted_thinking"].includes(type))) return
  return result.text
}

export async function ask($, alias, request, signal) {
  if (!["opus", "fable", "astra"].includes(alias)) throw new Error("Unknown advisor.")
  if (signal.aborted) throw new Error("Advisor request cancelled.")
  const reply = alias === "astra" ? askAstra($, request, signal) : askClaude($, alias, request, signal)
  const answer = await reply.catch(() => undefined)
  if (signal.aborted) throw new Error("Advisor request cancelled.")
  if (typeof answer !== "string" || !answer.trim()) throw new Error("Advisor request failed.")
  return answer
}
