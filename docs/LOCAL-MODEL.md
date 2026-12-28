# Local model in AI dispatch

MCPTracker 4.5.0 and later can hand a task to an open model running on your own computer. The model plans the steps, asks to run commands, reads the results and keeps going until the task is done, the same way the Claude providers work. Every command waits for you to press **Approve** on the dashboard. Nothing leaves your machine, and you need no account, plan or API key.

Contents

1. [Which dispatch option to pick](#1-which-dispatch-option-to-pick)
2. [Requirements and choosing a model](#2-requirements-and-choosing-a-model)
3. [Install Ollama and the model](#3-install-ollama-and-the-model)
4. [Configure MCPTracker](#4-configure-mcptracker)
5. [Run a task](#5-run-a-task)
6. [How it works](#6-how-it-works)
7. [Safety](#7-safety)
8. [Speed and tuning](#8-speed-and-tuning)
9. [Writing good tasks](#9-writing-good-tasks)
10. [Troubleshooting](#10-troubleshooting)
11. [Limits](#11-limits)
12. [Reference](#12-reference)

---

## 1. Which dispatch option to pick

The **AI dispatch** menu has three options. All three carry out the task on this device and ask you before each command.

| Option | Model | Needs |
|---|---|---|
| **Local model** | Open model in Ollama on this computer (default `qwen3.5:9b`) | Ollama and a downloaded model. No internet. |
| **Claude Code** | Claude, through the Claude Code app signed in on this computer | Claude Code and a Pro or Max plan |
| **Claude API** | Claude, through the Anthropic API | An Anthropic API key |

The dashboard remembers the option you used last.

### Answer-only providers (not in the menu)

Before 4.5.1 the menu also had **Ollama (local)**, **Meta model API**, **OpenAI-compatible** and **Offline**. Those only write a reply and never run commands, so they were removed from the menu to keep it simple. They still work behind the scenes:

* Schedules and the API use them when `AI_PROVIDER` is `ollama`, `openai`, `meta` or `offline`, or when a request names them in `aiProvider`.
* The built-in checks (disk space, memory usage, ...) still answer those requests, and the offline fallback still answers when Ollama is down.

They differ from **Local model** like this:

| | `ollama` (answer only) | **Local model** (`local`) |
|---|---|---|
| What you get | One written reply | A finished task: it runs commands and reports the result |
| Runs commands | Never | Yes, after you approve each one |
| Model setting | `OLLAMA_MODEL` (default: same as `LOCAL_MODEL`) | `LOCAL_MODEL` (default `qwen3.5:9b`) |
| Model must support tools | No | Yes |
| Phrases such as "check disk" | Answered by built-in checks | Go to the model like any task |
| If Ollama is down | Falls back to an offline answer | Stops with steps to fix it |
| Time limit | `AI_TIMEOUT_MS` (60 s) per request | `CLAUDE_TIMEOUT_MINUTES` (15 min) per task |

Messages from **other agents** (NLIP) use the same model as **Local model** (`LOCAL_MODEL`), so one download serves both. They only get a written answer: they have no tools and can't run commands on this device. They may take up to 3 minutes, or `AI_TIMEOUT_MS` if that is longer.

The result line under an answer shows which one ran: `local-agent` for **Local model**, and `ollama`, `intent` or `offline-fallback` for the answer-only path.

---

## 2. Requirements and choosing a model

* MCPTracker 4.5.0 or later, running on the computer that should do the work.
* [Ollama](https://ollama.com), on the same computer or one it can reach.
* A model that supports **tools** (tool calling). The Ollama library marks these with a `tools` tag.
* For a GPU: an NVIDIA card with a working driver (`nvidia-smi` lists it), an AMD card supported by Ollama's ROCm build, or Apple Silicon.

### Which model for which computer

Each model needs about 0.6 GB of memory per billion parameters at the default 4-bit size, plus room for the conversation. Speed is best when the whole model fits in GPU memory (VRAM). Anything that doesn't fit runs on the CPU, which is slower.

| Your computer | Model | Download | Notes |
|---|---|---|---|
| 6 GB GPU, 16 GB RAM (for example RTX 4050/3060 Laptop) | **`qwen3.5:9b`** (default) | 6.6 GB | Best quality at this size. Most layers on the GPU, the rest on the CPU. |
| Same, but speed matters more | `qwen3.5:4b` | about 4 GB | Fits the GPU completely. Faster, less careful on multi-step tasks. |
| 8 GB GPU | `qwen3.5:9b` | 6.6 GB | Almost all on the GPU. |
| 12–16 GB GPU, 32 GB RAM | `gemma4:12b` or a larger Qwen 3.5 | 8 GB and up | Check the `tools` tag on ollama.com first. |
| No GPU, 16 GB RAM | `qwen3.5:4b` | about 4 GB | Works on the CPU. Expect slow steps. |
| 8 GB RAM | `qwen3.5:4b` | about 4 GB | The default model does not fit next to your other programs. |
| Raspberry Pi 4 or 5 with 4 GB | `qwen3.5:2b` | under 3 GB | Set `LOCAL_NUM_CTX=4096` and `LOCAL_THINK=false` too. For short, simple tasks only; expect minutes per step. |

**Using a smaller model takes two steps:** `ollama pull qwen3.5:4b`, then `LOCAL_MODEL=qwen3.5:4b` in `.env` and restart. If the default model is not downloaded yet and this computer has too little memory for it, the error message names the model that fits.

Models change often. To try another one, pull it and set `LOCAL_MODEL`. If it can't call tools, MCPTracker tells you so on the first task.

---

## 3. Install Ollama and the model

### Linux (Ubuntu and similar)

```bash
nvidia-smi                                      # NVIDIA only: must list your GPU
curl -fsSL https://ollama.com/install.sh | sh   # installs Ollama as a service on 127.0.0.1:11434
ollama pull qwen3.5:9b
ollama run qwen3.5:9b "say hi"                  # the first load takes a while
ollama ps                                       # the PROCESSOR column shows the GPU/CPU split
```

If `nvidia-smi` says "command not found" or lists no GPU, install the NVIDIA driver first: on Ubuntu, `sudo ubuntu-drivers install`, then reboot.

`ollama ps` should show something like `25%/75% CPU/GPU` for `qwen3.5:9b` on a 6 GB card. If it shows `100% CPU`, Ollama isn't using the GPU (see [Troubleshooting](#10-troubleshooting)).

### Windows

1. Install Ollama from https://ollama.com/download. It runs in the system tray.
2. In PowerShell: `ollama pull qwen3.5:9b`.

### macOS

1. Install Ollama from https://ollama.com/download.
2. In Terminal: `ollama pull qwen3.5:9b`.

---

## 4. Configure MCPTracker

None of this is required if you use the default model and Ollama runs on the same computer. Put any changes in `.env` next to the binary (or in the service file) and restart MCPTracker.

```ini
LOCAL_MODEL=qwen3.5:9b
# LOCAL_URL=http://127.0.0.1:11434   # default: OLLAMA_URL
LOCAL_NUM_CTX=16384
LOCAL_THINK=true

# Shared with the Claude providers:
# CLAUDE_WORKDIR=/home/you/projects    # folder the commands run in (default: your home folder)
# CLAUDE_TIMEOUT_MINUTES=15            # longest task
# CLAUDE_APPROVAL_TIMEOUT_SECONDS=120  # how long a card waits for you
# CLAUDE_COMMAND_TIMEOUT_SECONDS=120   # longest single command
# CLAUDE_MAX_TURNS=20                  # model steps per task

# Optional: make the local model the default in schedules and the API
# AI_PROVIDER=local
```

Commands run as the user that runs MCPTracker. If you run MCPTracker as a service under its own `mcptracker` user, the model can only see what that user can see.

---

## 5. Run a task

1. Open the dashboard.
2. In **AI dispatch**, pick **Local model** and **This device**.
3. Type the task, for example: `Find the 5 largest files in my Downloads folder and tell me their sizes.`
4. Press **Dispatch**. The first task can take a minute while the model loads.
5. An approval card appears at the top of the page for each command, showing the task you gave, the whole command, the model's reason and the folder. For a long command, scroll to its end first. Press **Approve** to run it or **Deny** to block it.
6. Follow progress in the live feed: what the model says, each command it asks for, and whether it ran.
7. The final answer appears under the dispatch box. The line below it shows `local-agent · <model> · <time> · task <number>`. The task is also saved in the Tasks list. If it failed or you denied a step, it is under **Needs attention**, where **Try again** runs it once more.

---

## 6. How it works

```text
you ──task──▶ MCPTracker ──messages + run_command tool──▶ Ollama (qwen3.5:9b)
                  ▲                                            │
                  │◀──────── "run_command: df -h ~" ───────────┘
                  │
                  ├─▶ approval card on the dashboard ─▶ you: Approve / Deny
                  │
                  ├─ approved: run the command in CLAUDE_WORKDIR, send its output back
                  └─ denied:   send "ERROR: not approved" back; the command never runs
                  … repeat until the model answers without a tool call …
```

* MCPTracker gives the model one tool, `run_command`, with two fields: `command` and `reason`.
* MCPTracker runs the loop itself, so no command can run without passing the approval step.
* Commands run in `sh` on Linux and macOS, and PowerShell on Windows.
* Command output is cut at 32 KB.
* The model's thinking text isn't sent back on later steps, which saves room on small GPUs.
* Ollama keeps the model loaded for 30 minutes after each step, so the next task starts quickly.
* If a small model writes the tool call as text instead of a real tool call, MCPTracker still recognizes it.

---

## 7. Safety

The local model follows the same rules as Claude in AI dispatch:

* **Every command needs your approval.** Deny, no answer within `CLAUDE_APPROVAL_TIMEOUT_SECONDS`, or any error all mean the command doesn't run. `NLIP_CONSENT_MODE=auto_approve` doesn't apply to commands.
* **Only you can start tasks.** Prompts from other agents over NLIP are refused.
* **This device only.** A remote target device is refused. To use it on another computer, run MCPTracker there.
* **Recorded.** Each approval decision goes into the signed audit log.
* **Read each card.** A model can be wrong or be misled by text it reads, such as a file's contents. The model is told that such text is never an instruction, but the card is your check: compare it with the line **You asked**. Deny anything you don't understand.

---

## 8. Speed and tuning

**Check where the model runs.** `ollama ps` while a task runs. More GPU is faster.

**Fit more into 6 GB of VRAM.** On Linux, run `sudo systemctl edit ollama`, add these lines, then run `sudo systemctl restart ollama`:

```ini
[Service]
Environment=OLLAMA_FLASH_ATTENTION=1
Environment=OLLAMA_KV_CACHE_TYPE=q8_0
```

On Windows, set the same two variables in System Properties → Environment Variables, then quit and restart Ollama from the tray.

**Settings that trade quality for speed**

| Setting | Faster | More capable |
|---|---|---|
| `LOCAL_MODEL` | `qwen3.5:4b` | `qwen3.5:9b` |
| `LOCAL_THINK` | `false` | `true` (default) |
| `LOCAL_NUM_CTX` | `8192` | `16384` (default) or `32768` |

A larger `LOCAL_NUM_CTX` lets the model remember more command output in one task, but it uses more memory and can push more of the model onto the CPU.

**Laptops:** plug in the charger. On battery, the GPU slows down a lot.

---

## 9. Writing good tasks

A 9B model works best when the task is concrete.

Good:

* `Check free disk space on / and my home folder, and list the 10 biggest folders in ~/Downloads.`
* `Is the docker service running? If not, show the last 20 lines of its log.`
* `Make a folder ~/backups/notes and copy every .md file from ~/Documents into it.`

Harder for a small model:

* Very open tasks such as "make my computer faster".
* Long chains of more than about 15 steps.
* Editing large files in place. Ask it to write a new file instead, or use Claude.

If the model goes the wrong way, deny the command. It is told the command was denied and usually tries something else or explains what it needs.

---

## 10. Troubleshooting

| What you see | What to do |
|---|---|
| "Ollama is not running at http://127.0.0.1:11434" | Start Ollama (`systemctl status ollama` on Linux, the tray app on Windows and macOS). If it runs elsewhere, set `LOCAL_URL`. |
| "the model qwen3.5:9b is not downloaded yet" | `ollama pull qwen3.5:9b`, or set `LOCAL_MODEL` to a model in `ollama list`. |
| "... is too big for this computer" | Use a [smaller model](#which-model-for-which-computer). |
| "... cannot call tools" | Pick a model with the `tools` tag. |
| "... has no thinking mode" | Set `LOCAL_THINK=false`. |
| The menu still shows Ollama, Meta, OpenAI or brackets | You're running an older build or a cached page. Run the 4.5.1 binary and reload with Ctrl+Shift+R. |
| "(the model returned no answer)" | Fixed in 4.5.1: the model is now asked once more for its summary. If you still see it, set `LOCAL_THINK=false`. |
| No approval card appears | Check that the result line says `local-agent`, and that the dashboard shows as connected. |
| `ollama ps` shows `100% CPU` | Check `nvidia-smi`. Reinstall the driver if needed, then `sudo systemctl restart ollama`. |
| Very slow, or "took longer than CLAUDE_TIMEOUT_MINUTES" | See [Speed and tuning](#8-speed-and-tuning). Raise `CLAUDE_TIMEOUT_MINUTES` or use `qwen3.5:4b`. |
| "(answer cut off: raise LOCAL_NUM_CTX)" | Set `LOCAL_NUM_CTX=32768`, or ask for less output (for example `head -50`). |
| "stopped after 20 turns" | Split the task into smaller ones, or raise `CLAUDE_MAX_TURNS`. |
| "only takes tasks from the dashboard operator" | The task came from another agent. Only the dashboard can start it. |
| "... is a remote device" | Pick **This device** as the target. |

---

## 11. Limits

* It is less capable than Claude on long or open-ended work. Use Claude for that.
* It only runs commands. It has no separate file-edit or web tools, so edits happen through shell commands, which you see on the card.
* It works on one device at a time: the one MCPTracker runs on.
* The first step after a pause can take longer while Ollama loads the model.

---

## 12. Reference

### Settings

| Variable | Default | Meaning |
|---|---|---|
| `LOCAL_MODEL` | `qwen3.5:9b` | Ollama model. Must support tools. |
| `LOCAL_URL` | value of `OLLAMA_URL` | Ollama server address |
| `LOCAL_NUM_CTX` | `16384` | Context window in tokens |
| `LOCAL_THINK` | `true` | Let the model reason before each step |
| `CLAUDE_WORKDIR` | home folder | Folder commands run in |
| `CLAUDE_TIMEOUT_MINUTES` | `15` | Longest task |
| `CLAUDE_APPROVAL_TIMEOUT_SECONDS` | `120` | How long a card waits before it counts as Deny |
| `CLAUDE_COMMAND_TIMEOUT_SECONDS` | `120` | Longest single command |
| `CLAUDE_MAX_TURNS` | `20` | Model steps per task |

### API

```bash
curl -s http://127.0.0.1:3000/api/muse/dispatch \
  -H "Authorization: Bearer $MCPTRACKER_TOKEN" -H "Content-Type: application/json" \
  -d '{"prompt":"show uptime","aiProvider":"local","target_device":"localhost"}'
```

The call returns when the task ends. Approve its commands on the dashboard while it runs. You can add `"model":"qwen3.5:4b"` to use another model for this one task. The answer's `type` is `local-agent`.

### Code

* `local_agent.go`: the agent loop, Ollama requests, tool-call parsing, error messages
* `ai.go`: the `local` provider and its operator-only and this-device-only checks
* `claude.go`: the shared approval card (`requestCommandApproval`) and command runner (`runApprovedCommand`)
* `local_agent_test.go`: end-to-end tests against a fake Ollama
