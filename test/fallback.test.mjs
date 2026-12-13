import assert from "node:assert/strict"
import test from "node:test"
import { astra, opus, engine, request, response, limited, until, time } from "./engine.mjs"

const event = { model: astra, turnId: "turn", index: 0, effort: "high" }
const error = { kind: "engine", ref: "native error" }
const keepalive = { kind: "thinking", text: "", index: 0 }
const answer = { kind: "text", text: "Done", index: 0 }
const stop = { kind: "stop", stopReason: "end_turn", usage: null }
const failure = { stopReason: null, answer: "", usage: null, toolUses: [] }
const success = { ...failure, answer: answer.text, stopReason: stop.stopReason }
const conversation = { model: astra, messages: [{ role: "user", content: "hello" }, { role: "assistant", content: [{ type: "thinking", thinking: "plan", signature: "astra1.x" }] }] }
const unthought = { model: astra, messages: [{ role: "user", content: "hello" }, { role: "assistant", content: [{ type: "text", text: "plan" }] }] }
const continued = { model: astra, messages: [{ role: "user", content: "next" }], thread: { type: "continue", previous_message_id: "m" } }
const other = { model: astra, max_tokens: 1, messages: [{ role: "user", content: "summarize" }] }
const rejected = async () => { throw new Error("locked") }

async function step(h, fields = {}, options = {}) {
  const calls = []
  const chunks = []
  const controller = new AbortController()
  async function* next(e) {
    calls.push(e)
    if (e.model === astra) {
      yield* options.prefix ?? []
      if (options.during) await options.during()
      const sent = options.requests ?? (options.reply ? [[conversation, options.reply]] : [])
      for (const [body, reply] of sent) await h.fetch(request(body, undefined, e.agentId), reply)
      if (sent.length) {
        if (options.abort) controller.abort()
        yield error
        return failure
      }
    }
    yield answer
    yield stop
    return success
  }
  next.signal = controller.signal
  const stream = h.hooks["turn.step"](h.$, { ...event, ...fields }, next)
  while (true) {
    const { done, value } = await stream.next()
    if (done) return { calls, chunks, result: value, models: calls.map(e => e.model) }
    chunks.push(value)
  }
}

async function hit(h = engine()) {
  await step(h, {}, { reply: limited })
  return h
}

function reset(t) {
  t.mock.method(Date, "now", () => until * 1000)
}

for (const index of [0, 3]) {
  test("limit replaces the whole stream in step " + index, async () => {
    const h = engine()
    const { calls, chunks, result } = await step(h, { index }, { reply: limited })
    assert.deepEqual({ calls, chunks, result }, {
      calls: [{ ...event, index }, { ...event, index, model: opus }], chunks: [answer, stop], result: success
    })
  })
}

test("a keepalive and an envelope are dropped on failover", async () => {
  const run = await step(engine(), {}, { prefix: [{ kind: "engine" }, keepalive], reply: limited })
  assert.deepEqual(run.chunks, [answer, stop])
})

test("the failover notice includes the local reset time", async () => {
  assert.deepEqual((await hit()).logs, [`Astra usage limit reached. Using Opus until ${time}.`])
})

test("the rest of a tool loop stays on Opus across reset", async t => {
  const h = await hit()
  reset(t)
  assert.deepEqual((await step(h, { index: 1 })).models, [opus])
})

for (const chunk of [answer, { ...keepalive, text: "thought" }, { kind: "tool", name: "Read", id: "tool" }]) {
  test("after " + chunk.kind + " the native error remains the only stream", async () => {
    const run = await step(engine(), {}, { prefix: [keepalive, chunk], reply: limited })
    assert.deepEqual([run.models, run.chunks, run.result], [[astra], [keepalive, chunk, error], failure])
  })
}

test("a late limit switches the following step to Opus", async () => {
  const h = engine()
  await step(h, {}, { prefix: [answer], reply: limited })
  assert.deepEqual((await step(h, { index: 1 })).models, [opus])
})

test("abort does not start a second stream", async () => {
  const run = await step(engine(), {}, { reply: limited, abort: true })
  assert.deepEqual([run.models, run.result], [[astra], failure])
})

test("a 400 without a limit header flushes the original stream", async () => {
  const run = await step(engine(), {}, { prefix: [keepalive], reply: response({}, 400) })
  assert.deepEqual([run.chunks, run.result], [[keepalive, error], failure])
})

test("a concurrent loop's limit does not mask an unrelated failure", async () => {
  const h = engine()
  const run = await step(h, { agentId: "agent" }, { during: () => hit(h), reply: response({}, 400) })
  assert.deepEqual([run.models, run.chunks], [[astra], [error]])
})

