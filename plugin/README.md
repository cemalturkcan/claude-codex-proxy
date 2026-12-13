# Astra in Claude Code

Select GPT-6.3 Astra in `/model`. Press `s` for this session only. Enter saves the model for future sessions. Installation leaves your startup model and effort alone. Restart open Claude Code sessions after upgrading: they keep the previous plugin.

**Code Mode is decided at startup.** Start on a supported Claude model such as Opus 5.5, then switch to Astra. Claude Code supplies REPL and Poll with their own descriptions. Starting directly on Astra selects ordinary tools for the session.

## Routing

Claude Code builds the requests, streams the replies, handles retries and compaction, and owns tool execution and permissions. The `http.fetch` hook sends the engine's Astra messages and token counts to the local Codex gateway over `$XDG_RUNTIME_DIR/claude-codex-proxy/gateway.sock`. Set `ASTRA_GATEWAY_SOCKET` to use a separate socket for live checks. Check the gateway with `systemctl --user status claude-codex-proxy`. Audio and video tools require the astra-media MCP server.

Claude requests keep their original destination. The hook strips Astra reasoning carriers and unsigned thinking before sending history to Claude; a request with none goes out byte for byte. **If the plugin fails to load or an organization guard hides engine requests from it, the picker still lists Astra.** In that case the engine sends the Astra request to Anthropic, including history and carriers, and Anthropic rejects the unknown model.

When any plugin hooks `http.fetch`, every plugin's `$.http.stream` response arrives in one piece. The engine's own model responses still stream.

## Usage limits

On an Astra usage limit the bridge switches to Opus 5.5 without changing your selected model or effort. The status line shows the local reset time. If content already appeared, the current step shows the native error, a notice asks you to send your message again, and the next step uses Opus. After a mid-turn switch, Opus runs the rest of that turn without thinking because the API does not allow toggling it mid-turn. Compaction also uses Opus while limited.

The main loop returns to Astra on the first user message after reset, never in the middle of a tool loop or on a background notification. The limit is shared across sessions. Signing in to a different Codex account can leave the old limit in effect until reset because the bridge learns the account hash from gateway replies.

To retry Astra early, close the affected sessions, delete the plugin store entry `limitedUntil/<account hash>` for the hash in `astraAccount`, restart the gateway with `systemctl --user restart claude-codex-proxy`, then reopen Claude Code and submit a message. This clears the local record, not the provider's limit.

## Independent advisors

The main model decides when to call the advisor tool. Each selected reviewer receives a copy of the visible conversation, tool results, current project context and the question. The reviewers run in parallel at high effort. They cannot call tools or see each other's current reply. Their answers are labeled by model.

| Main model | Default advisors |
| --- | --- |
| Opus | Astra, Fable |
| Astra | Opus, Fable |
| Fable | Astra, Opus |

Run `/advisors` to see the selections. On Opus, `/advisors astra` selects only Astra, `/advisors astra fable` selects both, and `/advisors off` turns off consultations for Opus. Changes apply to the next call and persist across sessions. The built-in `/advisor` command is separate. Leave it off to avoid duplicate consultations.

Opus and Fable use the Claude Code client and count toward Claude usage. Their advisor messages are limited to 3.5 MiB. Astra uses `curl` from `PATH` over the gateway's Unix socket with the request on standard input, so that limit does not apply. A consultation that takes longer than 20 minutes fails. Cancelling the consultation stops the child process. A limited Astra advisor reports its reset time instead of switching models. If one advisor fails, the other answer remains available.
