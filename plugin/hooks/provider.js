import { alias as modelAlias } from "./advisors.js"
import { astra, localTime } from "./fallback.js"
import { socketPath } from "./route.js"

async function askAstra($, { system, messages }, signal) {
  const socket = await socketPath($)
  const key = (await $.session.id()) + "/advisor"
  if (!socket || signal.aborted) return
  const child = $.process.spawn({
    argv: [
      "curl", "-q", "-sS", "--noproxy", "*", "--fail-with-body", "--max-time", "1200", "--unix-socket", socket,
      "-H", "Content-Type: application/json", "-H", "x-astra-cache-key: " + key,
      "-H", "x-astra-loop-key: " + key + "/" + crypto.randomUUID(),
      "--data-binary", "@-", "http://astra.local/v1/messages"
    ],
    input: JSON.stringify({
      model: astra, system, messages, output_config: { effort: "high" }, tool_choice: { type: "none" }, stream: false
    })
  })
  let body = ""
  for await (const { stream, text } of child) {
    if (signal.aborted) return
    if (stream === "stdout") body += text
  }
  const { code } = await child.result
  const reply = JSON.parse(body)
  if (code === 22 && reply.error?.type === "invalid_request_error") {
    const match = /^Astra usage limit reached until (.+)\.$/.exec(reply.error.message)
    if (match && Number.isFinite(Date.parse(match[1]))) {
      return "Astra advisor unavailable until " + localTime(new Date(match[1]))
    }
  }
  if (code !== 0 || reply.type !== "message" || reply.stop_reason !== "end_turn") return
  let answer = ""
  for (const block of reply.content) {
    if (block.type === "thinking" || block.type === "redacted_thinking") continue
    if (block.type !== "text" || typeof block.text !== "string") return
    answer += block.text
  }
  return answer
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