test("a step already in flight still sends to the gateway after a sibling hits the limit", async () => {
  const h = engine()
  await step(h, { agentId: "agent" }, { during: () => hit(h), reply: limited })
  assert.deepEqual(h.sends.map(e => new URL(e.url).hostname), ["astra.local", "astra.local"])
})

test("a failed step releases its marker for the next side request", async () => {
  const h = engine()
  await assert.rejects(step(h, {}, { during: () => { throw new Error("cut") } }), /cut/)
  await h.fetch(request(conversation), limited)
  assert.equal(JSON.parse(h.sends.at(-1).init.body).model, opus)
})

test("another session reads the account limit before sending", async () => {
  const h = await hit()
  const second = engine("second", h.store)
  assert.deepEqual((await step(second)).models, [opus])
})

test("a learned account change ignores the previous account limit", async () => {
  const h = await hit()
  await h.fetch(request(undefined, "/v1/messages/count_tokens"), response({ "x-astra-account": "new" }))
  assert.deepEqual((await step(h, { agentId: "new-agent" })).models, [astra])
})

test("a notification after reset cannot switch a second session back", async t => {
  const h = engine("second", (await hit()).store)
  await step(h)
  reset(t)
  await h.submit("notice", { origin: { kind: "task-notification" } })
  assert.deepEqual((await step(h, { turnId: "notice" })).models, [opus])
})

test("a reload preserves an unfinished fallback loop", async t => {
  const h = await hit()
  reset(t)
  assert.deepEqual((await step(engine("session", h.store), { index: 3 })).models, [opus])
})

test("a subagent starts fresh after reset", async t => {
  const h = await hit()
  await step(h, { agentId: "a" })
  reset(t)
  assert.deepEqual((await step(h, { agentId: "a", turnId: "next" })).models, [astra])
})

test("a rejected store write cannot stop failover", async () => {
  const h = engine()
  h.$.store.set = async () => { throw new Error("full") }
  await hit(h)
  assert.deepEqual((await step(h, { turnId: "next" })).models, [opus])
})

test("Claude steps keep the original model, effort and chunks", async () => {
  const h = await hit()
  const input = { ...event, model: "claude-fable-5-2" }
  const { calls, chunks, result } = await step(h, input)
  assert.deepEqual([calls, chunks, result], [[input], [answer, stop], success])
})

for (const kind of ["composer", "bridge", "sdk", "task-notification", "scheduled-trigger", "peer", "peer-send-message",
  "projects-relay", "channel", "coordinator", "observer", "observer-activity", "auto-continuation", "unclassified", "slack-ping", "plugin"]) {
  test("idle submit with rewritten text after reset: " + kind, async t => {
    const h = await hit()
    reset(t)
    await h.submit("new", { origin: { kind } }, () => h.start("new", "rewritten"))
    const user = ["composer", "bridge", "sdk"].includes(kind)
    assert.deepEqual((await step(h, { turnId: "new" })).models, [user ? astra : opus])
  })
}

test("queued input waits for a matching main turn and announces the return", async t => {
  const h = await hit()
  reset(t)
  await h.submit("queued", { turnId: "turn" }, async e => e)
  await h.start("fork", "hello", "child")
  await h.start("notice", "notification")
  const notice = await step(h, { turnId: "notice" })
  await h.start("queued", "hello")
  const typed = await step(h, { turnId: "queued" })
  assert.deepEqual([notice.models, typed.models, h.logs.at(-1)], [[opus], [astra], "Back on Astra."])
})

test("a typed skill counts as a new user turn and clears persisted fallback", async t => {
  const h = await hit()
  reset(t)
  await h.submit("skill", { command: "check", text: "/check files" })
  await step(h, { turnId: "skill" })
  const reloaded = engine("session", h.store)
  assert.deepEqual((await step(reloaded, { turnId: "notice" })).models, [astra])
})

for (const kind of ["drop", "throw", "consumed", "meta", "compact"]) {
  test("a later notification stays on Opus after " + kind, async t => {
    const h = await hit()
    reset(t)
    if (kind === "drop") await h.submit("lost", {}, async () => ({ drop: "blocked" }))
    if (kind === "throw") await assert.rejects(h.submit("lost", {}, async () => { throw new Error("cut") }), /cut/)
    if (kind === "consumed") await h.submit("previous")
    if (kind === "meta") await h.submit("notice", { isMeta: true })
    if (kind === "compact") await h.fetch(request())
    await h.start("notice", "hello")
    assert.deepEqual((await step(h, { turnId: "notice" })).models, [opus])
  })
}

