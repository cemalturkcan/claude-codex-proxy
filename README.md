# claude-codex-proxy

Use GPT-6.3 Astra in Claude Code, alongside Opus and Fable.

I wanted to switch models halfway through a task without starting a new chat or explaining the codebase twice. Claude Code keeps the conversation, runs the tools and handles permissions. Astra can pick up where Claude left off.

## What works

- Switch models with `/model`, or give a subagent a different model. For example, have Astra implement a change and Opus review the diff.
- Give Astra screenshots, audio recordings and videos. `listen` sends audio. `watch` sends timestamped frames and the soundtrack, not the raw video.
- Choose which models to ask for a second opinion with `/advisors`. Advisors see the conversation and past tool results but can't open files or run commands.

The bridge supports fixed reasoning effort from `low` to `max`.
