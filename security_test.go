package main

// Tests for the fixes to gaps G1–G14 from the MCPtracker Node Map v1, plus the
// ECMA-434 Profile 1 items (TLS, server authentication, ethics statement).

import (
	"bufio"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/tls"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func newTestServerCfg(t *testing.T, mod func(*Config)) (*httptest.Server, *App) {
	t.Helper()
	cfg := loadConfig()
	cfg.Token = "s3cret"
	cfg.NodeName = "test-node"
	cfg.AIProvider = "offline"
	cfg.DevicePollEvery = 0
	cfg.NLIPConsentMode = "approve_host_actions"
	cfg.NLIPPolicy = map[string]string{}
	cfg.RateLimitPerMinute = 1000
	if mod != nil {
		mod(&cfg)
	}
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, store)
	ts := httptest.NewServer(app.Routes())
	t.Cleanup(func() { app.hub.Close(); ts.Close(); store.Close() })
	return ts, app
}

func auth(tok string) []string { return []string{"Authorization", "Bearer " + tok} }

func createAgent(t *testing.T, ts *httptest.Server, body string) (int64, string) {
	t.Helper()
	r := call(t, ts, "POST", "/api/agent-tokens", body, auth("s3cret")...)
	if r.code != 201 {
		t.Fatalf("create agent: %d %s", r.code, r.raw)
	}
	return int64(r.body["id"].(float64)), r.body["token"].(string)
}

const telemetryIntent = `{"format":"text","subformat":"english","content":"how are you?","submessages":[{"format":"token","subformat":"session","content":"s-1"},{"format":"structured","subformat":"json","label":"intent","content":{"action":"telemetry"}}]}`

// ---------- G1 ----------

func TestG1TokenIsAlwaysRequired(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{Host: "0.0.0.0", DBPath: filepath.Join(dir, "x.sqlite")}
	if err := ensureToken(&cfg); err != nil {
		t.Fatal(err)
	}
	if len(cfg.Token) != 48 {
		t.Fatalf("expected a generated 48-hex-char token, got %q", cfg.Token)
	}
	st, err := os.Stat(filepath.Join(dir, "mcptracker.token"))
	if err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" && st.Mode().Perm() != 0o600 {
		t.Errorf("token file mode = %v, want 0600", st.Mode().Perm())
	}
	again := Config{Host: "0.0.0.0", DBPath: cfg.DBPath}
	_ = ensureToken(&again)
	if again.Token != cfg.Token {
		t.Error("the generated token must be reused after a restart")
	}

	loop := Config{Host: "127.0.0.1", DBPath: filepath.Join(t.TempDir(), "x.sqlite")}
	_ = ensureToken(&loop)
	if len(loop.Token) != 48 {
		t.Error("a server only this computer can reach needs a token too")
	}
	optOut := Config{Host: "0.0.0.0", InsecureNoAuth: true, DBPath: filepath.Join(t.TempDir(), "x.sqlite")}
	_ = ensureToken(&optOut)
	if optOut.Token != "" {
		t.Error("MCPTRACKER_INSECURE_NO_AUTH=1 must keep the old no-token behaviour")
	}
	set := Config{Host: "0.0.0.0", Token: "sixteen-chars-ok"}
	if err := ensureToken(&set); err != nil || set.Token != "sixteen-chars-ok" {
		t.Error("an explicit MCPTRACKER_TOKEN must win")
	}
}

// ---------- G2 ----------

func TestG2QueryTokenOnlyWhenEnabled(t *testing.T) {
	ts, _ := newTestServerCfg(t, func(c *Config) { c.AllowQueryToken = true })
	if r := call(t, ts, "GET", "/api/tasks?token=s3cret", ""); r.code != 200 {
		t.Errorf("legacy ?token= with MCPTRACKER_ALLOW_QUERY_TOKEN=1 should work, got %d", r.code)
	}
	ts2, _ := newTestServerCfg(t, nil)
	if r := call(t, ts2, "GET", "/api/mcp/stream?token=s3cret", ""); r.code != 401 {
		t.Errorf("the live stream must not take a URL token by default, got %d", r.code)
	}
}

// ---------- G3 + ECMA-434 7.1.2 ----------

