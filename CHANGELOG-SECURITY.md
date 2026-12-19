# MCPTRACKER v4.3.0 — security changelog

Fixes for gaps G1–G14 and the ECMA-434 Profile 1 failures listed in *MCPtracker Node Map v1*.
`go build` and `go test -race` pass; `security_test.go` has one test per gap.

## Gap by gap

| Gap | What changed | Where | Compatible? |
|---|---|---|---|
| **G1** Token optional on 0.0.0.0 | A server on a network address always has a token. If `MCPTRACKER_TOKEN` is empty, one is generated on first start and saved to `mcptracker.token` (0600) next to the database. Loopback-only servers, or `MCPTRACKER_INSECURE_NO_AUTH=1`, keep the old no-token behaviour. | `tlsutil.go` `ensureToken` | Installs with a token: unchanged. Installs without one: the dashboard now asks for the generated token once. |
| **G2** `?token=` in URLs | Tokens are read from the `Authorization` header only. `MCPTRACKER_ALLOW_QUERY_TOKEN=1` restores the old behaviour. The dashboard never used it. | `auth.go` `bearerToken` | Scripts using `?token=` need the header or the opt-in. |
| **G3** No TLS (ECMA-434 7.1.1) | HTTPS via `TLS_CERT_FILE`/`TLS_KEY_FILE`, or `TLS_SELF_SIGNED=1` (certificate kept next to the database, fingerprint printed at start-up and in `/api/health`). HSTS when on TLS. New installs from `install.sh` get self-signed HTTPS. | `tlsutil.go`, `main.go` | Plain HTTP still works, with a warning. |
| **ECMA-434 7.1.2** Client authenticates the agent | Server publishes its certificate fingerprint and an Ed25519 public key; every reply over WebSocket carries `server_signature`. The stdio bridge can pin the certificate (`MCPTRACKER_TLS_FINGERPRINT`) or trust a CA file (`MCPTRACKER_CA_FILE`). | `identity.go`, `bridge.go` | Additive. |
| **ECMA-434 7.1.3** Ethics statement | `ETHICS.md`, served at `/.well-known/nlip-ethics` and linked from the capabilities. Also `SECURITY.md` at `/.well-known/nlip-security` (7.2.7). | `ETHICS.md`, `SECURITY.md`, `server.go` | Additive. **Review the text: it speaks for you.** |
| **G4** WebSocket handshake asked for nothing | `/nlip/ws` now goes through the same token and origin checks as every protected route, before the upgrade. | `auth.go` middleware, `nlip_ws_security.go` | WebSocket clients must send `Authorization: Bearer …` (the bundled `eval-nlip.ts` already does). |
| **G5** Fixed fallback signing key | Removed. The HMAC key is `NLIP_SIGNING_KEY`, else the operator token; with neither, HMAC signing is off and signed frames are refused (`signing_disabled`). | `nlip_ws_security.go` `hmacKey` | Only affected setups that had no token at all. |
| **G6** No nonce/time; no non-repudiation | New signature format MCPTRACKER-NLIP-SIG-v2 covers a nonce and timestamp (±5 min); each nonce works once. Agents can register an Ed25519 key and must then sign with it. Server replies are Ed25519-signed. v1 signatures are refused unless `NLIP_ALLOW_LEGACY_SIGNATURES=1`. The "ECMA-434" label is replaced: the scheme is documented as the project's own. | `nlip_ws_security.go`, `SECURITY.md` | v1 signers must add `nonce`, `timestamp`, `signature_alg`, or set the opt-in. Unsigned frames still work. |
| **G7** Re-sender borrowed the server token; port 3000 written in | WebSocket frames are processed in-process with the caller's own identity. All other loopback HTTP calls (activity events, AI dispatch) are now direct calls too, so `PORT` and TLS no longer break them. The built-in "self" peer URL follows `PORT` and TLS. | `nlip.go` `serveNLIP`, `emitNLIPActivity` | Same behaviour, no hidden HTTP hop. |
| **G8** Audit chain in memory | Stored in SQLite (`nlip_audit`), continues across restarts, each entry signed with the server's Ed25519 key, consent decisions included. `/api/nlip/audit/verify` checks links, hashes and signatures and names the first bad entry. | `audit.go` | `/api/nlip/audit` gains `?limit=`; response keys kept. |
| **G9** Keyword classifier; gate only for inventory | Policy engine: every action (`telemetry`, `containers`, `pods`, `vms`, `ai`) resolves to `allow`/`consent`/`deny` from the mode, `NLIP_POLICY`, and the agent's own policy. Agents can declare a structured intent. The keyword fallback matches whole words only ("podcast" is no longer "pods"), and text with no keyword now goes to `ai`, which waits for consent by default. Invalid consent modes are rejected. Consent IDs are random. | `policy.go`, `nlip.go` | **Behaviour change:** in the default mode, AI chat from other agents now asks you first. `NLIP_POLICY=ai=allow` restores the old behaviour. |
| **G10** AI chat ungated; host state in prompts | AI chat from agents is gated (G9). `AI_HOST_CONTEXT=minimal` (default) leaves fleet IPs and task titles out of prompts; `full` restores v4.2. Prompts from other agents get no host state and an untrusted-input warning. Replies to agents pass an output filter (secrets, private/loopback/link-local IPs, fleet host names). | `ai.go`, `policy.go` redactor | **Behaviour change:** dashboard AI answers know less about the fleet unless you set `full`. |
| **G11** One token for every agent | Per-agent tokens (`/api/agent-tokens`, and an *Agent access* panel in the NLIP view): scopes `nlip`/`mcp`, per-action policy, optional Ed25519 key, last-used time, revoke one at a time. Only the token's SHA-256 is stored. The operator token keeps full access. MCP events are labelled with the agent's name, not a self-reported one. | `auth.go`, `web/index.html`, `mcp.go` | Additive. |
| **G12** Installer adds docker group; shell → root | `install.sh` adds groups only when asked (`--groups docker,libvirt`, `MCPTRACKER_GROUPS`, or an interactive prompt). `shell:` schedules are blocked while the service is root or in docker/libvirt/sudo/wheel, unless `ALLOW_SHELL_WITH_PRIVILEGED_GROUPS=1`. systemd unit gets more sandboxing. | `deploy/`, `scheduler.go`, `privilege.go` | **Behaviour change:** fresh installs can't control Docker/VMs until you opt in. |
| **G13** Telemetry reaches the MCP client's provider | Cannot be fixed inside MCPTRACKER; now controllable and disclosed: `MCP_DISABLED_TOOLS` hides and refuses tools, the README claim is corrected, `LIMITS.md` explains it. | `mcp.go`, `README.md`, `LIMITS.md` | Additive. |
| **G14** Cross-site check skipped `/nlip`, `/nlip/ws` | The origin check now covers every protected route including `/nlip`, `/api/nlip` and the WebSocket upgrade. | `auth.go` middleware | Browsers on other sites are refused; CLI clients unaffected. |