test("status is refreshed on submit and cleared at turn start at reset", async t => {
  const h = await hit()
  await h.submit("future", { turnId: "turn" }, async e => e)
  reset(t)
  await h.start("future", "hello")
  assert.deepEqual(h.status.slice(-2), [`Astra limit: on Opus until ${time}`, undefined])
})

test("resumes a stored main-loop fallback even without an active account limit", async () => {
  const h = engine("s", new Map([["onFallback/s/s", true]]))
  assert.deepEqual((await step(h, { index: 2 })).models, [opus])
})

test("an idle composer turn announces the return once across multiple steps", async t => {
  const h = await hit()
  reset(t)
  await h.submit("next")
  await step(h, { turnId: "next" })
  await step(h, { turnId: "next", index: 1 })
  assert.deepEqual(h.logs.slice(1), ["Back on Astra."])
})

test("a user switching to Opus manually does not put later notifications on fallback", async () => {
  const h = engine()
  await step(h, { model: opus })
  await h.start("notification")
  assert.deepEqual((await step(h, { turnId: "notification" })).models, [astra])
})

test("a limit on a non-rerouted response cannot change the step model", async () => {
  const h = engine()
  await h.fetch(request({ model: opus }), limited)
  assert.deepEqual((await step(h)).models, [astra])
})

test("a limit met by a side request is visible to the next turn", async () => {
  const h = engine()
  await h.fetch(request(), limited)
  assert.deepEqual((await step(h)).models, [opus])
})

test("a reloaded subagent stays on Opus in the middle of its tool loop after reset", async t => {
  const h = engine()
  await step(h, { agentId: "a" }, { reply: limited })
  reset(t)
  assert.deepEqual((await step(engine("session", h.store), { agentId: "a", index: 2 })).models, [opus])
})

test("returning to Astra removes the stored fallback", async t => {
  const h = await hit()
  reset(t)
  await h.submit("next")
  await step(h, { turnId: "next" })
  assert.deepEqual([...h.store.keys()].filter(key => key.startsWith("onFallback/")), [])
})

test("a meta submit does not count as a user message", async t => {
  const h = await hit()
  reset(t)
  await h.submit("meta", { isMeta: true })
  assert.deepEqual((await step(h, { turnId: "meta" })).models, [opus])
})

test("a rejected store write keeps the limit in memory for a new subagent", async () => {
  const h = engine()
  h.$.store.set = rejected
  await hit(h)
  assert.deepEqual((await step(h, { agentId: "b", turnId: "b" })).models, [opus])
})

test("a rejected store write keeps the loop on Opus for a notification after reset", async t => {
  const h = engine()
  h.$.store.set = rejected
  await hit(h)
  reset(t)
  await h.start("notice")
  assert.deepEqual((await step(h, { turnId: "notice" })).models, [opus])
})

test("a queued submit refreshes the status line", async () => {
  const h = await hit()
  h.status.length = 0
  await h.submit("queued", { turnId: "turn" }, async e => e)
  assert.deepEqual(h.status, [`Astra limit: on Opus until ${time}`])
})

test("a sibling's limit does not change the model of a turn already on Astra", async () => {
  const h = engine()
  await step(h)
  await step(h, { agentId: "x", turnId: "x" }, { reply: limited })
  assert.deepEqual((await step(h, { index: 1 })).models, [astra])
})

test("a subagent's return to Astra is not announced", async t => {
  const h = engine()
  await step(h, { agentId: "a" }, { reply: limited })
  reset(t)
  await step(h, { agentId: "a", turnId: "next" })
  assert.deepEqual(h.logs.filter(line => line === "Back on Astra."), [])
})

test("a stored limit without a known account is ignored", async () => {
  const h = engine("session", new Map([["limitedUntil/undefined", until]]))
  assert.deepEqual((await step(h)).models, [astra])
})

test("an idle submit that resolves before its turn starts returns to Astra", async t => {
  const h = await hit()
  reset(t)
  await h.submitBeforeStart("next")
  assert.deepEqual((await step(h, { turnId: "next" })).models, [astra])
})

test("a limit after content tells the person to send the message again", async () => {
  const h = engine()
  await step(h, {}, { prefix: [answer], reply: limited })
  assert.deepEqual(h.logs, [`Astra usage limit reached. Using Opus until ${time}. Send your message again.`])
})

test("a rejected store read still puts a limited turn on Opus", async () => {
  const h = await hit()
  h.$.store.get = rejected
  assert.deepEqual((await step(h, { turnId: "next" })).models, [opus])
})

