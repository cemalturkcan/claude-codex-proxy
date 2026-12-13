const string = { type: "string" }
const number = { type: "number" }
const boolean = { type: "boolean" }
const strings = array(string)
const object = { type: "object", additionalProperties: true }

function array(items) {
  return { type: "array", items }
}

function choice(...values) {
  return { type: "string", enum: values }
}

function schema(required = {}, optional = {}) {
  return {
    type: "object",
    properties: { ...required, ...optional },
    required: Object.keys(required),
    additionalProperties: false
  }
}

const media = schema({ path: { type: "string", description: "Local media file path" } })
export const advisorName = "mcp__astra-bridge__advisor"
export const advisorSchema = schema({ question: string })
export const advisorDescription = "Get independent read-only advice on a difficult decision, a persistent failure, or an important plan. Use when a second opinion would help. Ask a focused question. Configured advisors receive the current conversation, project instructions and tool results."
export const advisorCode = `The advisor tool is available inside REPL. ${advisorDescription} Use one call for all selected reviewers: self.log(await globalThis["${advisorName}"]({question:"..."}))`
const schemas = {
  [advisorName]: advisorSchema,
  Read: schema({ file_path: string }, { offset: number, limit: number, pages: string, allow_large: boolean }),
  Edit: schema({ file_path: string, old_string: string, new_string: string }, { replace_all: boolean }),
  Write: schema({ file_path: string, content: string }),
  Glob: schema({ pattern: string }, { path: string }),
  Grep: schema({ pattern: string }, {
    path: string, glob: string, type: string, output_mode: choice("content", "files_with_matches", "count"),
    "-i": boolean, "-o": boolean, "-n": boolean, "-A": number, "-B": number, "-C": number,
    context: number, head_limit: number, offset: number, multiline: boolean
  }),
  Bash: schema({ command: string }, {
    timeout: number, description: string, run_in_background: boolean, dangerouslyDisableSandbox: boolean
  }),
  Agent: schema({ description: string, prompt: string }, {
    subagent_type: string, name: string, isolation: choice("worktree", "remote"),
    model: choice("sonnet", "opus", "haiku", "fable"), effort: choice("low", "medium", "high", "xhigh", "max")
  }),
  NotebookEdit: schema({ notebook_path: string, new_source: string }, {
    cell_id: string, cell_type: choice("code", "markdown"), edit_mode: choice("replace", "insert", "delete")
  }),
  AskUserQuestion: schema({
    questions: array(schema({
      question: string, header: string, options: array(schema({ label: string, description: string })), multiSelect: boolean
    }))
  }, { answers: object, annotations: object, metadata: schema({}, { source: string }) }),
  REPL: schema({ code: string }, { description: string, timeout: number }),
  Poll: schema(),
  Skill: schema({ skill: string }, { args: string }),
  ToolSearch: schema({ query: string }, { max_results: number }),
  WebFetch: schema({ url: string, prompt: string }, { offset: number }),
  WebSearch: schema({ query: string, mode: choice("standard", "extended") }, {
    allowed_domains: strings, blocked_domains: strings
  }),
  TaskCreate: schema({ subject: string, description: string }, { activeForm: string, metadata: object }),
  TaskGet: schema({ taskId: string }),
  TaskList: schema(),
  TaskStop: schema({ task_id: string }),
  TaskUpdate: schema({ taskId: string }, {
    subject: string, description: string, activeForm: string, owner: string, metadata: object,
    status: choice("pending", "in_progress", "completed", "deleted"), addBlocks: strings, addBlockedBy: strings
  }),
  ListMcpResourcesTool: schema({}, { server: string }),
  ReadMcpResourceTool: schema({ server: string, uri: string }),
  ReadMcpResourceDirTool: schema({ server: string, uri: string }),
  WaitForMcpServers: schema({}, { servers: strings }),
  "mcp__astra-media__listen": media,
  "mcp__astra-media__watch": media
}

function replDescription(description, tools) {
  const lines = [
    description,
    "Run JavaScript with top-level await. State persists across calls. Call available tools as globals and print results with self.log().",
    'Use self.log(await Read({file_path: "/path/to/file"})) or self.log(await Bash({command: "pwd"})).',
    "Use searchTools and describeTool to discover available tools and their inputs."
  ]
  for (const { name, description } of tools) {
    if (schemas[name] === media) lines.push(`${description} self.log(await globalThis["${name}"]({path:"/absolute/path"}))`)
    if (name === advisorName) lines.push(advisorCode)
    if (name === "Agent") lines.push("Delegate with await Agent({description, prompt}) when requested.")
  }
  return lines.join("\n")
}

export async function availableTools($, e) {
  const tools = await $.tool.list()
  const offered = tools.some(tool => tool.name === "REPL")
    ? tools.filter(tool => tool.name === "REPL" || tool.name === "Poll")
    : tools
  return offered.map(({ name, description, inputSchema }) => ({
    name,
    description: name === "REPL" ? replDescription(description, tools) : description,
    input_schema: inputSchema ?? (Object.hasOwn(schemas, name) ? schemas[name] : object)
  }))
}
