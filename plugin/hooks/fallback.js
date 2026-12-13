export const astra = "gpt-6.3-astra"
export const opus = "claude-opus-5-5"

export function loopKey(session, agentId) {
  return agentId === undefined ? session : `${session}/${agentId}`
}

export function localTime(date) {
  return date.toTimeString().slice(0, 5)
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

export function register(on) {
  let account
  const limitedUntil = new Map()
  const astraStep = new Map()
  const pendingSubmit = new Map()
  const userTurn = new Map()
  const turns = new Map()
  const onFallback = new Map()

  async function limit($) {
    account ??= await $.store.get("astraAccount")
    if (!account) return
    const id = account
    const stored = await $.store.get(`limitedUntil/${id}`)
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

  async function observe($, headers, step) {
    const id = headers["x-astra-account"]
    const reset = Number(headers["x-astra-limit-reset"])
    const changed = id && id !== account
    if (changed) account = id
    const hit = Number.isSafeInteger(reset) && reset > 0
    if (hit) {
      if (step) step.limitHit = new Date(reset * 1000)
      if (account) {
        limitedUntil.set(account, reset)
        await persist($, `limitedUntil/${account}`, reset)
      }
    }
    if (changed) await persist($, "astraAccount", id)
    if (hit || changed) await status($)
    return hit
  }

  on("prompt.submit", async ($, e, next) => {
    await status($)
    if (e.isMeta || !["composer", "bridge", "sdk"].includes(e.origin.kind)) return next(e)
    const session = await $.session.id()
    const pending = { text: e.text, idle: e.turnId === undefined }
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
      if (pending && (pending.idle || pending.text === e.text)) {
        userTurn.set(session, e.turnId)
        pendingSubmit.delete(session)
      } else {
        userTurn.delete(session)
      }
    }
    return next(e)
  })

  async function mark($, key, turn, fallback) {
    turn.model = fallback ? opus : astra
    onFallback.set(key, fallback)
    await persist($, turn.storeKey, fallback || undefined)
  }

  async function choose($, e, session, key) {
    const previous = turns.get(key)
    if (previous?.id === e.turnId) return previous
    const turn = { id: e.turnId, model: astra, storeKey: `onFallback/${session}/${key}` }
    const fallback = onFallback.get(key) ?? await $.store.get(turn.storeKey)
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
      if (started) return result
      $.ui.log(`Astra usage limit reached. Using Opus until ${localTime(step.limitHit)}.`)
    } finally {
      astraStep.delete(key)
    }
    return yield* next({ ...e, model: opus })
  })

  return { astraStep, observe, limit }
}
