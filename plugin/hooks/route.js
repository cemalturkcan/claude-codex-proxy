import { astra, opus, loopKey } from "./fallback.js"

const version = "dev"
const denied = { deny: "Astra bridge failed before sending; nothing was sent. Check `systemctl --user status claude-codex-proxy`." }
const head = /^\{"model":"([^"]+)"/

export async function socketPath($) {
  const override = await $.env.get("ASTRA_GATEWAY_SOCKET")
  if (override) return override
  const dir = await $.env.get("XDG_RUNTIME_DIR")
  if (dir) return `${dir}/claude-codex-proxy/gateway.sock`
}

function modelOf(body) {
  const model = head.exec(body)?.[1]
  if (model && !model.includes("\\")) return model
  try {
    return JSON.parse(body)?.model
  } catch {}
}

function rewrite(e, next, side) {
  let body
  try {
    const data = JSON.parse(e.init.body)
    if (side) {
      if (data.thread?.type === "continue") return
      data.model = opus
      delete data.thread
    }
    for (const message of data.messages ?? []) {
      if (typeof message.content === "string") continue
      message.content = message.content.filter(({ type, signature }) => {
        if (type === "thinking") return !side && signature && !signature.startsWith("astra1.")
        return !side || type !== "redacted_thinking"
      })
      if (message.role === "assistant" && !message.content.length) {
        message.content.push({ type: "text", text: "[no content]" })
      }
    }
    body = JSON.stringify(data)
  } catch {
    return denied
  }
  return next({ ...e, init: { ...e.init, body } })
}

function gate($, e, next) {
  if (next.origin.plugin !== "engine") return next(e)
  const body = e.init?.body
  if (typeof body === "string" && head.exec(body)?.[1].startsWith("claude-") && !body.includes("astra1.")) return next(e)
  return denied
}

export function register(on, fallback) {
  const agents = new Map()
  let notified = false

  on("agent.spawn", async ($, e, next) => {
    const result = await next(e)
    if (result.agentId) agents.set(result.agentId, { fork: e.fork, parentAgentId: e.parentAgentId })
    return result
  })

  async function cacheKey($, session, id) {
    let lookedUp = false
    while (id) {
      if (!agents.has(id) && !lookedUp) {
        for (const agent of await $.agent.list()) {
          if (!agents.has(agent.id)) agents.set(agent.id, { fork: agent.type === "fork", parentAgentId: agent.parentId })
        }
        lookedUp = true
      }
      const agent = agents.get(id)
      if (!agent) break
      if (!agent.fork) return loopKey(session, id)
      id = agent.parentAgentId
    }
    return session
  }

  on("http.fetch", async ($, e, next) => {
    const body = e.init?.body
    if (next.origin.plugin !== "engine" || !body) return next(e)
    if (typeof body !== "string") return denied
    const model = modelOf(body)
    if (model !== astra) {
      if (!model && body.includes(astra)) return denied
      return body.includes("astra1.") ? rewrite(e, next, false) : next(e)
    }

    const { pathname, search } = new URL(e.url)
    const messages = pathname === "/v1/messages"
    if (!messages && pathname !== "/v1/messages/count_tokens") return { deny: "Astra bridge: unsupported request path" }
    const session = await $.session.id()
    const agentId = e.init.headers?.["x-claude-code-agent-id"]
    const key = loopKey(session, agentId)
    const step = fallback.astraStep.get(key)
    const side = messages && !step
    if (side && await fallback.limit($)) {
      const rewritten = rewrite(e, next, true)
      if (rewritten) return rewritten
    }

    const socket = await socketPath($)
    if (!socket) return { deny: "Astra bridge: XDG_RUNTIME_DIR is not set." }
    const headers = {
      ...e.init.headers,
      "x-astra-cache-key": await cacheKey($, session, agentId),
      "x-astra-loop-key": key
    }
    if (/"stream":false\}\s*$/.test(body)) headers["x-astra-detach"] = "1"
    const result = await next({ url: "http://astra.local" + pathname + search, init: { ...e.init, socketPath: socket, headers } })
    const reply = result.value?.headers
    if (!reply) return result
    const gateway = reply["x-astra-version"]
    if (gateway && gateway !== version && !notified) {
      notified = true
      $.ui.log(`Astra bridge version mismatch: plugin ${version}, gateway ${gateway}.`)
    }
    const hit = await fallback.observe($, reply, step)
    if (hit && side) return rewrite(e, next, true) ?? result
    return result
  }).catch(gate)
}
