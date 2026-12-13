# Handoff: Codex models inside Claude Code

Status 2026-12-13: research done, plan approved in principle, no code written yet. Waiting for the owner's "başla".

## Goal
Add GPT-6.3 Astra (ChatGPT subscription, via Codex backend) to Claude Code's `/model` picker next to Opus and Fable, including native audio and video understanding.

## Decided
- Local proxy set as `ANTHROPIC_BASE_URL`. `claude-*` requests pass to api.anthropic.com byte for byte (Claude subscription login stays active; gateway must forward `Authorization` and `anthropic-beta`). `gpt-*` requests are translated Anthropic Messages ⇄ Responses and sent to `https://chatgpt.com/backend-api/codex/responses` with the ChatGPT login in `~/.codex/auth.json` (auth_mode chatgpt, no API key), with token refresh.
- Language Go; repo `~/code/claude-codex-proxy`. Only Astra for now (Sol later, one picker row).
- Picker: `modelPicker` row in `~/.claude/settings.json` (back up first). Top-level `autoCompactWindow: 750000` already applies to every model; the proxy must report Astra's window above 750K (Codex allows up to 872K).
- Proxy must answer Claude Code's model-ID confirmation (v2.1.268+) for `gpt-6.3-astra`, so a subagent defined with `model: gpt-6.3-astra` (e.g. `~/.claude/agents/astra.md`) works from an Opus session. The Agent tool's per-call `model` only takes aliases.
- Effort → `reasoning.effort`; OpenAI encrypted reasoning carried in the thinking block `signature` so it round-trips.

## Media
Claude Code cannot send audio/video blocks. A bundled MCP tool (`listen(path)`, `watch(path)`) returns a marker; the proxy expands it for GPT requests.
- Audio: inline `input_audio` data URL (wav/mp3/m4a/webm/ogg, 50 MB, 20 min, as Codex does), larger via file upload + `file_id`.
- Video, in order: (1) `video_read` with `execution: "server"` on a file uploaded through the subscription file API; (2) `execution: "client"`, proxy answers `video_metadata_call` / `video_read_call` with ffmpeg frames + wav; (3) fallback: frames as `input_image` + audio as `input_audio`.
- Subscription file upload (from codex-rs/codex-api/src/files.rs): `POST {backend}/files` {file_name, file_size, use_case:"codex"} → `file_id` + `upload_url`; `PUT` blob (Azure); `POST /backend-api/files/{file_id}/uploaded`. Limit 512 MB.

## Phases (test first each)
1. Probe the real backend: text, `input_audio`, video server mode, video client mode. Pick the video path.
2. Proxy skeleton: passthrough, routing, `count_tokens`, model list/validation.
3. Translation: text, images, tools, tool results, thinking, streaming, errors/429.
4. Media: MCP tool, audio, chosen video path.
5. Wire-up: settings backup, `modelPicker`, `ANTHROPIC_BASE_URL`, systemd user service, optional astra subagent.
6. Verify in a real Claude Code session: Opus → Astra → Opus, a tool-using coding task, an mp3 and an mp4 question, a long session past compaction; fresh review.

## Reuse
- Codex account/stream/errors/refresh (Go, tested): `~/code/dating-platform-wt/ai-next/apps/ai-responder/internal/providers/compat/codex*.go`, `codex_account.go` (branch feat/ai-compat-provider).
- Smaller Go client with headers (originator codex_cli_rs, chatgpt-account-id): `~/code/trade/app/llm/codex/client.go`.
- Reverse direction proxy (Responses ⇄ Messages, TS/Bun): `~/code/codex-anthropic-proxy`.
- Codex source: github.com/openai/codex (Apache-2.0), `codex-rs/protocol/src/models.rs` (ContentItem, InputAudio), `codex-rs/user-input/src/local_media.rs`, `codex-rs/core/src/session/file_audio.rs`.

## Sources
- Claude Code: code.claude.com/docs/en/model-config (custom model option, window), settings-reference#modelpicker, llm-gateway, llm-gateway-protocol, sub-agents#choose-a-model.
- OpenAI: developers.openai.com/api/docs/models/gpt-6.3-astra, guides/audio-understanding, guides/tools-video-understanding; learn.chatgpt.com/docs/models.
- Codex desktop 26.1209 RE notes: `~/Documents/bi-baska-notes/codex-desktop-re-26.1209/notes/video-findings.md` (no video path in desktop or bundled codex 0.177.4; backend takes inline `audio_url`).

## Open
- Whether the subscription backend accepts `video_read` (server or client) and an uploaded `file_id`: unknown until phase 1.
- Using ChatGPT subscription OAuth outside Codex may conflict with OpenAI terms; owner informed.
