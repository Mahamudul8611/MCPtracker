package main

import (
	"crypto/tls"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// openEvents returns the agents whose latest activity is still "running".
func openEvents(app *App) []string {
	seen, open := map[string]bool{}, []string{}
	for _, e := range app.RecentEvents(100) { // newest first
		m := e["model"].(string)
		if !seen[m] && e["status"] == "running" {
			open = append(open, m+": "+e["action_message"].(string))
		}
		seen[m] = true
	}
	return open
}

func TestNLIPActivityAlwaysFinishes(t *testing.T) {
	ts, app := newTestServerCfg(t, func(c *Config) { c.NLIPPolicy = map[string]string{"containers": "deny", "telemetry": "consent"} })
	send := func(body string, want int) {
		t.Helper()
		if r := call(t, ts, "POST", "/nlip", body, auth("s3cret")...); r.code != want {
			t.Fatalf("%s: got %d %s, want %d", body, r.code, r.raw, want)
		}
		if open := openEvents(app); len(open) > 0 {
			t.Errorf("after %s these stay running: %q", body, open)
		}
	}
	send(`{"messagetype":"Control","control":true,"format":"text","subformat":"english","content":"Discover"}`, 200)
	if e := app.RecentEvents(10); len(e) != 1 || e[0]["status"] != "complete" {
		t.Errorf("a discovery is one finished event, got %v", e)
	}
	send(`{"format":"text","subformat":"english","content":"list docker containers"}`, 403)
	send(`{"format":"text","subformat":"english","content":"x","submessages":[{"format":"structured","subformat":"json","label":"intent","content":{"action":"nonsense"}}]}`, 400)
	for _, approve := range []bool{true, false} {
		go func() { // the operator's click
			for range 500 {
				time.Sleep(10 * time.Millisecond)
				nlipConsentMu.RLock()
				for _, it := range nlipPendingMap {
					select {
					case it.decisionCh <- approve:
					default:
					}
				}
				found := len(nlipPendingMap) > 0
				nlipConsentMu.RUnlock()
				if found {
					return
				}
			}
		}()
		want := 200
		if !approve {
			want = 403
		}
		send(telemetryIntent, want)
	}
}

func TestAgentMessagesUseTheLocalModelWithoutTools(t *testing.T) {
	var got atomic.Value
	missing := atomic.Bool{}
	ollama := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got.Store(string(b))
		if missing.Load() {
			w.WriteHeader(404)
			io.WriteString(w, `{"error":"model 'my-model' not found"}`)
			return
		}
		io.WriteString(w, `{"model":"my-model","message":{"role":"assistant","content":"Paris."}}`)
	}))
	defer ollama.Close()
	ts, _ := newTestServerCfg(t, func(c *Config) {
		c.AIProvider, c.OllamaModel, c.LocalModel = "ollama", "other-model", "my-model"
		c.OllamaURL, c.LocalURL = ollama.URL, ollama.URL
		c.NLIPPolicy = map[string]string{"ai": "allow"}
	})
	call(t, ts, "POST", "/api/tasks", `{"title":"rotate the backup password"}`, auth("s3cret")...)
	ask := `{"format":"text","subformat":"english","content":"which tasks are open in the capital of France?"}`

	r := call(t, ts, "POST", "/nlip", ask, auth("s3cret")...)
	if r.body["content"] != "Paris." {
		t.Fatalf("answer: %s", r.raw)
	}
	var sent map[string]any
	_ = json.Unmarshal([]byte(got.Load().(string)), &sent)
	if sent["model"] != "my-model" || sent["tools"] != nil {
		t.Errorf("agents use LOCAL_MODEL and get no tools: %v", sent)
	}
	if !strings.Contains(got.Load().(string), "untrusted") {
		t.Error("the injection warning is missing")
	}

	missing.Store(true)
	r = call(t, ts, "POST", "/nlip", ask, auth("s3cret")...)
	if !strings.Contains(r.raw, "ollama pull my-model") || strings.Contains(r.raw, "unreachable") {
		t.Errorf("a missing model should say how to get it: %s", r.raw)
	}
	if strings.Contains(r.raw, "backup password") || strings.Contains(r.raw, "test-node (") {
		t.Errorf("local state leaked to another agent: %s", r.raw)
	}
}

