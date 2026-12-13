import { register } from "../plugin/hooks/index.js"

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

export function engine(id = "session", store = new Map()) {
  const hooks = {}
  const errors = {}
  const logs = []
  const status = []
  const sends = []
  const $ = {
    session: { id: async () => id },
    agent: { list: async () => [] },
    env: { get: async key => key === "XDG_RUNTIME_DIR" ? "/run/user/1000" : undefined },
    store: {
      get: async key => store.get(key),
      set: async (key, value) => { store.set(key, value) },
      delete: async key => { store.delete(key) }
    },
    ui: { log: line => logs.push(line), status: line => status.push(line) }
  }
  register((name, ...args) => {
    hooks[name] = args.at(-1)
    return { catch: handle => { errors[name] = handle } }
  })

  function fetch(event = request(), reply = response(), plugin = "engine", handler = hooks["http.fetch"]) {
    const next = Object.assign(async e => {
      sends.push(e)
      return typeof reply === "function" ? reply(e) : reply
    }, { origin: { plugin } })
    return handler($, event, next)
  }

  async function start(turnId, text = "", agentId) {
    return hooks["turn.start"]($, { turnId, text, agentId }, async e => e)
  }

  async function submit(turnId, fields = {}, next = e => start(turnId, e.text)) {
    return hooks["prompt.submit"]($, { origin: { kind: "composer" }, text: "hello", ...fields }, next)
  }

  return { $, hooks, errors, logs, status, sends, fetch, start, submit, store }
}
