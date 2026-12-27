package main

// Who is calling, and what may they reach.
//
// G1  a network-facing server always has a token (see ensureToken).
// G2  tokens are read from the Authorization header only; ?token= is opt-in.
// G11 each agent gets its own token (agent_tokens table) with its own scopes,
//     NLIP policy and optional Ed25519 key, and can be revoked on its own.
//     MCPTRACKER_TOKEN stays the operator (admin) token.
// G14 the cross-site check covers /nlip, /api/nlip and the /nlip/ws upgrade.
// ECMA-434 7.2.5: NLIP and MCP callers are throttled per agent / address.

import (
	"context"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log"
	"mime"
	"net"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"sync"
	"time"
)

// Caller is the authenticated identity behind a request.
type Caller struct {
	ID      string // "operator", or "agent:<id>"
	Name    string
	Admin   bool
	AgentID int64
	Scopes  map[string]bool
	Policy  map[string]string // NLIP action -> allow | consent | deny
	PubKey  ed25519.PublicKey // optional: frames must then carry an Ed25519 signature
}

type callerKey struct{}

func withCaller(ctx context.Context, c *Caller) context.Context {
	return context.WithValue(ctx, callerKey{}, c)
}

// callerFrom returns the request's caller. Code paths reached without the
// middleware (unit tests, internal calls) are treated as the operator.
func callerFrom(ctx context.Context) *Caller {
	if c, ok := ctx.Value(callerKey{}).(*Caller); ok && c != nil {
		return c
	}
	return operatorCaller
}

var operatorCaller = &Caller{ID: "operator", Name: "Operator", Admin: true}

var validScopes = map[string]bool{"nlip": true, "mcp": true}

// bearerToken reads the token from the Authorization header. The URL query
// is consulted only when MCPTRACKER_ALLOW_QUERY_TOKEN=1 (G2).
func (a *App) bearerToken(r *http.Request) string {
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) > 7 && strings.EqualFold(h[:7], "bearer ") {
		return strings.TrimSpace(h[7:])
	}
	if a.cfg.AllowQueryToken {
		return strings.TrimSpace(r.URL.Query().Get("token"))
	}
	return ""
}

// authenticate maps the request's token to a Caller. ok=false means the
// token is missing, wrong or revoked.
func (a *App) authenticate(r *http.Request) (*Caller, bool) {
	got := a.bearerToken(r)
	if got != "" && a.cfg.Token != "" && subtle.ConstantTimeCompare([]byte(got), []byte(a.cfg.Token)) == 1 {
		return operatorCaller, true
	}
	if got != "" {
		if c := a.agents.lookup(got); c != nil {
			return c, true
		}
		// A running Claude Code task's one-time secret: it can only ask the
		// operator for approval (routeClaudeHook), never decide anything.
		if c := a.claude.lookup(got); c != nil {
			return c, true
		}
	}
	if a.cfg.Token == "" && got == "" {
		// No token configured: only possible on loopback or with the explicit
		// MCPTRACKER_INSECURE_NO_AUTH opt-out (G1). Same behaviour as before.
		return operatorCaller, true
	}
	return nil, false
}

// authorized keeps the old helper's meaning: any valid caller.
func (a *App) authorized(r *http.Request) bool {
	_, ok := a.authenticate(r)
	return ok
}

// ---------- per-agent tokens (G11) ----------

type agentRegistry struct {
	store    *Store
	mu       sync.Mutex
	lastSeen map[int64]time.Time
}

func hashToken(tok string) string {
	sum := sha256.Sum256([]byte(tok))
	return hex.EncodeToString(sum[:])
}