func TestTrustAnotherDevicesCertificate(t *testing.T) {
	var requests atomic.Int32
	newPi := func() (*httptest.Server, string) {
		certPEM, keyPEM, err := generateSelfSigned("pi", nil)
		if err != nil {
			t.Fatal(err)
		}
		cert, _ := tls.X509KeyPair(certPEM, keyPEM)
		s := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			io.WriteString(w, `{"format":"text","subformat":"english","content":"hello from the pi"}`)
		}))
		s.TLS = &tls.Config{Certificates: []tls.Certificate{cert}}
		s.StartTLS()
		t.Cleanup(s.Close)
		return s, certFingerprint(cert.Certificate[0])
	}
	pi, fp := newPi()
	ts, app := newTestServerCfg(t, nil)
	url := pi.URL + "/nlip"
	post := func(path string, body map[string]any) resp {
		b, _ := json.Marshal(body)
		return call(t, ts, "POST", path, string(b), auth("s3cret")...)
	}
	target := map[string]any{"target_url": url, "bearer_token": "pi-token", "content": "hi"}

	for _, path := range []string{"/api/nlip/discover", "/api/nlip/send"} {
		r := post(path, target)
		if r.code != 502 || r.body["code"] != "tls_untrusted" || r.body["fingerprint"] != fp || r.body["changed"] != false {
			t.Fatalf("%s before trust: %d %s", path, r.code, r.raw)
		}
	}
	if requests.Load() != 0 {
		t.Fatal("nothing may be sent before the certificate is trusted")
	}

	if r := post("/api/nlip/trust", map[string]any{"url": url, "fingerprint": "zz"}); r.code != 400 {
		t.Errorf("bad fingerprint: %d", r.code)
	}
	if r := post("/api/nlip/trust", map[string]any{"url": "http://x/nlip", "fingerprint": fp}); r.code != 400 {
		t.Errorf("http address: %d", r.code)
	}
	_, agentTok := createAgent(t, ts, `{"name":"peer","scopes":["nlip"]}`)
	if r := call(t, ts, "POST", "/api/nlip/trust", `{}`, auth(agentTok)...); r.code != 403 && r.code != 401 {
		t.Errorf("an agent token must not change trust: %d", r.code)
	}

	// Trusting a fingerprint other than the real one must not let it through.
	post("/api/nlip/trust", map[string]any{"url": url, "fingerprint": strings.Repeat("ab", 32)})
	if r := post("/api/nlip/send", target); r.body["changed"] != true || requests.Load() != 0 {
		t.Fatalf("a mismatch must be refused: %s", r.raw)
	}

	if r := post("/api/nlip/trust", map[string]any{"url": url, "fingerprint": strings.ToUpper(fp)}); r.code != 200 {
		t.Fatalf("trust: %d %s", r.code, r.raw)
	}
	r := post("/api/nlip/discover", target)
	if r.code != 200 || r.body["success"] != true {
		t.Fatalf("discover after trust: %d %s", r.code, r.raw)
	}
	id := r.body["peer"].(map[string]any)["id"].(string)
	if r := post("/api/nlip/send", target); r.code != 200 || !strings.Contains(r.raw, "hello from the pi") {
		t.Fatalf("send after trust: %d %s", r.code, r.raw)
	}

	// Another host is not covered by this pin.
	other, _ := newPi()
	if r := post("/api/nlip/send", map[string]any{"target_url": other.URL + "/nlip", "content": "hi"}); r.body["code"] != "tls_untrusted" {
		t.Errorf("the pin leaked to another host: %s", r.raw)
	}

	call(t, ts, "DELETE", "/api/nlip/agents/"+id, "", auth("s3cret")...)
	if pin, _ := app.tlsPin(url); pin != "" {
		t.Error("removing the agent should forget its certificate")
	}
}

func TestAgentAITimeout(t *testing.T) {
	a := &App{cfg: Config{AITimeout: time.Minute}}
	if a.agentAITimeout() != 3*time.Minute {
		t.Error("at least 3 minutes")
	}
	a.cfg.AITimeout = 10 * time.Minute
	if a.agentAITimeout() != 10*time.Minute {
		t.Error("a longer AI_TIMEOUT_MS wins")
	}
}