## Also changed

* **Throttling (ECMA-434 7.2.5):** `RATE_LIMIT_PER_MINUTE` (default 120) per agent on `/nlip`, `/mcp` and WebSocket frames, plus a limit on failed logins per address.
* **Ping:** a refused TCP connection now counts as "online" (the host answered). This also made the existing device test pass on machines with no `ping` binary.
* **Body limit:** NLIP routes accept up to 8 MB (the dashboard allows 2 MB attachments, which the old 1 MB limit cut off).
* Version is now 4.3.0; `eval-nlip.ts` sends a v2 forged-signature probe.
* Prebuilt binaries are rebuilt from this source.

## Decisions for you

1. **TLS certificates.** Self-signed (pin the fingerprint) works out of the box. For browsers without warnings, give a real certificate (for example from Let's Encrypt or your own CA) via `TLS_CERT_FILE`/`TLS_KEY_FILE`. Plain HTTP is still allowed for old installs; say if you want it refused on network addresses.
2. **Ethics statement wording** (`ETHICS.md`): drafted for you; it is a public commitment, so edit it to match how you run the project.
3. **AI chat from agents now asks first** (G9/G10). Keep, or set `NLIP_POLICY=ai=allow`.
4. **OAuth 2.1 for `/mcp`.** Per-agent tokens fix G11; full OAuth 2.1 (what the MCP authorization spec describes) is a larger change and not done.
