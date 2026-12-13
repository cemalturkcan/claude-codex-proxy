import assert from "node:assert/strict"
import test from "node:test"
import { availableTools } from "../plugin/hooks/tools.js"

function session(...tools) {
  const list = tools.map(tool => typeof tool === "string"
    ? { name: tool, description: "Run an operation.", mcp: tool.startsWith("mcp__") }
    : tool)
  return { tool: { list: async () => list } }
}

test("a restricted session offers only the listed tools in the engine's order", async () => {
  const tools = await availableTools(session("Grep", "Read"), {})
  assert.deepEqual(tools.map(tool => tool.name), ["Grep", "Read"])
})

test("an empty tool list stays empty", async () => {
  assert.deepEqual(await availableTools(session(), {}), [])
})

for (const [name, required] of Object.entries({
  Read: ["file_path"],
  Edit: ["file_path", "old_string", "new_string"],
  Write: ["file_path", "content"],
  Glob: ["pattern"],
  Grep: ["pattern"],
  Bash: ["command"],
  Agent: ["description", "prompt"],
  REPL: ["code"],
  "mcp__astra-media__listen": ["path"],
  "mcp__astra-media__watch": ["path"]
})) {
  test(`${name} accepts its native required inputs`, async () => {
    const [tool] = await availableTools(session(name), {})
    const schema = tool.input_schema
    assert.deepEqual(schema.required.map(key => [key, schema.properties[key].type]),
      required.map(key => [key, "string"]))
  })
}

test("a mod's input schema and description reach Messages unchanged", async () => {
  const name = "Lookup"
  const description = "Look up a record."
  const inputSchema = { type: "object", properties: { id: { type: "number" } }, required: ["id"] }
  const tools = await availableTools(session({ name, description, inputSchema, mcp: false }), {})
  assert.deepEqual(tools, [{ name, description, input_schema: inputSchema }])
})

test("a newly connected MCP tool without a schema accepts arbitrary object arguments", async () => {
  const [tool] = await availableTools(session("mcp__records__lookup"), {})
  assert.deepEqual(tool.input_schema, { type: "object", additionalProperties: true })
})

test("Code Mode exposes only the listed REPL and Poll functions", async () => {
  const tools = await availableTools(session("Agent", "REPL", "Edit", "Poll", "ToolSearch"), {})
  assert.deepEqual(tools.map(tool => tool.name), ["REPL", "Poll"])
})

test("Code Mode does not add Poll to a restricted session", async () => {
  const tools = await availableTools(session("Edit", "REPL"), {})
  assert.deepEqual(tools.map(tool => tool.name), ["REPL"])
})

test("the REPL explains how to return results from a script", async () => {
  const [tool] = await availableTools(session("REPL"), {})
  assert.match(tool.description, /self\.log\(await Read\(\{file_path:/)
})

test("the REPL lists only connected media tools", async () => {
  const [tool] = await availableTools(session("REPL", "mcp__astra-media__listen"), {})
  assert.deepEqual(tool.description.match(/mcp__astra-media__\w+/g), ["mcp__astra-media__listen"])
})

test("the REPL keeps instructions from the current session", async () => {
  const description = "Call another tool only after loading its definition."
  const [tool] = await availableTools(session({ name: "REPL", description, mcp: false }), {})
  assert.ok(tool.description.includes(description))
})

test("a new step omits tools disconnected after the last call", async () => {
  const $ = session("Read", "mcp__astra-media__watch")
  await availableTools($, { index: 0 })
  const connected = await $.tool.list()
  connected.pop()
  const tools = await availableTools($, { index: 1 })
  assert.deepEqual(tools.map(tool => tool.name), ["Read"])
})

for (const name of ["mcp__astra-media__listen", "mcp__astra-media__watch"]) {
  test(`the REPL demonstrates a valid JavaScript call for ${name}`, async () => {
    const [tool] = await availableTools(session("REPL", name), {})
    assert.ok(tool.description.includes(`self.log(await globalThis["${name}"]({path:"/absolute/path"}))`))
  })
}

test("NotebookEdit requires a notebook and the replacement source", async () => {
  const [tool] = await availableTools(session("NotebookEdit"), {})
  assert.deepEqual(tool.input_schema.required, ["notebook_path", "new_source"])
})

test("AskUserQuestion declares the fields of each option", async () => {
  const [tool] = await availableTools(session("AskUserQuestion"), {})
  const questions = tool.input_schema.properties.questions
  assert.deepEqual(questions.items.properties.options.items.required, ["label", "description"])
})