func (g *agentRegistry) lookup(tok string) *Caller {
	if g == nil || g.store == nil {
		return nil
	}
	row, err := g.store.QueryOne("SELECT * FROM agent_tokens WHERE token_hash = ? AND (revoked_at IS NULL OR revoked_at = '')", hashToken(tok))
	if err != nil {
		return nil
	}
	c := agentCallerFromRow(row)
	g.mu.Lock()
	if time.Since(g.lastSeen[c.AgentID]) > time.Minute {
		g.lastSeen[c.AgentID] = time.Now()
		g.mu.Unlock()
		g.store.Exec("UPDATE agent_tokens SET last_used_at = ? WHERE id = ?", nowISO(), c.AgentID)
	} else {
		g.mu.Unlock()
	}
	return c
}

func agentCallerFromRow(row map[string]any) *Caller {
	id, _ := row["id"].(int64)
	c := &Caller{ID: fmt.Sprintf("agent:%d", id), AgentID: id, Name: toString(row["name"]), Scopes: map[string]bool{}, Policy: map[string]string{}}
	for _, s := range splitList(toString(row["scopes"])) {
		c.Scopes[strings.ToLower(s)] = true
	}
	_ = json.Unmarshal([]byte(toString(row["policy"])), &c.Policy)
	if pk, err := base64.StdEncoding.DecodeString(toString(row["public_key"])); err == nil && len(pk) == ed25519.PublicKeySize {
		c.PubKey = ed25519.PublicKey(pk)
	}
	return c
}

func agentRowJSON(row map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range row {
		if k == "token_hash" {
			continue
		}
		out[k] = v
	}
	out["scopes"] = splitList(toString(row["scopes"]))
	pol := map[string]string{}
	_ = json.Unmarshal([]byte(toString(row["policy"])), &pol)
	out["policy"] = pol
	out["revoked"] = toString(row["revoked_at"]) != ""
	return out
}

func parseScopes(v any) ([]string, error) {
	var list []string
	switch x := v.(type) {
	case nil:
		return []string{"nlip"}, nil
	case string:
		list = splitList(x)
	case []any:
		for _, s := range x {
			list = append(list, strings.TrimSpace(fmt.Sprint(s)))
		}
	default:
		return nil, fmt.Errorf("scopes must be a list")
	}
	out := []string{}
	for _, s := range list {
		s = strings.ToLower(s)
		if !validScopes[s] {
			return nil, fmt.Errorf("unknown scope %q (allowed: nlip, mcp)", s)
		}
		out = append(out, s)
	}
	if len(out) == 0 {
		return nil, fmt.Errorf("at least one scope is required (nlip, mcp)")
	}
	sort.Strings(out)
	return out, nil
}

func parseAgentPolicy(v any) (map[string]string, error) {
	out := map[string]string{}
	if v == nil {
		return out, nil
	}
	m, ok := v.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("policy must be an object such as {\"telemetry\":\"allow\",\"ai\":\"deny\"}")
	}
	for k, val := range m {
		k, s := strings.ToLower(strings.TrimSpace(k)), strings.ToLower(strings.TrimSpace(fmt.Sprint(val)))
		if !validNLIPAction[k] {
			return nil, fmt.Errorf("unknown action %q in policy", k)
		}
		if !validVerdict[s] {
			return nil, fmt.Errorf("policy for %q must be allow, consent or deny", k)
		}
		out[k] = s
	}
	return out, nil
}

func parsePublicKey(s string) (string, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return "", nil
	}
	pk, err := base64.StdEncoding.DecodeString(s)
	if err != nil || len(pk) != ed25519.PublicKeySize {
		return "", fmt.Errorf("public_key must be a base64 Ed25519 public key (32 bytes)")
	}
	return s, nil
}

