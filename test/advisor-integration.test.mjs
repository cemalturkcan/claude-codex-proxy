import test from "node:test"
import assert from "node:assert/strict"
import { register } from "../plugin/hooks/index.js"
import { availableTools } from "../plugin/hooks/tools.js"

const tool = "mcp__astra-bridge__advisor"
const signal = new AbortController().signal

async function harness(model = "gpt-6.3-astra") {
  const hooks = []
  const calls = []
  const preferences = new Map()
  const tools = []
  const commands = []
  const $ = {
    command: { register: async spec => commands.push(spec.name) },
    tool: {
      register: async spec => {
        tools.push(spec)
        return { tool }
      },
      list: async () => []
    },
    store: { get: async key => preferences.get(key), set: async (key,value) => preferences.set(key,value) },
    session: {
      model: async () => model,
      messages: async () => [{role:"user",content:[{type:"text",text:"Review the change."}]}]
    },
    prompt: { compose: async () => ({sections:[{text:"Project instructions"}]}) },
    model: {
      complete: async req => {
        calls.push(req)
        return {isAnswered:true, text:"Independent assessment", model:req.model}
      }
    }
  }
  register((event,match,handle) => {
    if (!handle) {handle=match;match={}}
    hooks.push({event,match,handle})
    return {catch(){}}
  })
  const run = async (event, input={}, base={}) => {
    const matching = hooks.filter(h => h.event===event && Object.entries(h.match).every(([key,value])=>input[key]===value))
    const go = (i,e) => matching[i] ? matching[i].handle($,e,Object.assign(next=>go(i+1,next),{signal})) : Promise.resolve(base)
    return go(0,input)
  }
  await run("session.start")
  return { tools, calls, commands, run, $ }
}

test("registers a non-deferred read-only advisor with a required question",async()=>{
  const {tools}=await harness()
  const spec=tools.find(t=>t.name==="advisor")
  assert.ok(spec)
  assert.deepEqual(spec.inputSchema.required,["question"])
  assert.equal(spec.isDeferred,false)
  assert.equal(spec.isReadOnly,true)
})

test("the approved call returns an independent opinion to the main model",async()=>{
  const {run}=await harness()
  await run("command.run",{command:"advisors",args:"opus"})
  const output=await run("tool.run",{tool,question:"Is this correct?"})
  assert.match(output.result,/Independent assessment/)
})

test("an empty question gets a tool error",async()=>{
  const {run}=await harness()
  const result=await run("tool.run",{tool,question:" "})
  assert.match(result.deny,/question/i)
})

test("off takes effect before the next consultation",async()=>{
  const {run,calls}=await harness()
  await run("command.run",{command:"advisors",args:"off"})
  await run("tool.run",{tool,question:"Review?"})
  assert.deepEqual(calls,[])
})

test("Code Mode can discover the advisor and call it through the REPL",async()=>{
  const { $ }=await harness()
  $.tool.list=async()=>[{name:"REPL",description:"Run JS"},{name:tool,description:"Advice"}]
  const [repl]=await availableTools($,{})
  assert.ok(repl.description.includes('globalThis["'+tool+'"]'))
})

test("registers /advisors on startup",async()=>{
  const {commands}=await harness()
  assert.deepEqual(commands,["advisors"])
})

test("Claude sees the advisor entry point in Code Mode", async () => {
  const {run,$}=await harness("claude-opus-5-5")
  $.tool.list=async()=>[{name:tool},{name:"REPL"}]
  const section={id:"intro",text:"Existing prompt",scope:"shared"}
  const result=await run("prompt.compose",{model:"claude-opus-5-5",tools:["REPL"]},{sections:[section]})
  assert.deepEqual(result.sections[0],section)
  assert.match(result.sections.at(-1).text,/globalThis\["mcp__astra-bridge__advisor"\]/)
})

test("Code Mode leaves a disabled advisor out of the prompt", async () => {
  const {run,$}=await harness("claude-opus-5-5")
  $.tool.list=async()=>[{name:tool},{name:"REPL"}]
  await run("command.run",{command:"advisors",args:"off"})
  const result=await run("prompt.compose",{model:"claude-opus-5-5",tools:["REPL"]},{sections:[]})
  assert.deepEqual(result.sections,[])
})
