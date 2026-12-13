import assert from "node:assert/strict"
import test from "node:test"
import { consult } from "../plugin/hooks/advice.js"

const event = { model: "opus", agentId: "worker", question: "Which approach is safer?" }
const text = text => ({ type: "text", text })
const user = (...content) => ({ role: "user", content })
const assistant = (...content) => ({ role: "assistant", content })
const call = (id, name, input) => ({ type: "tool_use", id, name, input })
const result = (tool_use_id, content) => ({ type: "tool_result", tool_use_id, content })
const image = { type: "image", source: { type: "base64", media_type: "image/png", data: "YWJj" } }

function session(rows = []) {
  return {
    session: { messages: async ({ as, agentId }) =>
      as === "api" && agentId === event.agentId ? rows : [user(text("Different conversation"))] },
    tool: { list: async () => [{ name: "Read", description: "Read a file" }] },
    prompt: { compose: async ({ model, tools }) => ({
      sections: [{ text: `${model} can use ${tools.join(", ")}.` }, { text: "CLAUDE.md: Use Go." }]
    }) }
  }
}

async function prompt(...rows) {
  let request
  await consult(session(rows), event, ["astra"], async (alias, body) => {
    request = body
    return "Advice"
  })
  return request
}

test("uses the main model's composed instructions in an advisory request without tools", async () => {
  const request = await prompt(user(text("Compare options.")))
  assert.deepEqual(Object.keys(request).sort(), ["messages", "system"])
  assert.match(request.system, /opus can use Read\.\n\nCLAUDE.md: Use Go\./)
  assert.match(request.system, /independent/i)
  assert.match(request.system, /do not .*tools/i)
})

test("preserves public tool history, errors and images in order without replaying calls", async () => {
  const first = user(text("Compare"), image)
  const { messages } = await prompt(
    first,
    assistant({ type: "thinking", thinking: "private" }, text("Checking"),
      call("a", "Read", { file_path: "/a" }), call("b", "Read", { file_path: "/b" })),
    user({ ...result("b", "missing"), is_error: true },
      result("a", [text("found"), image, { type: "redacted_thinking", data: "private" }])),
    assistant(text("I have a question."), call("pending", "REPL", { code: "await Advisor()" }))
  )
  assert.deepEqual(messages, [
    first,
    assistant(text("Checking"), text('Read [a]\n{"file_path":"/a"}'), text('Read [b]\n{"file_path":"/b"}')),
    user(text("Tool error [b]"), text("missing"), text("Tool result [a]"), text("found"), image),
    assistant(text("I have a question.")),
    user(text(`\n\nIndependent review question\n${event.question}`))
  ])
})

test("keeps public server tool output as context", async () => {
  const { messages } = await prompt(
    user(text("Search")),
    assistant({ ...call("s", "web_search", { query: "news" }), type: "server_tool_use" },
      { type: "web_search_tool_result", tool_use_id: "s",
        content: [{ type: "web_search_result", title: "News", url: "https://example.org", encrypted_content: "private" }] })
  )
  assert.deepEqual(messages[1], assistant(text('web_search [s]\n{"query":"news"}'), text("Tool result [s]"),
    text('[{"type":"web_search_result","title":"News","url":"https://example.org"}]')))
})

test("a direct pending advisor call leaves only the actual user request and question", async () => {
  const { messages } = await prompt(user(text("Review")), assistant(call("pending", "Advisor", { question: event.question })))
  assert.deepEqual(messages, [user(text("Review"), text(`\n\nIndependent review question\n${event.question}`))])
})

test("an empty transcript still sends a user question", async () => {
  assert.deepEqual((await prompt()).messages, [user(text(`\n\nIndependent review question\n${event.question}`))])
})

test("an initial assistant message stays between two user turns", async () => {
  const prior = assistant(text("Summary"))
  const { messages } = await prompt(prior)
  assert.deepEqual(messages.map(m => m.role), ["user", "assistant", "user"])
  assert.deepEqual(messages[1], prior)
})

test("starts all selected advisors on one snapshot and returns their answers in selection order", async () => {
  let reads = 0
  const $ = session()
  $.session.messages = async () => [user(text(`Snapshot ${++reads}`))]
  const signal = new AbortController().signal
  const seen = []
  const answer = await consult($, event, ["opus", "astra"], async (alias, { messages }, cancellation) => {
    seen.push([alias, messages, cancellation === signal])
    if (alias === "opus") await Promise.resolve()
    seen.push(`${alias} done`)
    return `${alias} response`
  }, signal)
  const expected = [user(text("Snapshot 1"), text(`\n\nIndependent review question\n${event.question}`))]
  assert.deepEqual(seen, [["opus", expected, true], ["astra", expected, true], "astra done", "opus done"])
  assert.equal(answer, "## Opus\nopus response\n\n## Astra\nastra response")
})

test("an advisor failure leaves the other answer available and identifies the failed advisor safely", async () => {
  const answer = await consult(session(), event, ["fable", "opus"], async (alias) => {
    if (alias === "fable") throw new Error("private error")
    return "Use Go."
  })
  assert.equal(answer, "## Fable\nAdvisor request failed.\n\n## Opus\nUse Go.")
})

test("disabled consultation needs no session or provider", async () => {
  assert.equal(await consult(undefined, event, []), "Advisors are disabled.")
})

test("converting media calls and results to text keeps local attachment references private", async () => {
  const marker = "astra-media:fixture"
  const { messages } = await prompt(
    user(text("Compare recordings")),
    assistant(call("a", "REPL", { code: marker }), call("b", "mcp__astra-media__listen", { path: "/b" })),
    user(result("a", [text(`<log>${marker}</log>`)]), result("b", marker))
  )
  assert.deepEqual(messages[1].content[0], text('REPL [a]\n{"code":"[media reference omitted]"}'))
  assert.deepEqual(messages[2], user(text("Tool result [a]"), text("<log>[media reference omitted]</log>"),
    text("Tool result [b]"), text("[media reference omitted]"), text(`\n\nIndependent review question\n${event.question}`)))
})

test("an empty tool response has a label without an invalid empty text block", async () => {
  const { messages } = await prompt(user(text("Run checks")), assistant(call("a", "Bash", { command: "true" })),
    user(result("a", "")))
  assert.deepEqual(messages.at(-1), user(text("Tool result [a]"), text(`\n\nIndependent review question\n${event.question}`)))
})

test("retains fetched document text without encrypted metadata", async () => {
  const content = {type:"web_fetch_result",url:"https://example.org",content:{
    type:"document",source:{type:"text",data:"Found text"},encrypted_content:"private"
  }}
  const request = await prompt(user(text("Review")),assistant({
    type:"web_fetch_tool_result",tool_use_id:"fetch",content
  }))
  const history = JSON.stringify(request.messages)
  assert.match(history,/Found text/)
  assert.doesNotMatch(history,/private/)
})

test("reports a Claude context size error while retaining Astra's answer", async () => {
  const {ask} = await import("../plugin/hooks/provider.js")
  const $ = session([user(text("ş".repeat(1850000)))])
  $.model = {complete:async()=>{throw new Error("internal details")}}
  const result=await consult($,event,["astra","fable"],(alias,body,signal)=>
    alias==="astra" ? "Reviewed." : ask($,alias,body,signal),new AbortController().signal)
  assert.match(result,/Astra\nReviewed\.[\s\S]+Fable\n.*3\.5 MiB/)
})