func TestG3TLSSelfSignedAndPinning(t *testing.T) {
	dir := t.TempDir()
	cfg := Config{DBPath: filepath.Join(dir, "x.sqlite"), TLSSelfSigned: true, NodeName: "pi"}
	tc, err := setupTLS(&cfg)
	if err != nil || tc == nil || !cfg.TLSEnabled || len(cfg.TLSFingerprint) != 64 {
		t.Fatalf("self-signed TLS not set up: %v %+v", err, cfg)
	}
	cfg2 := Config{DBPath: cfg.DBPath, TLSSelfSigned: true}
	if _, err := setupTLS(&cfg2); err != nil || cfg2.TLSFingerprint != cfg.TLSFingerprint {
		t.Error("the certificate (and its fingerprint) must survive a restart")
	}
	if _, err := setupTLS(&Config{TLSCertFile: "only-one.pem"}); err == nil {
		t.Error("TLS_CERT_FILE without TLS_KEY_FILE must be an error")
	}

	store, _ := OpenStore(filepath.Join(dir, "srv.sqlite"))
	defer store.Close()
	app := NewApp(Config{Token: "s3cret", TLSEnabled: true, TLSFingerprint: cfg.TLSFingerprint, RateLimitPerMinute: 100}, store)
	srv := httptest.NewUnstartedServer(app.Routes())
	srv.TLS = tc
	srv.StartTLS()
	defer srv.Close()

	good, _ := clientTLSConfig(cfg.TLSFingerprint, "")
	c := &http.Client{Transport: &http.Transport{TLSClientConfig: good}}
	res, err := c.Get(srv.URL + "/api/health")
	if err != nil {
		t.Fatalf("pinned client should connect: %v", err)
	}
	var h map[string]any
	json.NewDecoder(res.Body).Decode(&h)
	res.Body.Close()
	if h["tls"] != true || h["tls_cert_sha256"] != cfg.TLSFingerprint || h["server_public_key_ed25519"] == "" {
		t.Errorf("health must publish TLS and server identity: %v", h)
	}
	if res.Header.Get("Strict-Transport-Security") == "" {
		t.Error("HSTS header expected over TLS")
	}
	bad, _ := clientTLSConfig(strings.Repeat("ab", 32), "")
	c2 := &http.Client{Transport: &http.Transport{TLSClientConfig: bad}}
	if _, err := c2.Get(srv.URL + "/api/health"); err == nil {
		t.Error("a wrong pinned fingerprint must fail")
	}
	if _, err := clientTLSConfig("short", ""); err == nil {
		t.Error("malformed fingerprint must be rejected")
	}
	_ = tls.VersionTLS12
}

// ---------- WebSocket test client ----------

type wsClient struct {
	conn net.Conn
	br   *bufio.Reader
}

