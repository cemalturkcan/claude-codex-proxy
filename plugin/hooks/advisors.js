const defaults = { opus: ["astra", "fable"], fable: ["astra", "opus"], astra: ["opus", "fable"] }
const models = Object.keys(defaults)

export function alias(model) {
  const id = model.toLowerCase().replace(/\[1m\]$/, "")
  if (models.includes(id)) return id
  if (id === "gpt-6.3-astra") return "astra"
  return /^claude-(opus|fable)(?:-\d+)+$/.exec(id)?.[1]
}

export async function advisorsFor($, mainModel) {
  const main = alias(mainModel)
  if (!main) return []
  let saved
  try {
    saved = await $.store.get(`advisors.${main}`)
  } catch {}
  return saved ?? defaults[main]
}

function summary(main, advisors) {
  return `${main} → ${advisors.join(", ") || "off"}`
}

export async function configure($, { args }) {
  const main = alias(await $.session.model())
  const switchModel = "Switch to opus, fable or astra to configure advisors."
  const input = args.trim().toLowerCase()
  if (!input) {
    const rows = await Promise.all(models.map(async model => summary(model, await advisorsFor($, model))))
    const [first, second] = models.filter(model => model !== main).sort()
    rows.push(main ? `For ${main}, use /advisors ${first}, /advisors ${first} ${second} or /advisors off.` : switchModel)
    return { text: rows.join("\n") }
  }

  if (!main) return { text: switchModel }
  const advisors = input === "off" ? [] : input.split(/\s+/).map(alias)
  if (advisors.includes(undefined)) return { text: "Unknown advisor. Use astra, opus, fable or off." }
  if (advisors.includes(main)) return { text: `${main} cannot advise itself.` }
  if (new Set(advisors).size !== advisors.length) return { text: "An advisor cannot be listed twice." }
  try {
    await $.store.set(`advisors.${main}`, advisors)
  } catch {
    return { text: "Advisors could not be saved." }
  }
  return { text: summary(main, advisors) }
}