func (a *App) agentTokenRoutes(h func(string, http.HandlerFunc)) {
	h("GET /api/agent-tokens", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.store.Query("SELECT * FROM agent_tokens ORDER BY id ASC")
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		out := make([]map[string]any, 0, len(rows))
		for _, row := range rows {
			out = append(out, agentRowJSON(row))
		}
		writeJSON(w, 200, out)
	})
	h("POST /api/agent-tokens", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBodyRaw(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		name := strings.TrimSpace(fmt.Sprint(firstNonNil(b["name"], "")))
		if name == "" {
			writeErr(w, 400, "name is required")
			return
		}
		scopes, err := parseScopes(b["scopes"])
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		pol, err := parseAgentPolicy(b["policy"])
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		pk, err := parsePublicKey(fmt.Sprint(firstNonNil(b["public_key"], "")))
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		raw, err := randomHex(24)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		tok := "mcpt_" + raw
		polJSON, _ := json.Marshal(pol)
		id, err := a.store.Insert("INSERT INTO agent_tokens (name, token_hash, token_prefix, scopes, policy, public_key, created_at) VALUES (?,?,?,?,?,?,?)",
			clip(name, 100), hashToken(tok), tok[:9], strings.Join(scopes, ","), string(polJSON), pk, nowISO())
		if isUniqueErr(err) {
			writeErr(w, 409, "an agent with that name already exists")
			return
		} else if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.store.Log("AUTH", fmt.Sprintf("Agent token created for '%s' (scopes: %s)", name, strings.Join(scopes, ",")))
		a.hub.Changed("agent_tokens")
		writeJSON(w, 201, map[string]any{"success": true, "id": id, "name": name, "scopes": scopes, "policy": pol,
			"token": tok, "note": "Copy this token now: only its hash is stored."})
	})
	h("PATCH /api/agent-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		b, err := readBodyRaw(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		sets, args := []string{}, []any{}
		if v, ok := b["scopes"]; ok {
			sc, err := parseScopes(v)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			sets, args = append(sets, "scopes = ?"), append(args, strings.Join(sc, ","))
		}
		if v, ok := b["policy"]; ok {
			pol, err := parseAgentPolicy(v)
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			pj, _ := json.Marshal(pol)
			sets, args = append(sets, "policy = ?"), append(args, string(pj))
		}
		if v, ok := b["public_key"]; ok {
			pk, err := parsePublicKey(fmt.Sprint(firstNonNil(v, "")))
			if err != nil {
				writeErr(w, 400, err.Error())
				return
			}
			sets, args = append(sets, "public_key = ?"), append(args, pk)
		}
		if len(sets) == 0 {
			writeErr(w, 400, "nothing to update (scopes, policy, public_key)")
			return
		}
		res, err := a.store.Exec("UPDATE agent_tokens SET "+strings.Join(sets, ", ")+" WHERE id = ?", append(args, id)...)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, 404, "agent not found")
			return
		}
		a.hub.Changed("agent_tokens")
		writeJSON(w, 200, map[string]any{"success": true})
	})
	// DELETE revokes: the row stays so the audit log can still name the agent.
	h("DELETE /api/agent-tokens/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		res, err := a.store.Exec("UPDATE agent_tokens SET revoked_at = ? WHERE id = ? AND (revoked_at IS NULL OR revoked_at = '')", nowISO(), id)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, 404, "agent not found or already revoked")
			return
		}
		a.store.Log("AUTH", fmt.Sprintf("Agent token #%d revoked", id))
		a.hub.Changed("agent_tokens")
		writeJSON(w, 200, map[string]any{"success": true, "revoked": true})
	})
	// Restore undoes a revoke: the same token works again.
	h("POST /api/agent-tokens/{id}/restore", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		res, err := a.store.Exec("UPDATE agent_tokens SET revoked_at = NULL WHERE id = ? AND revoked_at IS NOT NULL AND revoked_at != ''", id)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, 404, "agent not found or not revoked")
			return
		}
		a.store.Log("AUTH", fmt.Sprintf("Agent token #%d restored", id))
		a.hub.Changed("agent_tokens")
		writeJSON(w, 200, map[string]any{"success": true, "revoked": false})
	})
	// Purge deletes a revoked token for good, freeing its name. Only revoked
	// tokens can be purged, so an active agent is never cut off by one click.
	// The audit log keeps the agent's name, so its history is not lost.
	h("DELETE /api/agent-tokens/{id}/purge", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		row, err := a.store.QueryOne("SELECT name, revoked_at FROM agent_tokens WHERE id = ?", id)
		if err != nil || row == nil {
			writeErr(w, 404, "agent not found")
			return
		}
		if toString(row["revoked_at"]) == "" {
			writeErr(w, 409, "revoke the token before deleting it")
			return
		}
		if _, err := a.store.Exec("DELETE FROM agent_tokens WHERE id = ? AND revoked_at IS NOT NULL AND revoked_at != ''", id); err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.store.Log("AUTH", fmt.Sprintf("Agent token #%d ('%s') deleted", id, toString(row["name"])))
		a.hub.Changed("agent_tokens")
		writeJSON(w, 200, map[string]any{"success": true, "deleted": true})
	})
}

