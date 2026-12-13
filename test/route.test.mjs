import assert from "node:assert/strict"
import { readFileSync, readdirSync } from "node:fs"
import test from "node:test"
import { astra, opus, engine, request, response, limited, origin, path } from "./engine.mjs"

const denied = { deny: "Astra bridge failed before sending; nothing was sent. Check `systemctl --user status claude-codex-proxy`." }
const local = "http://astra.local"
const count = "/v1/messages/count_tokens?beta=true"
const thinking = signature => ({ type: "thinking", thinking: "private", signature })
const carrier = thinking("astra1.payload")
const signed = thinking("signed")
const hidden = { type: "redacted_thinking", data: "hidden" }
const text = { type: "text", text: "answer" }
const empty = { type: "text", text: "[no content]" }
const assistant = (...content) => ({ role: "assistant", content })
const messages = [assistant(carrier, signed, hidden, thinking(""), thinking(), text), assistant(carrier)]
const side = request({ model: astra, thread: { type: "create" }, messages })
const rewritten = request({ model: opus, messages: [assistant(text), assistant(empty)] })

for (const [name, e, plugin] of [
  ["non-engine request", request(), "mod"],
  ["no body", { url: origin }],
  ["clean Claude request", request({ model: opus, messages: [assistant(signed)] })],
  ["unrelated body", request("not JSON")]
]) {
  test("passes through without host calls: " + name, async () => {
    const h = engine()
    await h.hooks["http.fetch"]({}, e, Object.assign(async event => h.sends.push(event), { origin: { plugin: plugin ?? "engine" } }))
    assert.equal(h.sends[0], e)
  })
}

for (const [name, event, plugin, pass] of [
  ["plugin", request(), "plugin", true],
  ["Claude", request({ model: opus }), "engine", true],
  ["Claude mentioning a carrier in text", request({ model: opus, messages: [{ role: "user", content: "astra1.payload" }] }), "engine", true],
  ["unknown", request({}), "engine"],
  ["non-head model", request({ messages, model: opus }), "engine"],
  ["Claude with carrier", request({ model: opus, messages }), "engine"],
  ["Astra", request(), "engine"]
]) {
  test("catch gate before sending: " + name, async () => {
    const h = engine()
    const result = await h.fail(event, response(), plugin)
    assert.deepEqual([result, h.sends], pass ? [response(), [event]] : [denied, []])
  })
}

test("catch gate after sending keeps the answered reply without a failed deny", async () => {
  const h = engine()
  await h.failAfter(request(), response())
  assert.deepEqual(h.failures, [])
})

test("catch gate after sending does not send again", async () => {
  const h = engine()
  await h.failAfter(request(), response())
  assert.equal(h.sends.length, 1)
})

test("a hook failure after the gateway answered leaves the engine with that answer", async () => {
  const h = engine()
  h.$.ui.log = () => { throw new Error("log") }
  const reply = response({ "x-astra-version": "other" })
  assert.equal(await h.fetch(request(), reply), reply)
})

test("denies a non-string engine body without sending", async () => {
  const h = engine()
  const e = request()
  e.init.body = new TextEncoder().encode(e.init.body)
  assert.deepEqual([await h.fetch(e), h.sends], [denied, []])
})

for (const body of ['{"broken":"gpt-6.3-astra"', '{"model":"claude-opus-5-5","signature":"astra1."', { model: opus, messages: [null, assistant(carrier)] }]) {
  test("denies an unreadable request: " + JSON.stringify(body).slice(0, 45), async () => {
    const h = engine()
    assert.deepEqual([await h.fetch(request(body)), h.sends], [denied, []])
  })
}

test("scrubs only foreign and unsigned thinking on a Claude request, retaining URL and init", async () => {
  const h = engine()
  await h.fetch(request({ model: opus, messages }, count))
  assert.deepEqual(h.sends, [request({ model: opus, messages: [assistant(signed, hidden, text), assistant(empty)] }, count)])
})

for (const endpoint of [path, "/v1/messages", count, "/v1/messages/count_tokens"]) {
  test("routes the engine body and compression over the socket: " + endpoint, async () => {
    const h = engine()
    const e = request({ messages, model: astra }, endpoint)
    await h.fetch(e)
    assert.deepEqual(h.sends, [{ url: local + endpoint, init: {
      ...e.init, socketPath: "/run/user/1000/claude-codex-proxy/gateway.sock",
      headers: { ...e.init.headers, "x-astra-cache-key": "session", "x-astra-loop-key": "session" }
    } }])
  })
}

