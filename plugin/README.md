# Astra in Claude Code

This local Claude Code mod handles GPT-6.3 Astra turns through the local Codex gateway. It forwards the active conversation, system prompt and available tools to the gateway when Astra is selected. Claude models continue through Claude Code's normal connection.

Start with Opus 5.5 or Fable 5.2 for Code Mode. In `/model`, highlight GPT-6.3 Astra and press `s` to keep the startup default. Pressing Enter saves the selected model for future sessions. Starting directly on Astra uses ordinary tools.

Claude Code owns tool execution and permissions. Server-side auto permission review requires Anthropic support.

The local gateway must be running at 127.0.0.1:18463. Requests over the Claude mod HTTP body limit use the system curl executable with the request on standard input. Audio and video tools require the astra-media MCP server. Video is provided as sampled frames and audio.

## Independent advisors

The main model decides when to call the advisor tool. Each selected reviewer receives a copy of the visible conversation, tool results, current project context and the question. The reviewers run in parallel at high effort. They cannot call tools or see each other's current reply. Their answers are labeled by model.

| Main model | Default advisors |
| --- | --- |
| Opus | Astra, Fable |
| Astra | Opus, Fable |
| Fable | Astra, Opus |

Run `/advisors` to see the selections. On Opus, `/advisors astra` selects only Astra, `/advisors astra fable` selects both, and `/advisors off` turns off consultations for Opus. Changes apply to the next call and persist across sessions. The built-in `/advisor` command is separate. Leave it off to avoid duplicate consultations.

Astra calls use the local Codex gateway. Opus and Fable calls use the current Claude Code client and count toward its usage. Claude Code limits advisor messages to 3.5 MiB. If a provider cannot answer, its entry reports the failure and any other answer remains available.