// readBodyRaw decodes a JSON object without number conversion games.
func readBodyRaw(r *http.Request) (map[string]any, error) {
	m := map[string]any{}
	if err := json.NewDecoder(r.Body).Decode(&m); err != nil && err.Error() != "EOF" {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	return m, nil
}

func firstNonNil(v, def any) any {
	if v == nil {
		return def
	}
	return v
}

// ---------- route classes ----------

const (
	routePublic     = "public"      // health, capabilities, ethics statement, UI
	routeNLIP       = "nlip"        // NLIP requests from agents
	routeMCP        = "mcp"         // MCP JSON-RPC
	routeAdmin      = "admin"       // everything else under /api: operator only
	routeClaudeHook = "claude-hook" // approval requests from a running Claude Code task
)

func isWebSocketUpgrade(r *http.Request) bool {
	return strings.EqualFold(r.Header.Get("Upgrade"), "websocket")
}

func routeClass(r *http.Request) string {
	p, m := r.URL.Path, r.Method
	switch {
	case p == "/api/health" && m == http.MethodGet:
		return routePublic
	case (p == "/.well-known/nlip" || p == "/nlip") && m == http.MethodGet:
		return routePublic
	case p == "/.well-known/nlip-ethics" || p == "/.well-known/nlip-security":
		return routePublic
	case p == "/nlip" || p == "/api/nlip" || p == "/nlip/ws":
		return routeNLIP
	case p == "/mcp" || p == "/api/mcp/rpc":
		return routeMCP
	case p == "/api/claude/approval":
		return routeClaudeHook
	case strings.HasPrefix(p, "/api/"):
		return routeAdmin
	}
	return routePublic
}

func (c *Caller) allowedFor(class string) bool {
	switch class {
	case routePublic:
		return true
	case routeNLIP, routeMCP, routeClaudeHook:
		return c.Admin || c.Scopes[class]
	}
	return c.Admin
}

// ---------- origin check ----------

// originAllowed blocks cross-site requests from other web pages (CSRF): a
// random website you visit must not be able to stop your containers.
// Non-browser clients (curl, MCP clients, scripts) send no Origin header.
func (a *App) originAllowed(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	allowed := env("CORS_ORIGINS", "")
	if allowed == "*" {
		return true
	}
	for _, o := range strings.Split(allowed, ",") {
		if strings.TrimSpace(o) == origin {
			return true
		}
	}
	u, err := url.Parse(origin)
	return err == nil && u.Host == r.Host
}

// ---------- throttling (ECMA-434 7.2.5) ----------

type rateLimiter struct {
	mu      sync.Mutex
	perMin  float64
	buckets map[string]*bucket
}

type bucket struct {
	tokens float64
	last   time.Time
}

func newRateLimiter(perMinute int) *rateLimiter {
	return &rateLimiter{perMin: float64(perMinute), buckets: map[string]*bucket{}}
}

func (l *rateLimiter) allow(key string) bool {
	if l == nil || l.perMin <= 0 {
		return true
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	b, ok := l.buckets[key]
	if !ok {
		if len(l.buckets) > 10000 { // bounded memory
			l.buckets = map[string]*bucket{}
		}
		b = &bucket{tokens: l.perMin, last: now}
		l.buckets[key] = b
	}
	b.tokens += now.Sub(b.last).Minutes() * l.perMin
	if b.tokens > l.perMin {
		b.tokens = l.perMin
	}
	b.last = now
	if b.tokens < 1 {
		return false
	}
	b.tokens--
	return true
}

func remoteIP(r *http.Request) string {
	h, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return h
}

// ---------- middleware ----------

func (a *App) middleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				log.Printf("[mcptracker] panic on %s %s: %v", r.Method, r.URL.Path, rec)
				writeErr(w, http.StatusInternalServerError, "internal error")
			}
		}()

		if origin := r.Header.Get("Origin"); origin != "" && a.originAllowed(r) {
			w.Header().Set("Access-Control-Allow-Origin", origin)
			w.Header().Set("Vary", "Origin")
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Mcp-Session-Id, Mcp-Protocol-Version")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PATCH, DELETE, OPTIONS")
			w.Header().Set("Access-Control-Expose-Headers", "Mcp-Session-Id")
		}
		if r.Method == http.MethodOptions {
			w.WriteHeader(http.StatusNoContent)
			return
		}
		if a.cfg.TLSEnabled {
			w.Header().Set("Strict-Transport-Security", "max-age=31536000")
		}

		class := routeClass(r)
		// G14: every state-changing call and every WebSocket upgrade must come
		// from this page (or an allowed origin), including /nlip and /nlip/ws.
		if class != routePublic && (r.Method != http.MethodGet || isWebSocketUpgrade(r)) && !a.originAllowed(r) {
			writeErr(w, http.StatusForbidden, "cross-origin request blocked (set CORS_ORIGINS to allow it)")
			return
		}

		if class != routePublic {
			caller, ok := a.authenticate(r)
			if !ok {
				if !a.limiter.allow("fail:" + remoteIP(r)) {
					writeErr(w, http.StatusTooManyRequests, "too many failed attempts, slow down")
					return
				}
				writeErr(w, http.StatusUnauthorized, "Unauthorized")
				return
			}
			if !caller.allowedFor(class) {
				writeErr(w, http.StatusForbidden, fmt.Sprintf("this agent token is not allowed to use %s", r.URL.Path))
				return
			}
			if class == routeNLIP || class == routeMCP || class == routeClaudeHook {
				key := caller.ID
				if caller.Admin {
					key = "ip:" + remoteIP(r)
				}
				if !a.limiter.allow(key) {
					w.Header().Set("Retry-After", "10")
					writeErr(w, http.StatusTooManyRequests, "rate limit exceeded (RATE_LIMIT_PER_MINUTE)")
					return
				}
			}
			r = r.WithContext(withCaller(r.Context(), caller))
		}

		isJSONAPI := strings.HasPrefix(r.URL.Path, "/api/") || r.URL.Path == "/mcp"
		if isJSONAPI && (r.Method == http.MethodPost || r.Method == http.MethodPatch) && r.ContentLength != 0 {
			if ct := r.Header.Get("Content-Type"); ct != "" {
				if mt, _, _ := mime.ParseMediaType(ct); mt != "application/json" {
					writeErr(w, http.StatusUnsupportedMediaType, "Content-Type must be application/json")
					return
				}
			}
		}
		if !isWebSocketUpgrade(r) {
			limit := int64(1 << 20)
			if strings.Contains(r.URL.Path, "nlip") { // NLIP carries attachments
				limit = 8 << 20
			} else if strings.HasPrefix(r.URL.Path, "/api/chats/") { // so do chats
				limit = chatBodyLimit
			}
			r.Body = http.MaxBytesReader(w, r.Body, limit)
		}
		next.ServeHTTP(w, r)
	})
}
