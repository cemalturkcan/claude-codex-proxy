import { astra, opus, loopKey, astraStep, limit, observe } from "./fallback.js"

const version = "dev"
const denied = { deny: "Astra bridge failed before sending; nothing was sent. Check `systemctl --user status claude-codex-proxy`." }
const head = /^\{"model":"([^"]+)"/
const conversationHead = /^\{"model":"[^"]+","messages":\[/
const carrier = '"signature":"astra1.'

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

function occurrences(text, part) {
  let count = 0
  for (let at = text.indexOf(part); at !== -1; at = text.indexOf(part, at + part.length)) count++
  return count
}

function mayCarry(body) {
  return body.includes(carrier) || body.includes('"signature":""') ||
    occurrences(body, '"type":"thinking"') > occurrences(body, '"signature":')
}

function rewrite(e, next, side) {
  let body
  let removed = side
  try {
    const data = JSON.parse(e.init.body)
    if (side) {
      if (data.thread?.type === "continue") return
      data.model = opus
      delete data.thread
    }
    for (const message of data.messages ?? []) {
      if (typeof message.content === "string") continue
      const kept = message.content.filter(({ type, signature }) => {
        if (type === "thinking") return !side && signature && !signature.startsWith("astra1.")
        return !side || type !== "redacted_thinking"
      })
      if (kept.length < message.content.length) removed = true
      if (message.role === "assistant" && !kept.length) kept.push({ type: "text", text: "[no content]" })
      message.content = kept
    }
    if (removed) body = JSON.stringify(data)
  } catch {
    return denied
  }
  return removed ? next({ ...e, init: { ...e.init, body } }) : next(e)
}

function stepRequest(step, body) {
  if (body.includes('"thread":{"type":"continue"')) return true
  if (!conversationHead.test(body)) return false
  const end = body.indexOf('"role":"assistant"')
  const conversation = body.slice(0, Math.min(end === -1 ? body.length : end, 4096))
  step.conversation ??= conversation
  return step.conversation === conversation
}

function gate($, e, next) {
  if (next.called || next.origin.plugin !== "engine") return next(e)
  const body = e.init?.body
  if (typeof body === "string" && head.exec(body)?.[1].startsWith("claude-") && !body.includes(carrier)) return next(e)
  return denied
}

const agents = new Map()
let notified = false

export function reset() {
  agents.clear()
  notified = false
}

async function cacheKey($, session, id) {
  let lookedUp = false
  while (id) {
    if (!agents.has(id) && !lookedUp) {
      for (const agent of await $.agent.list()) {
        if (!agents.has(agent.id)) agents.set(agent.id, { fork: agent.type === "fork", parentAgentId: agent.parentId, session })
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

export function forgetAgent(id) {
  agents.delete(id)
}

export function forgetSession(session) {
  for (const [id, agent] of agents) {
    if (agent.session === session) agents.delete(id)
  }
}

export function register(on) {
  on("agent.spawn", async ($, e, next) => {
    const session = await $.session.id()
    const result = await next(e)
    if (result.agentId) agents.set(result.agentId, { fork: e.fork, parentAgentId: e.parentAgentId, session })
    return result
  })

  on("http.fetch", async ($, e, next) => {
    const body = e.init?.body
    if (next.origin.plugin !== "engine" || !body) return next(e)
    if (typeof body !== "string") return denied
    const model = modelOf(body)
    if (model !== astra) {
      if (!model && body.includes(astra)) return denied
      return mayCarry(body) ? rewrite(e, next, false) : next(e)
    }

    const { pathname, search } = new URL(e.url)
    const messages = pathname === "/v1/messages"
    if (!messages && pathname !== "/v1/messages/count_tokens") return { deny: "Astra bridge: unsupported request path" }
    const session = await $.session.id()
    const agentId = e.init.headers?.["x-claude-code-agent-id"]
    const key = loopKey(session, agentId)
    const flight = astraStep.get(key)
    const step = messages && flight && stepRequest(flight, body) ? flight : undefined
    const side = messages && !step
    if (side && await limit($)) {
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
    const hit = await observe($, reply, step)
    if (hit && side) return rewrite(e, next, true) ?? result
    return result
  }).catch(gate)
}
