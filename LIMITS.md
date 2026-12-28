# Known limits and residual risks (v4.7)

Checked against the OWASP Top 10 for Agentic Applications (2026) and ECMA-434, as the Node Map v1 suggested.

| Risk | Status in v4.7 | What is still open |
|---|---|---|
| ASI01 Agent goal hijack / prompt injection | Prompts from other agents are marked untrusted, carry no host state, and AI chat waits for consent by default. Replies are filtered for secrets and private addresses. | A model can still be talked into odd answers; filtering is pattern-based, not semantic. |
| Wording decides gating (G9) | Fixed: explicit intents and a per-action policy; free text resolves to `ai`, which is gated. | — |
| Data reaching cloud providers (G10, G13) | Default prompt context is minimal; MCP tools can be switched off with `MCP_DISABLED_TOOLS`. | Whatever an MCP client reads goes to that client's model provider. MCPTRACKER cannot see or stop that; only a local model keeps data on your network. |
| MCP clients' own tools | — | An MCP client's built-in shell/file tools act on the machine without passing through MCPTRACKER (the "bypass" wire on the Node Map). Configure those in the client. |
| Root-equivalent groups (G12) | Installer no longer adds docker/libvirt by default; shell schedules are blocked while the service has them. | If you add the groups, container/VM control is root-equivalent by nature. |
| Who can connect | Only this computer by default; unknown host names are refused. | With `HOST=0.0.0.0` every device on your network can reach the sign-in. |
| Transport (G3) | HTTPS with a provided or self-signed certificate. | Plain HTTP is still allowed (with a warning) so old installs keep working. Self-signed certificates need clients to pin the fingerprint. |
| Agent identity (G11) | Per-agent bearer tokens, optional Ed25519 signing keys. | Not OAuth 2.1 as the MCP authorization spec describes; no SPIFFE/SPIRE. Tokens are long-lived until revoked. |
| Non-repudiation (G6) | Ed25519 for agents that register a key and for all server replies and audit entries. | HMAC-signed frames prove only that the sender knew the shared key. |
| Audit (G8) | Signed hash chain in SQLite. | Someone with write access to the database file and the server key could rewrite history; export the head hash elsewhere if that matters to you. |
| Throttling (ECMA-434 7.2.5) | Token bucket per agent / address; one minute's block after repeated wrong tokens. | In-memory: resets on restart; no global cap. Devices behind one address share a block. |
| Secrets on disk | Windows: encrypted for the account that runs MCPTracker. Linux and macOS: owner-only files. | On Linux and macOS a copied database holds the signing key and saved agents' tokens in readable form. See SECURITY.md. |
| Claude and the local model in AI dispatch | Commands, file writes/edits and web fetches need your approval on the dashboard each time. The card shows your task and the whole request, and the models are told that text in files and output is never an instruction. | A model can still be misled by what it reads: compare the card with what you asked. Claude Code's read-only tools (read, search) run without asking, so Claude can read any file your user can read in the work folder and send it to Anthropic. An approved command runs with your user's full rights: read it before you press Approve. MCP servers configured in your own Claude Code settings also load. |
| Device agents (proposed node P6) | Not built. "Fleet" is still ping-only. | — |