test("a rejected store read still records a user message", async t => {
  const h = await hit()
  reset(t)
  h.$.store.get = rejected
  await h.submit("next")
  assert.deepEqual((await step(h, { turnId: "next" })).models, [astra])
})

test("a side request during a main step cannot mark the step limited", async () => {
  const h = engine()
  const run = await step(h, {}, { during: () => h.fetch(request(other), limited), reply: response({}, 400) })
  assert.deepEqual(run.models, [astra])
})

test("a side request during a main step that meets the limit goes to Opus", async () => {
  const h = engine()
  const ok = response({}, 201)
  let result
  await step(h, {}, { during: async () => { result = await h.fetch(request(other), e => e.init.socketPath ? limited : ok) }, reply: response({}, 400) })
  assert.equal(result, ok)
})

test("the step's retry without thinking still marks the step limited", async () => {
  const run = await step(engine(), {}, { requests: [[conversation, response({}, 400)], [unthought, limited]] })
  assert.deepEqual(run.models, [astra, opus])
})

test("a thread continue before the full replay leaves the replay as the step's request", async () => {
  const run = await step(engine(), {}, { requests: [[continued, response({}, 404)], [conversation, limited]] })
  assert.deepEqual(run.models, [astra, opus])
})

test("an agent's stored fallback is removed when its run ends", async () => {
  const h = engine()
  await step(h, { agentId: "a" }, { reply: limited })
  await h.complete("turn", "a")
  assert.equal(h.store.has("onFallback/session/session/a"), false)
})

test("a session's stored fallback is removed when it ends", async () => {
  const h = await hit()
  await step(h, { agentId: "a" })
  await h.end()
  assert.deepEqual([...h.store.keys()].filter(key => key.startsWith("onFallback/")), [])
})

test("another session's stored fallback survives this session's end", async () => {
  const h = engine("session", new Map([["onFallback/other/other", true]]))
  await h.end()
  assert.equal(h.store.get("onFallback/other/other"), true)
})

test("a rejected store listing does not stop the session end", async () => {
  const h = await hit()
  h.$.store.keys = rejected
  assert.deepEqual(await h.end(), { sessionId: "session" })
})

test("another conversation after the step's request cannot mark the step limited", async () => {
  const elsewhere = { model: astra, messages: [{ role: "user", content: "elsewhere" }] }
  const run = await step(engine(), {}, { requests: [[conversation, response({}, 400)], [elsewhere, limited]] })
  assert.deepEqual(run.models, [astra])
})

test("a rejected store read after a reload still runs the step", async () => {
  const h = engine()
  h.$.store.get = rejected
  assert.deepEqual((await step(h)).models, [astra])
})

test("an idle submit that started no turn a minute ago does not mark a later notification as the user's", async t => {
  const h = await hit()
  await h.submit("advisors", { text: "/advisors" }, async e => ({ text: e.text }))
  reset(t)
  await h.start("notice", "A background task finished.")
  assert.deepEqual((await step(h, { turnId: "notice" })).models, [opus])
})

test("a notification's own submit drops an idle submit that started no turn", async t => {
  const h = await hit()
  reset(t)
  await h.submit("advisors", { text: "/advisors" }, async e => ({ text: e.text }))
  await h.submit("notice", { origin: { kind: "task-notification" }, text: "A background task finished." })
  assert.deepEqual((await step(h, { turnId: "notice" })).models, [opus])
})

test("a step that finished with a stop reason is not repeated on Opus after a limit header", async () => {
  const h = engine()
  const models = []
  async function* next(e) {
    models.push(e.model)
    if (e.model === astra) await h.fetch(request(conversation), limited)
    return success
  }
  next.signal = new AbortController().signal
  const stream = h.hooks["turn.step"](h.$, event, next)
  while (!(await stream.next()).done);
  assert.deepEqual(models, [astra])
})

test("completing another turn keeps the running turn on Astra after a sibling's limit", async () => {
  const h = engine()
  await step(h)
  await step(h, { agentId: "x", turnId: "x" }, { reply: limited })
  await h.complete("earlier")
  assert.deepEqual((await step(h, { index: 1 })).models, [astra])
})

test("a finished user turn's mark does not return a later turn with the same id to Astra", async t => {
  const h = await hit()
  reset(t)
  await h.submit("reused")
  await h.complete("reused")
  await h.start("reused", "A background task finished.")
  assert.deepEqual((await step(h, { turnId: "reused" })).models, [opus])
})