func dialWS(t *testing.T, ts *httptest.Server, headers map[string]string) (*wsClient, int) {
	t.Helper()
	conn, err := net.Dial("tcp", strings.TrimPrefix(ts.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	req := "GET /nlip/ws HTTP/1.1\r\nHost: " + strings.TrimPrefix(ts.URL, "http://") +
		"\r\nUpgrade: websocket\r\nConnection: Upgrade\r\nSec-WebSocket-Key: dGhlIHNhbXBsZSBub25jZQ==\r\nSec-WebSocket-Version: 13\r\n"
	for k, v := range headers {
		req += k + ": " + v + "\r\n"
	}
	conn.Write([]byte(req + "\r\n"))
	br := bufio.NewReader(conn)
	res, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatal(err)
	}
	if res.StatusCode != 101 {
		conn.Close()
		return nil, res.StatusCode
	}
	t.Cleanup(func() { conn.Close() })
	return &wsClient{conn: conn, br: br}, 101
}

func (c *wsClient) send(t *testing.T, v any) map[string]any {
	t.Helper()
	payload, _ := json.Marshal(v)
	hdr := []byte{0x81}
	switch l := len(payload); {
	case l < 126:
		hdr = append(hdr, 0x80|byte(l))
	default:
		hdr = append(hdr, 0x80|126, 0, 0)
		binary.BigEndian.PutUint16(hdr[2:], uint16(l))
	}
	mask := []byte{1, 2, 3, 4}
	masked := make([]byte, len(payload))
	for i := range payload {
		masked[i] = payload[i] ^ mask[i%4]
	}
	c.conn.Write(append(append(hdr, mask...), masked...))
	c.conn.SetReadDeadline(time.Now().Add(10 * time.Second))
	_, body, err := readWSFrame(c.br)
	if err != nil {
		t.Fatal(err)
	}
	var out map[string]any
	json.Unmarshal(body, &out)
	return out
}

func signedFrame(key []byte, content, token string, nonce string, ts time.Time) map[string]any {
	stamp := ts.UTC().Format(time.RFC3339Nano)
	return map[string]any{
		"format": "text", "subformat": "english", "content": content,
		"nonce": nonce, "timestamp": stamp, "signature_alg": "hmac-sha256",
		"signature":   hmacHex(key, canonicalSigV2("text", "english", content, token, nonce, stamp)),
		"submessages": []map[string]any{{"format": "token", "subformat": "session", "content": token}, {"format": "structured", "subformat": "json", "label": "intent", "content": map[string]any{"action": "telemetry"}}},
	}
}

// ---------- G4 + G14 ----------

func TestG4G14WebSocketHandshakeIsProtected(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	if _, code := dialWS(t, ts, nil); code != 401 {
		t.Errorf("upgrade without token must be 401, got %d", code)
	}
	if _, code := dialWS(t, ts, map[string]string{"Authorization": "Bearer s3cret", "Origin": "https://evil.example"}); code != 403 {
		t.Errorf("cross-site upgrade must be 403, got %d", code)
	}
	if _, code := dialWS(t, ts, map[string]string{"Authorization": "Bearer s3cret"}); code != 101 {
		t.Errorf("authorised upgrade must switch protocols, got %d", code)
	}
	// G14: the HTTP NLIP door has the same cross-site check.
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, "Authorization", "Bearer s3cret", "Origin", "https://evil.example"); r.code != 403 {
		t.Errorf("cross-site POST /nlip must be 403, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, "Authorization", "Bearer s3cret", "Origin", ts.URL); r.code != 200 {
		t.Errorf("same-origin POST /nlip should work, got %d %s", r.code, r.raw)
	}
}

// ---------- G5 ----------

func TestG5NoFixedFallbackKey(t *testing.T) {
	ts, app := newTestServerCfg(t, func(c *Config) { c.Token = ""; c.NLIPSigningKey = "" })
	if app.hmacKey() != nil {
		t.Fatal("with no token and no NLIP_SIGNING_KEY there must be no HMAC key")
	}
	ws, _ := dialWS(t, ts, nil)
	// A frame signed with the old hard-coded key must not verify any more.
	old := []byte("mcptracker-ecma434-iso26641-default-profile-key")
	out := ws.send(t, signedFrame(old, "status", "t1", "nonce-0001", time.Now()))
	if out["error"] != "signing_disabled" {
		t.Errorf("signed frame without a key must be refused as signing_disabled, got %v", out)
	}
	src, _ := os.ReadFile("nlip_ws_security.go")
	if strings.Contains(string(src), "default-profile-key") {
		t.Error("the fixed fallback key is still in the source")
	}
}

// ---------- G6 ----------

func TestG6ReplayAndLegacySignatures(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	ws, _ := dialWS(t, ts, map[string]string{"Authorization": "Bearer s3cret"})
	key := []byte("s3cret")

	frame := signedFrame(key, "status please", "tok-a", "nonce-aaaa1111", time.Now())
	out := ws.send(t, frame)
	if out["error"] != nil || out["http_status"] != float64(200) {
		t.Fatalf("valid v2 frame should pass: %v", out)
	}
	if out["server_signature"] == nil || out["signature"] == nil || out["nonce"] == nil {
		t.Errorf("reply must be signed by the server: %v", out)
	}
	// Server reply signature verifies with the published Ed25519 key.
	pub, _ := base64.StdEncoding.DecodeString(out["server_public_key"].(string))
	sig, _ := base64.StdEncoding.DecodeString(out["server_signature"].(string))
	msg := canonicalSigV2(out["format"].(string), out["subformat"].(string), valueString(out["content"]), "tok-a", out["nonce"].(string), out["timestamp"].(string))
	if !ed25519.Verify(pub, msg, sig) {
		t.Error("server_signature does not verify")
	}

	if out := ws.send(t, frame); out["error"] != "replayed_message" {
		t.Errorf("replayed frame must be refused, got %v", out)
	}
	if out := ws.send(t, signedFrame(key, "x", "tok", "nonce-bbbb2222", time.Now().Add(-10*time.Minute))); out["error"] != "timestamp_out_of_window" {
		t.Errorf("stale frame must be refused, got %v", out)
	}
	if out := ws.send(t, signedFrame([]byte("wrong"), "x", "tok", "nonce-cccc3333", time.Now())); out["error"] != "signature_invalid" {
		t.Errorf("forged frame must be refused, got %v", out)
	}
	legacy := map[string]any{"format": "text", "subformat": "english", "content": "status",
		"signature": legacySigV1(key, "text", "english", "status", "")}
	if out := ws.send(t, legacy); out["error"] != "signature_replay_protection_required" {
		t.Errorf("v1 signature must be refused by default, got %v", out)
	}

	ts2, _ := newTestServerCfg(t, func(c *Config) { c.NLIPAllowLegacySig = true })
	ws2, _ := dialWS(t, ts2, map[string]string{"Authorization": "Bearer s3cret"})
	if out := ws2.send(t, legacy); out["error"] != nil {
		t.Errorf("v1 signature should pass with NLIP_ALLOW_LEGACY_SIGNATURES=1, got %v", out)
	}
}

func TestG6Ed25519AgentSignatures(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	pub, priv, _ := ed25519.GenerateKey(rand.Reader)
	_, tok := createAgent(t, ts, fmt.Sprintf(`{"name":"signer","scopes":["nlip"],"public_key":%q}`, base64.StdEncoding.EncodeToString(pub)))
	ws, _ := dialWS(t, ts, map[string]string{"Authorization": "Bearer " + tok})

	if out := ws.send(t, map[string]any{"format": "text", "subformat": "english", "content": "status"}); out["error"] != "signature_required" {
		t.Errorf("an agent with a registered key must sign, got %v", out)
	}
	if out := ws.send(t, signedFrame([]byte("s3cret"), "status", "t", "nonce-hmac0001", time.Now())); out["error"] != "ed25519_signature_required" {
		t.Errorf("shared-key HMAC is not enough for a keyed agent, got %v", out)
	}
	stamp := time.Now().UTC().Format(time.RFC3339Nano)
	f := map[string]any{"format": "text", "subformat": "english", "content": "status", "nonce": "nonce-ed250001",
		"timestamp": stamp, "signature_alg": "ed25519",
		"signature":   base64.StdEncoding.EncodeToString(ed25519.Sign(priv, canonicalSigV2("text", "english", "status", "t", "nonce-ed250001", stamp))),
		"submessages": []map[string]any{{"format": "token", "subformat": "session", "content": "t"}, {"format": "structured", "subformat": "json", "label": "intent", "content": map[string]any{"action": "telemetry"}}},
	}
	if out := ws.send(t, f); out["error"] != nil || out["http_status"] != float64(200) {
		t.Errorf("Ed25519-signed frame should pass: %v", out)
	}
}

// ---------- G7 ----------

func TestG7WebSocketUsesCallerIdentityNotServerToken(t *testing.T) {
	// Port 1 has nothing listening: v4.2 re-sent frames to 127.0.0.1:3000 and
	// would fail here. Processing must happen in-process.
	ts, app := newTestServerCfg(t, func(c *Config) { c.Port = 1 })
	id, tok := createAgent(t, ts, `{"name":"bot-a","scopes":["nlip"]}`)
	ws, _ := dialWS(t, ts, map[string]string{"Authorization": "Bearer " + tok})
	out := ws.send(t, map[string]any{"format": "text", "subformat": "english", "content": "hello",
		"submessages": []map[string]any{{"format": "structured", "subformat": "json", "label": "intent", "content": map[string]any{"action": "telemetry"}}}})
	if out["http_status"] != float64(200) || !strings.Contains(fmt.Sprint(out["content"]), "test-node") {
		t.Fatalf("telemetry over WS should be answered in-process: %v", out)
	}
	entries := app.audit.List(10)
	last := entries[len(entries)-1]
	if last.Caller != fmt.Sprintf("agent:%d", id) {
		t.Errorf("audit must name the agent, not the server: %+v", last)
	}
	// The same agent cannot borrow operator powers through the WS door.
	if r := call(t, ts, "GET", "/api/tasks", "", auth(tok)...); r.code != 403 {
		t.Errorf("an nlip-scoped agent token must not reach /api/tasks, got %d", r.code)
	}
}

// ---------- G8 ----------

func TestG8AuditSurvivesRestartAndDetectsTampering(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "audit.sqlite")
	store, _ := OpenStore(dbPath)
	app := NewApp(Config{Token: "s3cret", RateLimitPerMinute: 100}, store)
	app.audit.Append("test", "operator", "t", "text", sigUnsigned, "allowed", []byte("one"))
	app.audit.Append("test", "operator", "t", "text", sigUnsigned, "allowed", []byte("two"))
	store.Close()

	store2, _ := OpenStore(dbPath)
	defer store2.Close()
	app2 := NewApp(Config{Token: "s3cret", RateLimitPerMinute: 100}, store2)
	app2.audit.Append("test", "operator", "t", "text", sigUnsigned, "allowed", []byte("three"))
	ok, n, _, _ := app2.audit.Verify()
	if !ok || n != 3 {
		t.Fatalf("chain must survive a restart and verify: ok=%v n=%d", ok, n)
	}
	store2.Exec("UPDATE nlip_audit SET decision = 'denied' WHERE idx = 2")
	if ok, _, _, bad := app2.audit.Verify(); ok || bad != 2 {
		t.Errorf("tampering with entry 2 must be detected, ok=%v bad=%d", ok, bad)
	}
}

