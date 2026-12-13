import { register as registerFallback, finishTurn, endSession } from "./fallback.js"
import { register as registerRoute, forgetAgent, forgetSession } from "./route.js"
import { configure, advisorsFor } from "./advisors.js"
import { consult } from "./advice.js"
import { ask } from "./provider.js"
import { advisorCode, advisorName, advisorSchema, advisorDescription } from "./tools.js"

async function runAdvisor($, e, next) {
  if (typeof e.question !== "string" || !e.question.trim()) {
    return { deny: "Ask a specific question for the advisor." }
  }
  const model = e.agentId
    ? (await $.agent.list()).find(agent => agent.id === e.agentId)?.model
    : await $.session.model()
  if (!model) return { deny: "Cannot identify the requesting model." }
  const advisors = await advisorsFor($, model)
  if (!advisors.length) return { result: "Advisors are off for this model." }
  const context = { model, agentId: e.agentId, question: e.question.trim() }
  const result = await consult($, context, advisors, (alias, request, signal) => ask($, alias, request, signal), next.signal)
  return { result }
}

export function register(on) {
  registerFallback(on)
  registerRoute(on)
  on("turn.complete", async ($, e, next) => {
    if (e.agentId !== undefined) forgetAgent(e.agentId)
    await finishTurn($, e)
    return next(e)
  })
  on("session.end", async ($, e, next) => {
    forgetSession(e.sessionId)
    await endSession($, e.sessionId)
    return next(e)
  })
  on("prompt.compose", async ($, e, next) => {
    const prompt = await next(e)
    if (!e.tools.includes("REPL") || !(await advisorsFor($, e.model)).length) return prompt
    const tools = await $.tool.list()
    if (!tools.some(t => t.name === advisorName)) return prompt
    const section = { id: "astra-bridge:advisor", scope: "session", text: advisorCode }
    return { sections: [...prompt.sections, section] }
  })
  on("command.run", { command: "advisors" }, configure)
  on("session.start", async ($, e, next) => {
    await $.command.register({
      name: "advisors",
      description: "Show advisors or change them for the current model.",
      argumentHint: "[model ... | off]",
      immediate: true
    })
    await $.tool.register({
      name: "advisor",
      title: "Advisor",
      description: advisorDescription,
      inputSchema: advisorSchema,
      isDeferred: false,
      isReadOnly: true,
      isConcurrencySafe: true
    })
    return next(e)
  })
  on("tool.run", { tool: advisorName }, runAdvisor)
    .catch(() => ({ deny: "The advisor could not complete this consultation." }))
}
