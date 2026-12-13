# Astra in Claude Code

This local Claude Code mod handles GPT-6.3 Astra turns through the local Codex gateway. It forwards the active conversation, system prompt and available tools to the gateway when Astra is selected. Claude models continue through Claude Code's normal connection.

Start with Opus 5.5 or Fable 5.2 for Code Mode. In `/model`, highlight GPT-6.3 Astra and press `s` to keep the startup default. Pressing Enter saves the selected model for future sessions. Starting directly on Astra uses ordinary tools.

The built-in Advisor and server-side auto permission review require Anthropic support. The mod cannot supply those services. Claude Code continues to own tool execution and permissions. Use the Astra subagent for an explicit second opinion.

The local gateway must be running at 127.0.0.1:18463. Requests over the Claude mod HTTP body limit use the system curl executable with the request on standard input. Audio and video tools require the astra-media MCP server. Video is provided as sampled frames and audio.
