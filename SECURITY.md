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
| Transport | HTTPS when a certificate is configured, or a self-signed one is generated | `TLS_CERT_FILE`, `TLS_KEY_FILE`, `TLS_SELF_SIGNED` |
| Server identity | TLS certificate fingerprint and an Ed25519 key, both published in `/api/health` and `/.well-known/nlip` | — |
| Operator access | `MCPTRACKER_TOKEN`; generated automatically when the server listens on a network address | `MCPTRACKER_TOKEN` |
| Agent access | One token per agent, with scopes (`nlip`, `mcp`), a per-action policy and an optional Ed25519 key | Dashboard → NLIP → Agent access |
| Tokens in URLs | Refused unless explicitly enabled | `MCPTRACKER_ALLOW_QUERY_TOKEN` |
| Cross-site requests | Blocked on every protected route, including `/nlip` and the `/nlip/ws` upgrade | `CORS_ORIGINS` |
| NLIP actions | Policy per action: `allow`, `consent` or `deny` | `NLIP_CONSENT_MODE`, `NLIP_POLICY` |
| Message signatures | MCPTRACKER-NLIP-SIG-v2 with nonce and timestamp; no fixed fallback key | `NLIP_SIGNING_KEY`, `NLIP_REQUIRE_SIGNATURE` |
| Audit | Hash chain in SQLite, each entry Ed25519-signed | `/api/nlip/audit/verify` |
| Throttling | Per agent / address | `RATE_LIMIT_PER_MINUTE` |
| Shell schedules | Off by default; blocked while the service is in docker/libvirt or root | `ALLOW_ARBITRARY_SHELL` |
| Claude in AI dispatch (v4.4) | Operator-only, this device only. Every command, file change and web fetch waits for Approve on the dashboard; deny, timeout or any error means it does not run. The run's one-time secret can only ask for approval (`/api/claude/approval`). MCPTracker's token and API keys are removed from Claude's environment. | `CLAUDE_*` |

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
