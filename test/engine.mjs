import { register } from "../plugin/hooks/index.js"
import { reset as resetFallback } from "../plugin/hooks/fallback.js"
import { reset as resetRoute } from "../plugin/hooks/route.js"

export const astra = "gpt-6.3-astra"
export const opus = "claude-opus-5-5"
export const origin = "https://api.anthropic.com"
export const path = "/v1/messages?beta=true"
export const until = Math.floor(Date.now() / 1000) + 3600
export const time = new Date(until * 1000).toTimeString().slice(0, 5)

export function request(body = { model: astra }, endpoint = path, agentId) {
  const headers = { "content-type": "application/json" }
  if (agentId) headers["x-claude-code-agent-id"] = agentId
  return {
    url: origin + endpoint,
    init: { method: "POST", compress: "gzip", headers, body: typeof body === "string" ? body : JSON.stringify(body) }
  }
}

export function response(headers = {}, status = 200) {
  return { value: { status, isStreaming: true, headers: { "x-astra-account": "account", ...headers } } }
}

export const limited = response({ "x-astra-limit-reset": String(until) }, 400)

function chain(handlers) {
  if (handlers.length === 1) return handlers[0]
  return ($, e, next) => {
    const call = (i, event) => i === handlers.length ? next(event) : handlers[i]($, event, Object.assign(x => call(i + 1, x), next))
    return call(0, e)
  }
}

export function engine(id = "session", store = new Map()) {
  resetFallback()
  resetRoute()
  const registered = {}
  const hooks = {}
  const errors = {}
  const logs = []
  const status = []
  const sends = []
  const failures = []
  const $ = {
    session: { id: async () => id },
    agent: { list: async () => [] },
    env: { get: async key => key === "XDG_RUNTIME_DIR" ? "/run/user/1000" : undefined },
    store: {
      get: async key => store.get(key),
      set: async (key, value) => { store.set(key, value) },
      delete: async key => { store.delete(key) },
      keys: async () => [...store.keys()]
    },
    ui: { log: line => logs.push(line), status: line => status.push(line) }
  }
  register((name, ...args) => {
    const handlers = registered[name] ??= []
    handlers.push(args.at(-1))
    hooks[name] = chain(handlers)
    return { catch: handle => { errors[name] = handle } }
  })

  function sender(reply, plugin) {
    return Object.assign(async e => {
      sends.push(e)
      return typeof reply === "function" ? reply(e) : reply
    }, { origin: { plugin } })
  }

  async function caught(event, core, called, last, error) {
    const replay = Object.assign(e => called ? last : core(e), core, { called, error })
    const answer = await errors["http.fetch"]($, event, replay)
    if (answer?.deny !== undefined && called) {
      failures.push("http.fetch")
      return last
    }
    return answer
  }

  async function fetch(event = request(), reply = response(), plugin = "engine") {
    const core = sender(reply, plugin)
    let called = false
    let last
    const next = Object.assign(e => {
      called = true
      last = core(e)
      return last
    }, core)
    try {
      return await hooks["http.fetch"]($, event, next)
    } catch (error) {
      return caught(event, core, called, last, error)
    }
  }

  function fail(event = request(), reply = response(), plugin = "engine") {
    return caught(event, sender(reply, plugin), false, undefined, new Error("hook failed"))
  }

  function failAfter(event = request(), reply = response(), plugin = "engine") {
    const core = sender(reply, plugin)
    const last = core(event)
    return caught(event, core, true, last, new Error("hook failed"))
  }

  async function start(turnId, text = "", agentId) {
    return hooks["turn.start"]($, { turnId, text, agentId }, async e => ({ turnId: e.turnId }))
  }

  async function submit(turnId, fields = {}, next = e => start(turnId, e.text)) {
    return hooks["prompt.submit"]($, { origin: { kind: "composer" }, text: "hello", ...fields }, next)
  }

  async function submitBeforeStart(turnId, fields = {}) {
    await submit(turnId, fields, async e => ({ text: e.text }))
    return start(turnId, fields.text ?? "hello")
  }

  async function complete(turnId, agentId) {
    return hooks["turn.complete"]($, { turnId, agentId, reason: "answer", answer: "", durationMs: 1, isAborted: false }, async () => ({ text: "" }))
  }

  async function end(reason = "other") {
    return hooks["session.end"]($, { reason, sessionId: id, resume: {} }, async e => ({ sessionId: e.sessionId }))
  }

  return { $, hooks, errors, logs, status, sends, failures, fetch, fail, failAfter, start, submit, submitBeforeStart, complete, end, store }
}
