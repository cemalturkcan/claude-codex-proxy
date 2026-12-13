export const advisorName = "mcp__astra-bridge__advisor"
export const advisorSchema = {
  type: "object",
  properties: { question: { type: "string" } },
  required: ["question"],
  additionalProperties: false
}
export const advisorDescription = "Get independent read-only advice on a difficult decision, a persistent failure, or an important plan. Use when a second opinion would help. Ask a focused question. Configured advisors receive the current conversation, project instructions and tool results."
export const advisorCode = `The advisor tool is available inside REPL. ${advisorDescription} Use one call for all selected reviewers: self.log(await globalThis["${advisorName}"]({question:"..."}))`
