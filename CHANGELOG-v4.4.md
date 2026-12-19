# MCPTracker 4.4.0: Claude in AI dispatch

Adds Claude to the AI dispatch box so it can carry out tasks on this device, with every command behind your approval. All v4.3 security fixes (G1–G14) are unchanged and their tests still pass.

## What's new

| Change | Where |
|---|---|
| New provider **Claude Code (runs tasks here)** (`claude`): runs the `claude` CLI already signed in on this device (`claude -p`, stream-json). Works with a Pro/Max plan, no API key. | `claude.go`, `ai.go` |
| New provider **Claude API (runs tasks here)** (`claude-api`): Anthropic Go SDK, model `claude-opus-5-5`, one `run_command` tool, agent loop run by MCPTracker. Server-side refusal fallback (`fallbacks: "default"`) is on. | `claude.go` |
| **Command approval.** Claude Code gets two hooks (`mcptracker claude-approve`): `PreToolUse` for Bash, PowerShell, Write, Edit, MultiEdit, NotebookEdit and WebFetch, which runs before Claude Code's own permission rules, and `PermissionRequest` for anything else that would prompt. Each one becomes a card in the dashboard's consent dock with the exact command or file change. | `claude.go`, `web/index.html` |
| **Fails closed.** Deny, no answer within `CLAUDE_APPROVAL_TIMEOUT_SECONDS`, server unreachable, bad answer or a crashed hook (`onFailure: "block"`) all mean the step does not run. `NLIP_CONSENT_MODE=auto_approve` does not apply to commands. | `claude.go` |
| **Narrow credentials.** Each run gets a one-time secret that only works on `POST /api/claude/approval`, can only ask (never decide), and stops working when the run ends. `MCPTRACKER_TOKEN`, `NLIP_SIGNING_KEY`, `MODEL_API_KEY` and `OPENAI_API_KEY` are removed from Claude's environment. | `auth.go`, `claude.go` |
| **Operator only, this device only.** Prompts from other agents (NLIP) are refused (G10), and a remote target device is refused. | `ai.go` |
| Live feed shows what Claude says and each tool it wants to use; every approval decision goes into the signed audit log (G8). | `claude.go` |
| Shared consent wait (`awaitConsent`) used by both NLIP consent and command approval. | `nlip.go` |
| Safe intents ("check disk", ...) no longer take over a prompt sent to Claude. | `ai.go` |
| New settings: `CLAUDE_CLI_PATH`, `CLAUDE_WORKDIR`, `CLAUDE_MODEL`, `CLAUDE_TIMEOUT_MINUTES`, `CLAUDE_APPROVAL_TIMEOUT_SECONDS`, `CLAUDE_COMMAND_TIMEOUT_SECONDS`, `CLAUDE_MAX_TURNS`, `ANTHROPIC_API_KEY`. | `.env.example`, `README.md` |

## Tests (claude_test.go)

* Approval endpoint: 401 without a token or with a made-up run secret, 403 for agent tokens, 403 for a run secret on every other route (including deciding consent), deny and allow round trips, secret dead after the run, both decisions in a valid audit chain.
* Timeout denies.
* Hook fails closed: not configured, empty input, server unreachable, HTTP 500, unknown or garbage answer; allows only on an explicit allow; correct JSON for both hook events; always exits 0.
* Untrusted (NLIP) prompts and remote targets refused for both providers; missing CLI explained.
* Claude Code provider end to end with a stand-in CLI: right flags, `PreToolUse` hook present with `onFailure: "block"`, operator token not passed, runs in `CLAUDE_WORKDIR`, approved and denied paths.
* Claude API provider end to end against a fake Messages API: fallback beta and `fallbacks: "default"` sent, approved command's output returned as the tool result, denied command not run and reported as an error result.

`go vet` clean; `go test -race`: 29 of 29 pass.

## Setup on Windows (your machine)

1. Claude Code is already installed (2.1.353). Open a terminal as the user that runs MCPTracker, run `claude`, and sign in with your Pro account once.
2. Replace `mcptracker-windows-amd64.exe` with the new one and restart it.
3. In AI dispatch pick **Claude Code (runs tasks here)**, target **This device**, type a task, press Dispatch, and approve the cards that appear at the top of the page.

If MCPTracker runs as a Windows service under another account, sign in to Claude Code as that account, or run MCPTracker as your own user.
