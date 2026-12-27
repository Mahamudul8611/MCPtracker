# MCPTracker 4.6.0: Chats

A chat page at the top of the left menu, for the open models on this device and for Claude. Everything else in the dashboard is as it was.

| Change | Where |
|---|---|
| **Chats** page: New, Search, Projects, Your library, pinned and recent chats, and a message box with attachments, dictation, project and model choice. | `web/index.html` |
| Models: every chat model in Ollama, Claude through the operator's Claude Code sign-in, and the Claude API. The model can change in the middle of a chat. | `chat_models.go` |
| Answers stream live and are written on the server, so leaving or reloading the page does not lose them. Stop and Try again. | `chats.go` |
| Markdown answers (headings, lists, tables, code with a copy button), rendered without any outside library. Model text can't add HTML, and images in it are shown as links. | `web/index.html` |
| Projects moved from the main menu into Chats, with the same data. Create, open and delete them there; deleting a project keeps its chats. | `web/index.html` |
| Chats have no tools: Claude Code is started without built-in tools, MCP servers or skills, in an empty folder, and does not save a session. | `chat_models.go` |
| New tables `chats`, `chat_messages`, `chat_files`, added to an existing database at start-up. | `chats.go`, `store.go` |
| All chat routes are operator-only. | `auth.go` (existing rule) |
| Guide: [docs/CHATS.md](docs/CHATS.md). | `docs/` |

API: `GET/POST /api/chats`, `GET/PATCH/DELETE /api/chats/{id}`, `POST /api/chats/{id}/messages`, `/retry` and `/stop`, `GET /api/chats/{id}/stream`, `GET /api/chat-models`, `/api/chat-library`, `/api/chat-files/{id}`.

Tests: `chats_test.go`.