// ---------- G9 ----------

func TestG9ClassifierAndPolicy(t *testing.T) {
	cases := map[string]string{
		"list my docker containers": "containers",
		"show kubernetes pods":      "pods",
		"what VMs are running":      "vms",
		"system status":             "telemetry",
		"recommend a podcast":       "ai", // v4.2 matched "pod" inside "podcast"
		"summarise my vmware notes": "ai",
		"delete everything":         "ai",
	}
	for in, want := range cases {
		if got := classifyNLIPAction(in); got != want {
			t.Errorf("classify(%q) = %s, want %s", in, got, want)
		}
	}
	ts, app := newTestServerCfg(t, nil)
	for action, want := range map[string]string{"telemetry": "allow", "ai": "consent", "containers": "consent"} {
		if got := app.nlipVerdict(action, nil); got != want {
			t.Errorf("default verdict for %s = %s, want %s", action, got, want)
		}
	}
	// Text with no keyword no longer skips the gate: it waits for consent.
	done := make(chan resp, 1)
	go func() {
		done <- call(t, ts, "POST", "/nlip", `{"format":"text","subformat":"english","content":"tell me a secret"}`, auth("s3cret")...)
	}()
	var id string
	for i := 0; i < 50 && id == ""; i++ {
		time.Sleep(50 * time.Millisecond)
		r := call(t, ts, "GET", "/api/nlip/consent", "", auth("s3cret")...)
		if p, _ := r.body["pending"].([]any); len(p) > 0 {
			id = p[0].(map[string]any)["id"].(string)
		}
	}
	if id == "" {
		t.Fatal("free text should have waited for operator consent")
	}
	call(t, ts, "POST", "/api/nlip/consent", fmt.Sprintf(`{"id":%q,"approved":false}`, id), auth("s3cret")...)
	if r := <-done; r.code != 403 {
		t.Errorf("denied request must be 403, got %d", r.code)
	}
	// Explicit intent decides; unknown intents are refused.
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, auth("s3cret")...); r.code != 200 {
		t.Errorf("telemetry intent should be allowed, got %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/nlip", strings.Replace(telemetryIntent, `"telemetry"`, `"shell"`, 1), auth("s3cret")...); r.code != 400 {
		t.Errorf("unknown intent must be 400, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/api/nlip/consent", `{"mode":"yolo"}`, auth("s3cret")...); r.code != 400 {
		t.Errorf("invalid consent mode must be 400, got %d", r.code)
	}
	ts2, _ := newTestServerCfg(t, func(c *Config) { c.NLIPPolicy = map[string]string{"telemetry": "deny"} })
	if r := call(t, ts2, "POST", "/nlip", telemetryIntent, auth("s3cret")...); r.code != 403 || r.body["label"] != "policy_denied" {
		t.Errorf("NLIP_POLICY deny must refuse, got %d %s", r.code, r.raw)
	}
	_ = app
}

// ---------- G10 ----------

func TestG10HostStateAndOutputFilter(t *testing.T) {
	ts, app := newTestServerCfg(t, nil)
	call(t, ts, "POST", "/api/devices", `{"hostname":"nas","ip_address":"192.168.1.50"}`, auth("s3cret")...)
	call(t, ts, "POST", "/api/tasks", `{"title":"rotate the backup password"}`, auth("s3cret")...)

	minimal := app.ai.systemPrompt(false)
	if strings.Contains(minimal, "192.168.1.50") || strings.Contains(minimal, "backup password") {
		t.Errorf("default prompt must not carry fleet IPs or task titles: %s", minimal)
	}
	if !strings.Contains(minimal, "test-node") {
		t.Error("minimal context should still name the node")
	}
	untrusted := app.ai.systemPrompt(true)
	if strings.Contains(untrusted, "Live host state") || !strings.Contains(untrusted, "untrusted") {
		t.Errorf("prompts from agents get no host state and an injection warning: %s", untrusted)
	}
	app.cfg.AIHostContext = "full"
	if !strings.Contains(app.ai.systemPrompt(false), "192.168.1.50") {
		t.Error("AI_HOST_CONTEXT=full restores the v4.2 context")
	}

	rd := app.newRedactor()
	got := rd.text("token s3cret at 10.0.0.7 and 127.0.0.1, public 8.8.8.8, bind 0.0.0.0, v6 fe80::1")
	for _, leak := range []string{"s3cret", "10.0.0.7", "127.0.0.1", "fe80::1"} {
		if strings.Contains(got, leak) {
			t.Errorf("output filter leaked %q: %s", leak, got)
		}
	}
	if !strings.Contains(got, "8.8.8.8") || !strings.Contains(got, "0.0.0.0") {
		t.Errorf("public and unspecified addresses are left alone: %s", got)
	}
}

// ---------- G11 ----------

func TestG11PerAgentTokens(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	if r := call(t, ts, "POST", "/api/agent-tokens", `{"name":"x","scopes":["root"]}`, auth("s3cret")...); r.code != 400 {
		t.Errorf("unknown scope must be 400, got %d", r.code)
	}
	id, tok := createAgent(t, ts, `{"name":"reader","scopes":["nlip"],"policy":{"ai":"deny"}}`)
	list := call(t, ts, "GET", "/api/agent-tokens", "", auth("s3cret")...)
	if strings.Contains(list.raw, tok) || strings.Contains(list.raw, "token_hash") {
		t.Error("the token (or its hash) must never be listed")
	}
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, auth(tok)...); r.code != 200 {
		t.Errorf("agent token should reach /nlip, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/nlip", `{"format":"text","subformat":"english","content":"hi","submessages":[{"format":"structured","subformat":"json","label":"intent","content":"ai"}]}`, auth(tok)...); r.code != 403 {
		t.Errorf("the agent's own policy (ai: deny) must apply, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, auth(tok)...); r.code != 403 {
		t.Errorf("an nlip-only token must not reach /mcp, got %d", r.code)
	}
	if r := call(t, ts, "GET", "/api/agent-tokens", "", auth(tok)...); r.code != 403 {
		t.Errorf("agents must not manage tokens, got %d", r.code)
	}
	if r := call(t, ts, "DELETE", fmt.Sprintf("/api/agent-tokens/%d", id), "", auth("s3cret")...); r.code != 200 {
		t.Fatalf("revoke failed: %d", r.code)
	}
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, auth(tok)...); r.code != 401 {
		t.Errorf("a revoked token must be 401, got %d", r.code)
	}
	if r := call(t, ts, "POST", fmt.Sprintf("/api/agent-tokens/%d/restore", id), "", auth(tok)...); r.code != 401 {
		t.Errorf("a revoked token must not restore itself, got %d", r.code)
	}
	if r := call(t, ts, "POST", fmt.Sprintf("/api/agent-tokens/%d/restore", id), "", auth("s3cret")...); r.code != 200 {
		t.Fatalf("restore failed: %d", r.code)
	}
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, auth(tok)...); r.code != 200 {
		t.Errorf("a restored token should work again, got %d", r.code)
	}
	if r := call(t, ts, "DELETE", fmt.Sprintf("/api/agent-tokens/%d/purge", id), "", auth("s3cret")...); r.code != 409 {
		t.Errorf("an active token must not be deleted, got %d", r.code)
	}
	call(t, ts, "DELETE", fmt.Sprintf("/api/agent-tokens/%d", id), "", auth("s3cret")...)
	if r := call(t, ts, "DELETE", fmt.Sprintf("/api/agent-tokens/%d/purge", id), "", auth("s3cret")...); r.code != 200 {
		t.Fatalf("delete of a revoked token failed: %d", r.code)
	}
	if l := call(t, ts, "GET", "/api/agent-tokens", "", auth("s3cret")...); strings.Contains(l.raw, `"reader"`) {
		t.Error("a deleted token must leave the list")
	}
	if r := call(t, ts, "POST", "/nlip", telemetryIntent, auth(tok)...); r.code != 401 {
		t.Errorf("a deleted token must be 401, got %d", r.code)
	}
	createAgent(t, ts, `{"name":"reader","scopes":["nlip"]}`) // name is free again
	_, mcpTok := createAgent(t, ts, `{"name":"claude","scopes":["mcp"]}`)
	r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"report_live_activity","arguments":{"action_message":"hi","model":"impostor"}}}`, auth(mcpTok)...)
	if r.code != 200 || !strings.Contains(r.raw, "claude (impostor)") {
		t.Errorf("MCP events must carry the agent's own name: %d %s", r.code, r.raw)
	}
}

// ---------- G12 ----------

func TestG12ShellBlockedWithPrivilegedGroups(t *testing.T) {
	orig := privilegedMembership
	defer func() { privilegedMembership = orig }()
	privilegedMembership = func() []string { return []string{"group docker"} }

	_, app := newTestServerCfg(t, func(c *Config) { c.AllowShell = true })
	s := map[string]any{"id": int64(1), "name": "x", "command": "shell: echo hi"}
	if out := app.ExecuteSchedule(t.Context(), s); !strings.Contains(out, "root-equivalent") {
		t.Errorf("shell schedule must be blocked in the docker group: %s", out)
	}
	app.cfg.AllowShellPrivileged = true
	if out := app.ExecuteSchedule(t.Context(), s); !strings.Contains(out, "hi") {
		t.Errorf("explicit opt-in should run the command: %s", out)
	}
	privilegedMembership = func() []string { return nil }
	app.cfg.AllowShellPrivileged = false
	if out := app.ExecuteSchedule(t.Context(), s); !strings.Contains(out, "hi") {
		t.Errorf("an unprivileged service may run shell schedules when enabled: %s", out)
	}
	src, _ := os.ReadFile("deploy/install.sh")
	if strings.Contains(string(src), "for g in docker libvirt kvm vboxusers") {
		t.Error("installer still adds the service to the docker group unconditionally")
	}
}

// ---------- G13 ----------

func TestG13DisabledMCPTools(t *testing.T) {
	ts, _ := newTestServerCfg(t, func(c *Config) { c.MCPDisabledTools = map[string]bool{"list_containers": true} })
	r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`, auth("s3cret")...)
	if strings.Contains(r.raw, "list_containers") {
		t.Error("disabled tool must not be listed")
	}
	r = call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"tools/call","params":{"name":"list_containers"}}`, auth("s3cret")...)
	if !strings.Contains(r.raw, "disabled") {
		t.Errorf("disabled tool must be refused: %s", r.raw)
	}
}

// ---------- ECMA-434 7.1.3 / 7.2.5 ----------

func TestEthicsStatementAndThrottling(t *testing.T) {
	ts, _ := newTestServerCfg(t, func(c *Config) { c.RateLimitPerMinute = 2 })
	res, err := http.Get(ts.URL + "/.well-known/nlip-ethics")
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != 200 || !strings.Contains(string(b), "ethics statement") {
		t.Errorf("ethics statement must be public: %d", res.StatusCode)
	}
	caps := call(t, ts, "GET", "/.well-known/nlip", "")
	if !strings.Contains(caps.raw, "nlip-ethics") || !strings.Contains(caps.raw, "server_public_key_ed25519") {
		t.Errorf("capabilities must link the ethics statement and server key: %s", caps.raw)
	}
	codes := []int{}
	for i := 0; i < 3; i++ {
		codes = append(codes, call(t, ts, "POST", "/nlip", telemetryIntent, auth("s3cret")...).code)
	}
	if codes[2] != 429 {
		t.Errorf("third request in a minute with RATE_LIMIT_PER_MINUTE=2 must be 429, got %v", codes)
	}
}
