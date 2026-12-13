import assert from "node:assert/strict"
import test from "node:test"
import { buildRequest } from "../plugin/hooks/request.js"

const step = { model: "gpt-6.3-astra", turnId: "turn", index: 0 }
const text = text => ({ type: "text", text })
const user = (...content) => ({ role: "user", content })
const assistant = (...content) => ({ role: "assistant", content })
const image = { type: "image", source: { type: "base64", media_type: "image/png", data: "YWJj" } }

function session(messages = [user(text("hello"))]) {
  return {
    session: { messages: async () => messages },
    tool: { list: async () => [{ name: "Read", description: "Read a file" }] },
    prompt: { compose: async () => ({ sections: [] }) },
  }
}

test("composes the current instructions in order for the active model and tools", async () => {
  const $ = session()
  let instruction = "Use this folder."
  $.prompt.compose = async ({ model, tools }) => ({
    sections: [
      { id: "intro", scope: "shared", text: `${model} can call ${tools.join(", ")}.` },
      { id: "location", scope: "session", text: instruction },
    ],
  })
  await buildRequest($, step)
  instruction = "Use the new folder."
  const request = await buildRequest($, { ...step, index: 1 })
  assert.equal(request.system, "gpt-6.3-astra can call Read.\n\nUse the new folder.")
})

test("uses the active agent's conversation after compaction", async () => {
  const $ = session()
  const summary = [user(text("Summary"), text("Resume the task"))]
  $.session.messages = async ({ as, agentId }) =>
    as === "api" && agentId === "worker" ? summary : [user(text("parent"))]
  const request = await buildRequest($, { ...step, agentId: "worker" })
  assert.deepEqual(request.messages, summary)
})

test("stops when Claude cannot read the agent's conversation", async () => {
  const $ = session({ deny: "agent unavailable" })
  await assert.rejects(buildRequest($, { ...step, agentId: "worker" }), /conversation/)
})

test("removes signed and redacted thinking while retaining the public answer", async () => {
  const first = user(text("greet"))
  const last = user(text("again"))
  const $ = session([
    first,
    assistant({ type: "redacted_thinking", data: "private" }),
    assistant({ type: "thinking", thinking: "private", signature: "signed" }, text("Hello!")),
    last,
  ])
  const request = await buildRequest($, step)
  assert.deepEqual(request.messages, [first, assistant(text("Hello!")), last])
})

test("keeps tool call ids, errors and image blocks in transcript order", async () => {
  const rows = [
    user(text("Compare"), image),
    assistant(
      { type: "tool_use", id: "a", name: "Read", input: { file_path: "/a.png" } },
      { type: "tool_use", id: "b", name: "Read", input: { file_path: "/b.png" } },
    ),
    user(
      { type: "tool_result", tool_use_id: "b", content: "missing", is_error: true },
      { type: "tool_result", tool_use_id: "a", content: [text("found"), image] },
    ),
  ]
  const request = await buildRequest(session(rows), { ...step, index: 1 })
  assert.deepEqual(request.messages, rows)
})

test("keeps public search results without Claude's encrypted content or citations", async () => {
  const call = { type: "server_tool_use", id: "w", name: "web_search", input: { query: "news" } }
  const result = { type: "web_search_result", title: "Title", url: "https://example.org" }
  const block = { type: "web_search_tool_result", tool_use_id: "w" }
  const $ = session([
    user(text("search")),
    assistant(call, { ...block, content: [{ ...result, encrypted_content: "private" }] },
      { ...text("The news"), citations: [{ encrypted_index: "private" }] }),
    user(text("continue")),
  ])
  const request = await buildRequest($, step)
  assert.deepEqual(request.messages[1], assistant(call, { ...block, content: [result] }, text("The news")))
})

test("forwards the selected model and effort without session or event metadata", async () => {
  const $ = session()
  const request = await buildRequest($, { ...step, effort: "xhigh", agentId: "worker" })
  const { tools, ...body } = request
  assert.deepEqual(body, {
    model: step.model,
    output_config: { effort: "xhigh" },
    system: "",
    messages: [user(text("hello"))],
  })
})

test("leaves the gateway to choose effort for a numeric Claude budget", async () => {
  const request = await buildRequest(session(), { ...step, effort: 8192 })
  assert.equal(request.output_config, undefined)
})

test("sends each tool's current schema with the request", async () => {
  const $ = session()
  const inputSchema = { type: "object", properties: { path: { type: "string" } } }
  $.tool.list = async () => [{ name: "Lookup", description: "Find a file", inputSchema, mcp: false }]
  const request = await buildRequest($, step)
  assert.deepEqual(request.tools, [{ name: "Lookup", description: "Find a file", input_schema: inputSchema }])
})

test("keeps public server tool output without encrypted data", async () => {
  const call = { type: "server_tool_use", id: "a", name: "code_execution", input: { code: "print(1)" } }
  const result = { type: "code_execution_tool_result", tool_use_id: "a" }
  const content = { type: "code_execution_result", stdout: "1", stderr: "" }
  const $ = session([
    user(text("run")),
    assistant(call, { ...result, content: { ...content, encrypted_stdout: "private" } }),
    user(text("again")),
  ])
  const request = await buildRequest($, step)
  assert.deepEqual(request.messages[1], assistant(call, { ...result, content }))
})

test("retains the public text of an attached document", async () => {
  const doc = {type:"document",source:{type:"text",media_type:"text/plain",data:"Article text"}}
  const r = await buildRequest(session([user(doc)]),step)
  assert.deepEqual(r.messages,[user(text("Article text"))])
})

test("PDF attachments in prior tool output leave a readable history", async () => {
  const pdf = {type:"document",source:{type:"base64",media_type:"application/pdf",data:"opaque"}}
  const tool = {type:"tool_result",tool_use_id:"read",content:[pdf]}
  const r = await buildRequest(session([user(tool),assistant(text("Reviewed")),user(text("Continue"))]), step)
  assert.deepEqual(r.messages[0],user({...tool,content:[text("Document content unavailable to Astra. Ask for text or images if needed.")]}))
})
