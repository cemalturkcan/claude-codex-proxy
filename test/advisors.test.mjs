import assert from "node:assert/strict"
import test from "node:test"
import { advisorsFor, configure } from "../plugin/hooks/advisors.js"

function session(model, store = new Map()) {
  const $ = { session: { model: async () => model }, store }
  return { $, run: args => configure($, { command: "advisors", args }) }
}

for (const [model, advisors] of [
  ["gpt-6.3-astra", ["opus","fable"]],
  ["claude-opus-5-5[1m]", ["astra","fable"]],
  ["claude-fable-5-2", ["astra","opus"]],
  ["sonnet", []]
]) {
  test(`chooses default advisors for ${model}`, async () => {
    assert.deepEqual(await advisorsFor(session(model).$, model), advisors)
  })
}

test("shows all preferences and examples for the active model", async () => {
  const { run } = session("opus")
  await run("off")
  const { text } = await run("")
  assert.match(text, /opus → off.*fable → astra, opus.*astra → opus, fable.*\/advisors astra fable.*\/advisors off/s)
})

test("applies two advisors immediately in the requested order", async () => {
  const { $, run } = session("claude-opus-5-5")
  await run("  claude-fable-5-2   gpt-6.3-astra ")
  assert.deepEqual(await advisorsFor($, "opus"), ["fable", "astra"])
})

test("disabling one model preserves another model's saved advisors across sessions", async () => {
  const store = new Map()
  await session("fable", store).run("opus")
  await session("opus", store).run("off")
  const { $ } = session("claude-fable-5-2", store)
  assert.deepEqual(await advisorsFor($, "claude-fable-5-2"), ["opus"])
})

test("off persists across sessions for the same model", async () => {
  const store = new Map()
  await session("astra", store).run("off")
  assert.deepEqual(await advisorsFor(session("astra", store).$, "gpt-6.3-astra"), [])
})

for (const [args, error] of [
  ["astra claude-opus-5-5", /itself/],
  ["astra gpt-6.3-astra", /twice/],
  ["astra sonnet", /Unknown/],
  ["off astra", /Unknown/]
]) {
  test(`rejects "${args}" and keeps the previous advisors`, async () => {
    const { $, run } = session("opus")
    await run("fable")
    assert.match((await run(args)).text, error)
    assert.deepEqual(await advisorsFor($, "opus"), ["fable"])
  })
}

test("shows existing preferences even when the current model has no advisors", async () => {
  const { run } = session("sonnet")
  assert.match((await run("")).text, /opus → astra.*Switch to/s)
})

test("asks to switch models before configuring unsupported models", async () => {
  const { run } = session("sonnet")
  assert.match((await run("astra")).text, /Switch to/)
})

test("a rejected store read falls back to the default advisors", async () => {
  const { $ } = session("opus", { get: async () => { throw new Error("locked") } })
  assert.deepEqual(await advisorsFor($, "opus"), ["astra", "fable"])
})

test("a rejected store write reports that nothing was saved", async () => {
  const { run } = session("opus", { get: async () => undefined, set: async () => { throw new Error("locked") } })
  assert.deepEqual(await run("fable"), { text: "Advisors could not be saved." })
})