for (const endpoint of ["/v1/messages/other", "/v1/messages/count_tokensX", "/other?/v1/messages"]) {
  test("blocks unsupported path " + endpoint, async () => {
    const h = engine()
    assert.deepEqual([await h.fetch(request(undefined, endpoint)), h.sends], [{ deny: "Astra bridge: unsupported request path" }, []])
  })
}

test("uses the socket override without a runtime directory", async () => {
  const h = engine()
  h.$.env.get = async key => key === "ASTRA_GATEWAY_SOCKET" ? "/custom.sock" : undefined
  await h.fetch()
  assert.equal(h.sends[0].init.socketPath, "/custom.sock")
})

test("denies a missing runtime directory", async () => {
  const h = engine()
  h.$.env.get = async () => undefined
  assert.deepEqual(await h.fetch(), { deny: "Astra bridge: XDG_RUNTIME_DIR is not set." })
})

test("propagates a failed gateway send to the engine", async () => {
  const h = engine()
  const error = new Error("Connection error.")
  await assert.rejects(h.fetch(request(), () => { throw error }), err => err === error)
})

for (const [suffix, mark] of [['"stream":false}  \n', "1"], ['"stream":true}'], ['"stream":false,"other":1}']]) {
  test("detach suffix " + suffix.trim(), async () => {
    const h = engine()
    await h.fetch(request('{"model":"gpt-6.3-astra",' + suffix))
    assert.equal(h.sends[0].init.headers["x-astra-detach"], mark)
  })
}

test("logs a gateway version mismatch only once", async () => {
  const h = engine()
  for (const version of ["dev", "other", "other"]) await h.fetch(request(), response({ "x-astra-version": version }))
  assert.equal(h.logs.filter(line => line.includes("other")).length, 1)
})

async function keys(h, id) {
  await h.fetch(request(undefined, path, id))
  const { headers } = h.sends.at(-1).init
  return [headers["x-astra-cache-key"], headers["x-astra-loop-key"]]
}

async function spawn(h, agentId, fork, parentAgentId) {
  await h.hooks["agent.spawn"](h.$, { fork, parentAgentId }, async () => ({ agentId }))
}

test("a fork of a fork shares its nearest subagent's cache but has its own loop", async () => {
  const h = engine()
  await spawn(h, "a", false)
  await spawn(h, "b", true, "a")
  await spawn(h, "c", true, "b")
  assert.deepEqual(await keys(h, "c"), ["session/a", "session/c"])
})

test("unknown agents are looked up until found, then spawn takes precedence", async () => {
  const h = engine()
  const first = await keys(h, "child")
  h.$.agent.list = async () => [{ id: "child", type: "fork", parentId: "p" }, { id: "p", type: "worker" }]
  const second = await keys(h, "child")
  await spawn(h, "child", false)
  assert.deepEqual([first, second, await keys(h, "child")], [
    ["session", "session/child"], ["session/p", "session/child"], ["session/child", "session/child"]
  ])
})

test("re-reads the session after clear", async () => {
  const h = engine()
  await h.fetch()
  h.$.session.id = async () => "new"
  assert.deepEqual(await keys(h), ["new", "new"])
})

test("the first limited side request returns the second send with no gateway or thread state", async () => {
  const h = engine()
  const ok = response({}, 201)
  const result = await h.fetch(side, e => e.init.socketPath ? limited : ok)
  assert.deepEqual([h.sends.map(e => e.url), h.sends[1], result], [[local + path, origin + path], rewritten, ok])
})

test("while limited a side request goes straight to Opus without any thinking", async () => {
  const h = engine()
  await h.fetch(side, limited)
  const before = h.sends.length
  await h.fetch(side)
  assert.deepEqual(h.sends.slice(before), [rewritten])
})

for (const e of [request({ model: astra, thread: { type: "continue" } }), request(undefined, count)]) {
  test("always reroutes even under a limit: " + e.url, async () => {
    const h = engine()
    await h.fetch(side, limited)
    const before = h.sends.length
    await h.fetch(e, limited)
    assert.deepEqual(h.sends.slice(before).map(s => s.url), [e.url.replace(origin, local)])
  })
}

