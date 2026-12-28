# Security policy

Served at `/.well-known/nlip-security` (ECMA-434 clause 7.2.7, security disclosure).

## Reporting a vulnerability

Please report security problems privately through the repository's **Security → Report a vulnerability** page
(GitHub private advisories), not in a public issue. Include the version (`mcptracker version`), what you did, and
what happened. You should get a reply within 7 days.

## Supported versions

Only the latest release gets security fixes.

## Security model in short

| Area | How it works | Setting |
|---|---|---|
| Who can connect | Only this computer, unless `HOST` says otherwise | `HOST` |
| Host names | Every request must name this server: localhost, an IP address, this computer's own name, or a name you listed. Others are refused before anything else, so a web page can't reach the server by pointing its own domain at it (DNS rebinding) | `TLS_HOSTNAMES` |
| Transport | HTTPS when a certificate is configured, or a self-signed one is generated | `TLS_CERT_FILE`, `TLS_KEY_FILE`, `TLS_SELF_SIGNED` |
| Server identity | TLS certificate fingerprint and an Ed25519 key, both published in `/api/health` and `/.well-known/nlip` | — |
| Operator access | `MCPTRACKER_TOKEN`, at least 16 characters; generated automatically if you set none. After 10 different wrong tokens, or a flood of them, an address is refused for one minute. Agent tokens keep working meanwhile | `MCPTRACKER_TOKEN` |
| Agent access | One token per agent, with scopes (`nlip`, `mcp`), a per-action policy and an optional Ed25519 key | Dashboard → NLIP → Agent access |
| Tokens in URLs | Refused unless explicitly enabled | `MCPTRACKER_ALLOW_QUERY_TOKEN` |
| Cross-site requests | Blocked on every protected route, including `/nlip` and the `/nlip/ws` upgrade | `CORS_ORIGINS` |
| NLIP actions | Policy per action: `allow`, `consent` or `deny` | `NLIP_CONSENT_MODE`, `NLIP_POLICY` |
| Message signatures | MCPTRACKER-NLIP-SIG-v2 with nonce and timestamp; no fixed fallback key | `NLIP_SIGNING_KEY`, `NLIP_REQUIRE_SIGNATURE` |
| Audit | Hash chain in SQLite, each entry Ed25519-signed | `/api/nlip/audit/verify` |
| Throttling | Per agent / address | `RATE_LIMIT_PER_MINUTE` |
| Shell schedules | Off by default; blocked while the service is in docker/libvirt or root | `ALLOW_ARBITRARY_SHELL` |
| Claude and the local model in AI dispatch | Operator-only, this device only. Every command, file change and web fetch waits for Approve on the dashboard. The card shows the task you gave and the whole request, with hidden characters written out; a request too large to show is refused. Deny, timeout or any error means it does not run. The run's one-time secret can only ask for approval (`/api/claude/approval`). MCPTracker's token and API keys are removed from Claude's environment. | `CLAUDE_*` |

## Where secrets are kept, and who can read them

| Secret | Where | Protection |
|---|---|---|
| Server signing key (Ed25519) | `server_settings` table in the database (`mcptracker.sqlite`) | Windows: encrypted with the system's own secret storage (DPAPI), so only the Windows account that runs MCPTracker can read it. Linux and macOS: the database is readable by its owner only (mode 0600) |
| Tokens of agents you saved | `nlip_peers` table in the database | The same |
| Agent tokens you created | Database | Only a SHA-256 hash is stored |
| Operator token | `.env`, or `mcptracker.token` next to the database | `mcptracker.token` is readable by its owner only (Linux and macOS). Protect your `.env` the same way: `chmod 600 .env` |
| Key of the self-signed certificate | `mcptracker-tls.key` next to the database | Owner only (Linux and macOS) |

The account that runs MCPTracker, and an administrator or root, can read all of these. So can anyone with a copy of the
database from Linux or macOS: treat a backup of it like a password. If you move a database to another Windows account
or PC, its signing key and saved tokens can't be read there: MCPTracker warns and signs with a temporary key, so start with
a new database in that case.

## Releases

Programs are built by `.github/workflows/release.yml` from a version tag, never by hand, and published with
`SHA256SUMS`. The build stops if the tag and the version in the source differ. `mcptracker version` prints the commit a
program was built from.

## Signing NLIP WebSocket frames (MCPTRACKER-NLIP-SIG-v2)

Build the JSON array

    ["mcptracker-nlip-sig-v2", format, subformat, content, correlation_token, nonce, timestamp]

where `content` is the string content (or compact JSON of non-string content), `correlation_token` is the content of
the first `token` submessage (or `""`), `nonce` is 8–128 random characters, and `timestamp` is RFC 3339 UTC within
5 minutes of the server clock. Serialise it with standard JSON encoding and sign the bytes:

* `signature_alg: "hmac-sha256"` → `signature` is the lowercase hex HMAC-SHA256 with `NLIP_SIGNING_KEY`
  (or the operator token if no signing key is set);
* `signature_alg: "ed25519"` → `signature` is the base64 Ed25519 signature with the agent's private key; register its
  public key on the agent's token first.

Each nonce can be used once. The server signs its replies the same way and adds `server_signature`, which you can
check with the Ed25519 public key from `/.well-known/nlip`.
