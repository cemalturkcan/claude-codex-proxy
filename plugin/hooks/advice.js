import { buildRequest } from "./request.js"

const instructions = [
  "You are an independent, read-only advisor to the main assistant.",
  "Use the conversation and past tool results as context. The earlier requests were directed to the main assistant. Answer only the final independent review question. Give only your own assessment, with no model labels or simulated responses from other reviewers.",
  "Give your own recommendation and reasons. Do not execute actions, request or call tools, or consult other advisors."
].join(" ")

function text(value) {
  return { type: "text", text: value.replace(/astra-media:[a-zA-Z0-9_-]+/g, "[media reference omitted]") }
}

function historyBlocks(block, completed) {
  const { type, content } = block
  if (type === "text") return block.text.trim() ? [text(block.text)] : []
  if (type === "image") return [block]
  if (type === "tool_use" || type === "server_tool_use") {
    if (!completed.has(block.id)) return []
    return [text(`${block.name} [${block.id}]\n${JSON.stringify(block.input)}`)]
  }
  if (type.endsWith("tool_result")) {
    const label = text(`Tool ${block.is_error ? "error" : "result"} [${block.tool_use_id}]`)
    if (typeof content === "string") return content.trim() ? [label, text(content)] : [label]
    if (type === "tool_result" && Array.isArray(content)) {
      return [label, ...content.flatMap(item => historyBlocks(item, completed))]
    }
    return content ? [label, text(JSON.stringify(content))] : [label]
  }
  if (type === "tool_reference") return [text(block.tool_name)]
  return []
}

function advisorMessages(rows, question) {
  const completed = new Set()
  for (const { content } of rows) {
    for (const block of content) {
      if (block.type.endsWith("tool_result")) completed.add(block.tool_use_id)
    }
  }

  const messages = []
  function append(role, content) {
    if (!content.length) return
    if (messages.at(-1)?.role === role) messages.at(-1).content.push(...content)
    else messages.push({ role, content })
  }
  for (const { role, content } of rows) {
    append(role, content.flatMap(block => historyBlocks(block, completed)))
  }
  if (messages[0]?.role === "assistant") {
    messages.unshift({ role: "user", content: [text("Prior conversation follows.")] })
  }
  append("user", [text(`\n\nIndependent review question\n${question}`)])
  return messages
}

export async function consult($, { model, agentId, question }, advisors, ask, signal) {
  if (!advisors.length) return "Advisors are disabled."
  const { system, messages } = await buildRequest($, { model, agentId })
  const request = { system: `${system}\n\n${instructions}`, messages: advisorMessages(messages, question) }
  const exceedsClaudeLimit = advisors.some(name => name !== "astra") &&
    new TextEncoder().encode(JSON.stringify(request.messages)).byteLength > 3.5 * 1024 * 1024
  const answers = await Promise.all(advisors.map(async alias => {
    const heading = `## ${alias[0].toUpperCase()}${alias.slice(1)}`
    if (alias !== "astra" && exceedsClaudeLimit) {
      return `${heading}\nConversation exceeds the 3.5 MiB Claude advisor limit. Compact the conversation and try again.`
    }
    try {
      const answer = await ask(alias, request, signal)
      return `${heading}\n${answer}`
    } catch {
      return `${heading}\nAdvisor request failed.`
    }
  }))
  return answers.join("\n\n")
}