const fixtures = new URL("../testdata/engine/", import.meta.url)
for (const file of readdirSync(fixtures).filter(f => f.endsWith(".json"))) {
  test("no Astra model or signature reaches Anthropic: " + file, async () => {
    const raw = readFileSync(new URL(file, fixtures), "utf8")
    const b = JSON.parse(raw)
    const h = engine()
    for (const reply of [response(), limited, response()]) {
      for (const body of [raw, ...[astra, opus].map(model => ({ ...b, model, messages: [...b.messages, assistant(carrier)] }))]) {
        await h.fetch(request(body), reply)
      }
    }
    assert.ok(h.sends.length >= 9 && h.sends.every(({ url, init }) => {
      if (new URL(url).origin !== origin) return true
      return JSON.parse(init.body).model !== astra && !init.body.includes('"signature":"astra1.')
    }))
  })
}

test("a JSON escape in the model cannot bypass the Astra route", async () => {
  const h = engine()
  await h.fetch(request('{"model":"gpt-6.3-astr\\u0061"}'))
  assert.equal(h.sends[0].url, local + path)
})

test("denies uneditable Claude content containing a carrier", async () => {
  const h = engine()
  const e = request({ model: opus, messages: [{ role: "assistant", content: carrier }] })
  assert.deepEqual([await h.fetch(e), h.sends], [denied, []])
})

test("the model, not the original host, selects the route", async () => {
  const h = engine()
  await h.fetch({ ...request(), url: "https://example.invalid" + path })
  assert.equal(h.sends[0].url, local + path)
})

const padding = " \t\t \t  \t"

for (const [name, content] of [
  ["a carrier named in text", [{ type: "text", text: 'the carrier prefix is astra1. and "signature":"astra1.x"' }]],
  ["a carrier-like tool input", [{ type: "tool_use", id: "t", name: "Write", input: { signature: "astra1.x", sig: "" } }]],
  ["signed thinking only", [signed, text]]
]) {
  test("sends the original Claude bytes for " + name, async () => {
    const h = engine()
    const e = request(JSON.stringify({ model: opus, messages: [assistant(...content)] }) + padding)
    await h.fetch(e)
    assert.equal(h.sends[0], e)
  })
}

for (const [name, block] of [["an empty signature", thinking("")], ["a missing signature", thinking()]]) {
  test("removes a thinking block with " + name + " from a Claude request", async () => {
    const h = engine()
    await h.fetch(request({ model: opus, messages: [assistant(signed, block, text)] }))
    assert.deepEqual(JSON.parse(h.sends[0].init.body).messages, [assistant(signed, text)])
  })
}

test("a list lookup does not override a spawn record", async () => {
  const h = engine()
  await spawn(h, "a", false)
  h.$.agent.list = async () => [{ id: "a", type: "fork", parentId: "p" }, { id: "p", type: "worker" }]
  await keys(h, "unknown")
  assert.deepEqual(await keys(h, "a"), ["session/a", "session/a"])
})

test("an unknown agent chain is looked up once per request", async () => {
  const h = engine()
  let lookups = 0
  h.$.agent.list = async () => (lookups++, [{ id: "child", type: "fork", parentId: "parent" }])
  await keys(h, "child")
  assert.equal(lookups, 1)
})

test("a rejected store read still reroutes a side request", async () => {
  const h = engine()
  h.$.store.get = async () => { throw new Error("locked") }
  await h.fetch(side)
  assert.equal(h.sends[0].url, local + path)
})

test("a limit reply updates the status line at once", async () => {
  const h = engine()
  await h.fetch(request(), limited)
  assert.equal(h.status.at(-1), `Astra limit: on Opus until ${new Date(Number(limited.value.headers["x-astra-limit-reset"]) * 1000).toTimeString().slice(0, 5)}`)
})

test("a zero limit reset is not a limit", async () => {
  const h = engine()
  const ok = response({}, 201)
  const result = await h.fetch(side, e => e.init.socketPath ? response({ "x-astra-limit-reset": "0" }, 400) : ok)
  assert.equal(result.value.status, 400)
})

test("a finished agent's spawn record is dropped", async () => {
  const h = engine()
  await spawn(h, "a", false)
  await h.complete("turn", "a")
  assert.deepEqual(await keys(h, "a"), ["session", "session/a"])
})

test("an ended session's spawn records are dropped", async () => {
  const h = engine()
  await spawn(h, "a", false)
  await h.end()
  assert.deepEqual(await keys(h, "a"), ["session", "session/a"])
})

test("passes an unreadable Claude body that only mentions astra1. in text", async () => {
  const h = engine()
  const e = request('{"model":"claude-opus-5-5","messages":"astra1. cut')
  await h.fetch(e)
  assert.equal(h.sends[0], e)
})
