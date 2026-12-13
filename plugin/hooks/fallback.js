export const astra = "gpt-6.3-astra"
export const opus = "claude-opus-5-5"

export function loopKey(session, agentId) {
  return agentId === undefined ? session : `${session}/${agentId}`
}

export function localTime(date) {
  return date.toTimeString().slice(0, 5)
}

async function read($, key) {
  try {
    return await $.store.get(key)
  } catch {}
}

async function storedKeys($) {
  try {
    return await $.store.keys()
  } catch {
    return []
  }
}

async function persist($, key, value) {
  try {
    if (value === undefined) await $.store.delete(key)
    else await $.store.set(key, value)
  } catch {}
}

function hasContent(chunk) {
  return chunk.kind === "tool" || (chunk.kind === "text" || chunk.kind === "thinking") && chunk.text.length > 0
}

let account
const limitedUntil = new Map()
export const astraStep = new Map()
const pendingSubmit = new Map()
const userTurn = new Map()
const turns = new Map()
const onFallback = new Map()
const idleSubmitLifetime = 60000

export function reset() {
  account = undefined
  for (const map of [limitedUntil, astraStep, pendingSubmit, userTurn, turns, onFallback]) map.clear()
}

export async function limit($) {
  account ??= await read($, "astraAccount")
  if (!account) return
  const id = account
  const stored = await read($, `limitedUntil/${id}`)
  const until = Math.max(limitedUntil.get(id) ?? 0, stored ?? 0)
  if (until * 1000 > Date.now()) {
    limitedUntil.set(id, until)
    return new Date(until * 1000)
  }
}

async function status($) {
  const until = await limit($)
  $.ui.status(until && `Astra limit: on Opus until ${localTime(until)}`)
}

export async function observe($, headers, step) {
  const id = headers["x-astra-account"]
  const resetAt = Number(headers["x-astra-limit-reset"])
  const changed = id && id !== account
  if (changed) account = id
  const hit = Number.isSafeInteger(resetAt) && resetAt > 0
  if (hit) {
    if (step) step.limitHit = new Date(resetAt * 1000)
    if (account) {
      limitedUntil.set(account, resetAt)
      await persist($, `limitedUntil/${account}`, resetAt)
    }
  }
  if (changed) await persist($, "astraAccount", id)
  if (hit || changed) await status($)
  return hit
}

async function mark($, key, turn, fallback) {
  turn.model = fallback ? opus : astra
  onFallback.set(key, fallback)
  await persist($, turn.storeKey, fallback || undefined)
}

async function choose($, e, session, key) {
  const previous = turns.get(key)
  if (previous?.id === e.turnId) return previous
  const turn = { id: e.turnId, model: astra, storeKey: `onFallback/${session}/${key}` }
  const fallback = onFallback.get(key) ?? Boolean(await read($, turn.storeKey))
  onFallback.set(key, fallback)
  const main = e.agentId === undefined
  if (await limit($)) {
    await mark($, key, turn, true)
  } else if (fallback) {
    if (e.index > 0 || (main && userTurn.get(session) !== e.turnId)) {
      turn.model = opus
    } else {
      await mark($, key, turn, false)
      if (main) $.ui.log("Back on Astra.")
    }
  }
  turns.set(key, turn)
  return turn
}

export async function finishTurn($, { turnId, agentId }) {
  const session = await $.session.id()
  const key = loopKey(session, agentId)
  if (turns.get(key)?.id === turnId) turns.delete(key)
  if (userTurn.get(session) === turnId) userTurn.delete(session)
  if (agentId !== undefined) {
    if (onFallback.get(key)) await persist($, `onFallback/${session}/${key}`)
    onFallback.delete(key)
  }
}

export async function endSession($, session) {
  for (const map of [astraStep, turns, onFallback]) {
    for (const key of map.keys()) {
      if (key === session || key.startsWith(session + "/")) map.delete(key)
    }
  }
  pendingSubmit.delete(session)
  userTurn.delete(session)
  for (const key of await storedKeys($)) {
    if (key.startsWith(`onFallback/${session}/`)) await persist($, key)
  }
}

export function register(on) {
  on("prompt.submit", async ($, e, next) => {
    await status($)
    const idle = e.turnId === undefined
    if (!["composer", "bridge", "sdk"].includes(e.origin.kind)) {
      if (idle) {
        const session = await $.session.id()
        if (pendingSubmit.get(session)?.idle) pendingSubmit.delete(session)
      }
      return next(e)
    }
    if (e.isMeta) return next(e)
    const session = await $.session.id()
    const pending = { text: e.text, idle, at: Date.now() }
    pendingSubmit.set(session, pending)
    let result
    try {
      result = await next(e)
      return result
    } finally {
      if ((!result || result.drop !== undefined) && pendingSubmit.get(session) === pending) pendingSubmit.delete(session)
    }
  })

  on("turn.start", async ($, e, next) => {
    await status($)
    if (e.agentId === undefined) {
      const session = await $.session.id()
      const pending = pendingSubmit.get(session)
      if (pending?.idle && Date.now() - pending.at > idleSubmitLifetime) pendingSubmit.delete(session)
      else if (pending && (pending.idle || pending.text === e.text)) {
        userTurn.set(session, e.turnId)
        pendingSubmit.delete(session)
      }
    }
    return next(e)
  })

  on("turn.step", async function* ($, e, next) {
    if (e.model !== astra) return yield* next(e)
    const session = await $.session.id()
    const key = loopKey(session, e.agentId)
    const turn = await choose($, e, session, key)
    if (turn.model === opus) return yield* next({ ...e, model: opus })

    const step = {}
    astraStep.set(key, step)
    try {
      const stream = next(e)
      const held = []
      let part = await stream.next()
      while (!part.done && !hasContent(part.value)) {
        held.push(part.value)
        part = await stream.next()
      }
      const started = !part.done
      if (started) {
        yield* held
        yield part.value
      }
      const result = started ? yield* stream : part.value
      if (result.stopReason !== null || next.signal.aborted || !step.limitHit) {
        if (!started) yield* held
        return result
      }
      await mark($, key, turn, true)
      const notice = `Astra usage limit reached. Using Opus until ${localTime(step.limitHit)}.`
      if (started) {
        $.ui.log(notice + " Send your message again.")
        return result
      }
      $.ui.log(notice)
    } finally {
      astraStep.delete(key)
    }
    return yield* next({ ...e, model: opus })
  })
}
