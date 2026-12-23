# MCPTracker 4.5.0: local open model in AI dispatch

Adds **Local model (runs tasks here)** (`local`) to the AI dispatch box: an open model served by Ollama on this device carries out tasks the way the Claude API provider does, with every command behind your approval. No cloud, no API key. v4.3 security fixes and v4.4 Claude providers are unchanged.

| Change | Where |
|---|---|
| New provider `local` (alias `local-agent`): Ollama `/api/chat` with a `run_command` tool and an agent loop run by MCPTracker. Each command becomes an approval card; deny, timeout or any error means it does not run. | `local_agent.go`, `ai.go` |
| Default model `qwen3.5:9b` (tools + thinking, Q4_K_M), picked for 16 GB RAM + 6 GB NVIDIA GPU laptops. `qwen3.5:4b` for a model that fits the GPU completely. | `local_agent.go` |
| Model kept loaded for 30 min between steps (`keep_alive`), `temperature` 0.2, thinking text not sent back each turn to save context. | `local_agent.go` |
| Tolerates small-model quirks: tool calls written as JSON text (also in ``` or `<tool_call>` blocks) and arguments sent as a JSON string. | `local_agent.go` |
| Clear errors for Ollama not running, model not pulled, model without tools or thinking, and timeouts. No `AI_TIMEOUT_MS` cut-off per step (a laptop GPU can need minutes); `CLAUDE_TIMEOUT_MINUTES` still bounds the task. | `local_agent.go` |
| Same rules as Claude: operator only (NLIP prompts refused, G10), this device only, safe intents don't take over the task, decisions in the signed audit log. | `ai.go` |
| Dispatch menu grouped into "Runs tasks here" and "Answers only"; `Ollama (local)` renamed **Ollama chat (answers only)**; the last option you used is remembered. | `web/index.html` |
| Full guide: [docs/LOCAL-MODEL.md](docs/LOCAL-MODEL.md). | `docs/` |
| New settings `LOCAL_MODEL`, `LOCAL_URL`, `LOCAL_NUM_CTX`, `LOCAL_THINK`. Setup guide (README section 7) and troubleshooting entry. | `main.go`, `.env.example`, `README.md` |

## Tests (local_agent_test.go)

* End to end against a fake Ollama, for both native tool calls and tool calls written as text: approved command runs and its output goes back as a `tool` message; thinking is not echoed back; denied command does not run and the model gets an error result.
* Untrusted prompts and remote targets refused; a stopped Ollama gives install/pull steps.
* Text tool-call parser: plain, fenced, `parameters` key, string arguments; ordinary text is not taken as a call.

Tested by the owner on Ubuntu 26.04 with an RTX 4050 Laptop GPU and `qwen3.5:9b`.

---

# 4.5.1: simpler AI dispatch menu

| Change | Where |
|---|---|
| The AI dispatch menu now has only the three options that carry out tasks, with plain names: **Local model**, **Claude Code**, **Claude API**. Ollama chat, Meta model API, OpenAI-compatible and Offline are gone from the menu but still work for schedules and the API (`AI_PROVIDER`, `aiProvider`), including the built-in checks and the offline fallback. | `web/index.html` |
| Prompt hint now reads "Describe a task to run on this device". | `web/index.html` |
| Fix: a thinking model that ended a finished task with an empty reply showed "(the model returned no answer)". MCPTracker now asks it once, without thinking, for its summary. | `local_agent.go`, `local_agent_test.go` |
| Docs updated for the new menu. | `docs/LOCAL-MODEL.md`, `README.md`, `.env.example` |

---

# 4.5.2: delete or restore revoked agent tokens

A revoked agent token no longer sits in **Agent access** for good.

| Change | Where |
|---|---|
| **Restore** button on revoked tokens: the agent's old token works again (no need to hand out a new one). API: `POST /api/agent-tokens/{id}/restore`. | `auth.go`, `web/index.html` |
| **Delete** button on revoked tokens: removes the token for good (asks first) and frees its name for a new token. Active tokens must be revoked first, so one click never cuts off a working agent. The signed audit log still names the agent. API: `DELETE /api/agent-tokens/{id}/purge`. | `auth.go`, `web/index.html` |
| Both are operator-only (admin routes); an agent token can't restore or delete itself. Restores and deletes are written to the logs. | `auth.go` |

Tests: `TestG11PerAgentTokens` now covers restore, delete of an active token refused (409), delete of a revoked one, name reuse, and a revoked token unable to restore itself.

---

# 4.5.3: connect two devices

| Change | Where |
|---|---|
| Fix: a Discover from another agent stayed at "30% running" on the dashboard for good. It is now one finished line. Refused, denied and failed messages also end properly, and the consent gate no longer stays at 75% after you approve. | `nlip.go` |
| Messages from other agents use the same model as **Local model** in AI dispatch (`LOCAL_MODEL`), so one download serves both. They still only get a written answer and can't run commands (G10). They may take up to 3 minutes, and the sending side now waits long enough. | `ai.go`, `local_agent.go`, `nlip.go` |
| `OLLAMA_MODEL` (schedules and API calls) defaults to `LOCAL_MODEL` instead of `llama3.2:3b`. If you only set `OLLAMA_MODEL` and other agents message this device, set `LOCAL_MODEL` too. | `main.go`, `.env.example` |
| Clear errors when the model is missing or Ollama is not running, instead of "Ollama unreachable" for both. | `ai.go` |
| Security: when the model fails, another agent now gets only the error. Before, it also got this device's status, or its open tasks if the message mentioned tasks. | `ai.go` |
| Discover and Send work with another device's self-signed `https://` address. The dashboard shows the certificate's fingerprint and asks you to compare it first; nothing is sent before that. Only that certificate is accepted afterwards, and a changed one asks again. API: `POST /api/nlip/trust`. | `nlip_trust.go`, `tlsutil.go`, `web/index.html` |
| A device on HTTPS shows its own fingerprint on the **NLIP agents** page. | `web/index.html` |
| `deploy/install.sh` restarts the service, so running it again updates an installed device. | `deploy/install.sh` |
| Guide: [docs/CONNECT-DEVICES.md](docs/CONNECT-DEVICES.md). | `docs/` |

Tests: `nlip_connect_test.go`.
