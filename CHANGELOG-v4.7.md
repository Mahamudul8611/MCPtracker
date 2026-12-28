# MCPTracker 4.7.0: safer defaults, clearer results

Fixes from an outside test of 4.5.3. Nothing was removed from the dashboard.

## Before you update

* **Only this computer can connect by default.** If your `.env` has no `HOST` line and you open the dashboard from other devices, add `HOST=0.0.0.0` ([how](README.md#open-it-to-your-network)).
* **A token is always needed**, also with `HOST=127.0.0.1`, and one you chose yourself needs at least 16 characters.
* **Programs are on the Releases page**, no longer in the source.
* If you open the dashboard by a domain name of your own, add it to `TLS_HOSTNAMES`.

## Security

| Change | Where |
|---|---|
| Requests that name a host which isn't this server are refused on every route. | `hosts.go`, `auth.go` |
| Approval cards show the whole request, the task you gave, and hidden characters. A long request must be scrolled to its end; one too large to show is refused. | `approval.go`, `claude.go`, `nlip.go`, `web/index.html` |
| Models are told that text in files, output and web pages is information, never an instruction. | `claude.go`, `local_agent.go` |
| Default `HOST` is `127.0.0.1`; the installer asks, or takes `--network`. | `main.go`, `deploy/install.sh` |
| Minimum token length, and a one-minute wait after repeated wrong tokens. | `tlsutil.go`, `auth.go` |
| Signing key and saved agents' tokens: encrypted on Windows, owner-only database elsewhere. | `secrets*.go`, `store.go` |
| Releases are built by GitHub from a version tag, with checksums. Tests run on Linux and Windows for every pull request. | `.github/workflows/` |

## Fixes

| Change | Where |
|---|---|
| Tasks that failed, were denied or were only partly done are shown as such under **Needs attention**, with **Try again**. Buttons say **Mark in progress** and **Mark done**. | `ai.go`, `web/index.html` |
| Saved agents, their tokens, sessions and the **Inbound requests** setting survive a restart. | `nlip_state.go` |
| A wrong token is reported inside the token box, which stays open. | `web/index.html` |
| Tasks can belong to a project; unknown projects are refused. | `server.go`, `web/index.html` |
| Schedules for dates that never come, such as 31 February, are refused. 29 February works. | `scheduler.go` |
| The example agent at a fixed address is gone from the list. | `nlip.go` |
| Empty input says what is missing. Titles can't be empty. | `server.go`, `web/index.html` |
| Deleting a task, reminder, project, schedule or device asks first. | `web/index.html` |
| **Connect an AI** shows the program's real path, the log shows local time, and built-in checks are no longer labelled as Ollama. | `web/index.html`, `ai.go` |
| Phones: labelled menu, larger buttons, search in the header, **Show more** for long steps. | `web/index.html` |
| Dialogs keep the keyboard focus, and `Esc` closes all of them. | `web/index.html` |
| On a computer too small for the default local model, the error names one that fits. | `local_agent.go` |

API: `POST /api/tasks/{id}/retry`; tasks have an `outcome` (`running`, `failed`, `denied`, `partial` or empty); `POST /api/tasks` needs a `title`.

Tests: `v47_test.go`.
