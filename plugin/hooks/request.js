import { availableTools } from "./tools.js"

function serverResult(content) {
  if (Array.isArray(content)) return content.map(({ type, title, url }) => ({ type, title, url }))
  const result = {}
  for (const key of ["type", "error_code", "url", "stdout", "stderr", "tool_references"]) {
    if (key in content) result[key] = content[key]
  }
  if (content.type === "web_fetch_result" && content.content?.type === "document") {
    result.content = publicBlock(content.content)
  }
  return result
}

function publicBlock(block) {
  const { type, content } = block
  if (type === "document") {
    const text = block.source?.type === "text" ? block.source.data
      : "Document content unavailable to Astra. Ask for text or images if needed."
    return { type: "text", text }
  }
  if (type === "text") return { type, text: block.text }
  if (type === "tool_result" && Array.isArray(content)) return { ...block, content: publicBlocks(content) }
  if (type.endsWith("_tool_result") && content) {
    return { type, tool_use_id: block.tool_use_id, content: serverResult(content) }
  }
  return block
}

function publicBlocks(content) {
  return content.filter(({ type }) => type !== "thinking" && type !== "redacted_thinking").map(publicBlock)
}

async function conversation($, agentId) {
  const rows = await $.session.messages(agentId === undefined ? { as: "api" } : { as: "api", agentId })
  if (!Array.isArray(rows)) throw new Error("Cannot read the agent's conversation.")
  const messages = []
  for (const { role, content } of rows) {
    const blocks = publicBlocks(content)
    if (blocks.length) messages.push({ role, content: blocks })
  }
  return messages
}

export async function buildRequest($, e) {
  const messages = await conversation($, e.agentId)
  const tools = await availableTools($, e)
  const { sections } = await $.prompt.compose({ model: e.model, tools: tools.map(tool => tool.name) })
  const request = {
    model: e.model,
    system: sections.map(section => section.text).join("\n\n"),
    messages,
    tools,
  }
  if (typeof e.effort === "string") request.output_config = { effort: e.effort }
  return request
}
