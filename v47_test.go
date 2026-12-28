package main

// Tests for the v4.7 fixes: who may connect, what an approval card shows, how
// tasks end, and what survives a restart.

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

// ---------- Host check ----------

// callHost sends a request that names a host of its own choice.
func callHost(t *testing.T, ts *httptest.Server, method, path, host, body string, headers ...string) resp {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second) // the live stream never ends by itself
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, method, ts.URL+path, strings.NewReader(body))
	req.Host = host
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	for i := 0; i+1 < len(headers); i += 2 {
		req.Header.Set(headers[i], headers[i+1])
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	r := resp{code: res.StatusCode, raw: string(b)}
	_ = json.Unmarshal(b, &r.body)
	return r
}

func TestOtherHostNamesAreRefusedEverywhere(t *testing.T) {
	for _, token := range []string{"", "s3cret"} {
		for _, listen := range []string{"127.0.0.1", "0.0.0.0"} {
			ts, app := newTestServerCfg(t, func(c *Config) { c.Token, c.Host = token, listen })
			evil := []string{"Origin", "http://evil.example:3000"}
			if token != "" {
				evil = append(evil, auth(token)...)
			}
			for _, c := range []struct{ method, path, body string }{
				{"POST", "/api/tasks", `{"title":"from another site"}`},
				{"GET", "/api/tasks", ""},
				{"GET", "/", ""},
				{"GET", "/api/health", ""},
				{"GET", "/.well-known/nlip", ""},
				{"GET", "/api/mcp/stream", ""},
				{"OPTIONS", "/api/tasks", ""},
				{"POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`},
				{"POST", "/nlip", telemetryIntent},
				{"GET", "/no-such-page", ""},
			} {
				if r := callHost(t, ts, c.method, c.path, "evil.example:3000", c.body, evil...); r.code != 403 {
					t.Errorf("token=%q listen=%s: %s %s answered %d to another host name", token, listen, c.method, c.path, r.code)
				}
			}
			if n, _ := app.store.Query("SELECT id FROM tasks"); len(n) != 0 {
				t.Errorf("a refused request created a task: %v", n)
			}
		}
	}
}

func TestOwnHostNamesAreAccepted(t *testing.T) {
	check := func(ts *httptest.Server, want int, hosts ...string) {
		t.Helper()
		for _, h := range hosts {
			if r := callHost(t, ts, "GET", "/api/tasks", h, "", auth("s3cret")...); r.code != want {
				t.Errorf("Host %q: got %d, want %d", h, r.code, want)
			}
		}
	}
	local, _ := newTestServerCfg(t, func(c *Config) { c.Host = "127.0.0.1" })
	check(local, 200, "localhost:3000", "LOCALHOST", "127.0.0.1:3000", "[::1]:3000", "test-node", "test-node.local:3000", osHostname)
	check(local, 403, "192.168.0.101:3000", "evil.example", "localhost.evil.example", "test-node.evil.example", "127.0.0.1.evil.example", "test-node.com")

	// One IPv4 address in HOST: that address works as well.
	network, _ := newTestServerCfg(t, func(c *Config) {
		c.Host = "0.0.0.0"
		c.TLSHostnames = []string{"pi.example.org", "10.0.0.9"}
	})
	check(network, 200, "localhost:3000", "192.168.0.103:3000", "[fe80::1]:3000", "pi.example.org", "PI.example.org.:3000", "test-node.lan")
	check(network, 403, "evil.example:3000", "example.org", "x.pi.example.org")

	// The names in the owner's own certificate.
	cfg := Config{DBPath: filepath.Join(t.TempDir(), "x.sqlite"), TLSSelfSigned: true, NodeName: "pi", TLSHostnames: []string{"mcp.example.net"}}
	if _, err := setupTLS(&cfg); err != nil {
		t.Fatal(err)
	}
	cert, _ := newTestServerCfg(t, func(c *Config) { c.TLSLeaf = cfg.TLSLeaf })
	check(cert, 200, "mcp.example.net:3000")
	check(cert, 403, "other.example.net:3000")
}

func TestOnlyThisComputerByDefault(t *testing.T) {
	t.Setenv("HOST", "")
	os.Unsetenv("HOST")
	if h := loadConfig().Host; h != "127.0.0.1" {
		t.Errorf("default HOST = %q, want 127.0.0.1", h)
	}
}

// ---------- tokens ----------

func TestShortTokensAreRefused(t *testing.T) {
	short := Config{Token: "fifteen-chars-x", DBPath: filepath.Join(t.TempDir(), "x.sqlite")}
	if err := ensureToken(&short); err == nil {
		t.Error("a 15 character token must be refused")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "mcptracker.token"), []byte("short\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := ensureToken(&Config{DBPath: filepath.Join(dir, "x.sqlite")}); err == nil {
		t.Error("a short token in the file must be refused")
	}
}

func TestGuessingTokensIsBlockedForAShortTime(t *testing.T) {
	ts, app := newTestServerCfg(t, nil)
	now := time.Now()
	app.guesses.now = func() time.Time { return now }
	_, agentTok := createAgent(t, ts, `{"name":"peer","scopes":["nlip","mcp"]}`)
	get := func(headers ...string) resp { return call(t, ts, "GET", "/api/tasks", "", headers...) }
	ping := func() resp {
		return call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`, auth(agentTok)...)
	}

	// Neither a missing token nor one outdated token is guessing.
	for range 40 {
		if r := get(); r.code != 401 {
			t.Fatalf("no token: %d", r.code)
		}
		if r := get(auth("outdated-token")...); r.code != 401 {
			t.Fatalf("the same wrong token: %d", r.code)
		}
	}
	if r := get(auth("s3cret")...); r.code != 200 {
		t.Fatalf("the owner must not be locked out by that: %d", r.code)
	}

	var last resp
	for i := range guessLimit {
		last = get(auth(fmt.Sprintf("guess-%d", i))...)
	}
	if last.code != 429 || last.body["code"] != "auth_blocked" || last.body["retry_after"].(float64) <= 0 {
		t.Fatalf("after %d different wrong tokens: %d %s", guessLimit, last.code, last.raw)
	}
	if r := get(auth("s3cret")...); r.code != 429 {
		t.Errorf("a right guess during the block must not work: %d", r.code)
	}
	if r := ping(); r.code != 200 {
		t.Errorf("agents keep working during a block: %d", r.code)
	}
	now = now.Add(guessBlockFor + time.Second)
	if r := get(auth("s3cret")...); r.code != 200 {
		t.Errorf("the block must end by itself: %d", r.code)
	}
	if r := get(auth("one-typo")...); r.code != 401 {
		t.Errorf("one typo after the block is a normal 401: %d", r.code)
	}
}

func TestGuessesFromOneIPv6NetworkCountTogether(t *testing.T) {
	key := func(addr string) string { return clientKey(&http.Request{RemoteAddr: addr}) }
	if key("[2001:db8:1:2::1]:1") != key("[2001:db8:1:2:ffff::9]:2") {
		t.Error("one /64 is one device")
	}
	if key("[2001:db8:1:2::1]:1") == key("[2001:db8:1:3::1]:1") || key("10.0.0.1:1") == key("10.0.0.2:1") {
		t.Error("different networks must not block each other")
	}
}

// ---------- approval cards ----------

func TestCardsShowTheWholeRequest(t *testing.T) {
	long := func(n int) string { return strings.Repeat("a line of text\n", n/15+1) + "THE-END" }
	for _, c := range []struct {
		name, tool string
		input      map[string]any
		want       []string
	}{
		{"command over 4000", "Bash", map[string]any{"command": "echo start\n" + long(4500), "run_in_background": true}, []string{"THE-END", "run_in_background: true"}},
		{"new file over 1500", "Write", map[string]any{"file_path": "/tmp/a", "content": long(2000)}, []string{"/tmp/a", "THE-END"}},
		{"edit over 700", "Edit", map[string]any{"file_path": "/tmp/a", "old_string": long(900) + "-OLD", "new_string": long(900) + "-NEW", "replace_all": true}, []string{"THE-END-OLD", "THE-END-NEW", "replace_all: true"}},
		{"several edits", "MultiEdit", map[string]any{"file_path": "/tmp/a", "edits": []any{
			map[string]any{"old_string": "one", "new_string": "two"},
			map[string]any{"old_string": long(900) + "-OLD", "new_string": long(900) + "-NEW"},
		}}, []string{"Edit 1 of 2", "Edit 2 of 2", "THE-END-OLD", "THE-END-NEW"}},
		{"notebook", "NotebookEdit", map[string]any{"notebook_path": "/tmp/n.ipynb", "new_source": long(2000), "cell_id": "c7"}, []string{"THE-END", "cell_id: c7"}},
		{"web page", "WebFetch", map[string]any{"url": "https://example.com", "prompt": long(2000)}, []string{"https://example.com", "THE-END"}},
		{"unknown tool", "Other", map[string]any{"x": long(2000)}, []string{"THE-END"}},
		{"unexpected type", "Bash", map[string]any{"command": []any{"rm", "-rf"}}, []string{"rm", "-rf"}},
	} {
		t.Run(c.name, func(t *testing.T) {
			ts, app := newClaudeTestServer(t, nil)
			run := app.claude.start(claudeAgentName, &taskRun{task: "tidy up"})
			card := nextCard(t, ts, true)
			body, _ := json.Marshal(map[string]any{"tool_name": c.tool, "tool_input": c.input})
			if r := call(t, ts, "POST", "/api/claude/approval", string(body), auth(run.secret)...); r.body["behavior"] != "allow" {
				t.Fatalf("not approved: %s", r.raw)
			}
			got := <-card
			for _, w := range c.want {
				if !strings.Contains(got["summary"].(string), w) {
					t.Errorf("the card does not show %q", w)
				}
			}
			if got["task"] != "tidy up" {
				t.Errorf("the card must say what was asked, got %v", got["task"])
			}
		})
	}
}

// nextCard decides the next approval card and returns it as the dashboard
// receives it. Like decideNext it runs beside the request that waits.
func nextCard(t *testing.T, ts *httptest.Server, approve bool) <-chan map[string]any {
	ch := make(chan map[string]any, 1)
	send := func(method, body string) (r struct{ Pending []map[string]any }) {
		req, _ := http.NewRequestWithContext(t.Context(), method, ts.URL+"/api/nlip/consent", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Authorization", "Bearer s3cret")
		if res, err := http.DefaultClient.Do(req); err == nil {
			_ = json.NewDecoder(res.Body).Decode(&r)
			res.Body.Close()
		}
		return r
	}
	go func() {
		defer close(ch)
		for ; t.Context().Err() == nil; time.Sleep(20 * time.Millisecond) {
			if pending := send("GET", "").Pending; len(pending) > 0 {
				body, _ := json.Marshal(map[string]any{"id": pending[0]["id"], "approved": approve})
				send("POST", string(body))
				ch <- pending[0]
				return
			}
		}
	}()
	return ch
}

func TestHiddenCharactersAreShownOnCards(t *testing.T) {
	got := visibleText("ls \u202Etxt.exe\u200B\x1b[2K\r\nnext\ttab \u00e9 \u4f60")
	for _, w := range []string{"⟨U+202E⟩", "⟨U+200B⟩", "⟨U+001B⟩", "\nnext\ttab \u00e9 \u4f60"} {
		if !strings.Contains(got, w) {
			t.Errorf("%q lacks %q", got, w)
		}
	}
	if visibleText("a\rb") == "a\rb" {
		t.Error("a lone carriage return can hide text")
	}
}

func TestRequestsTooLargeForACardAreRefused(t *testing.T) {
	ts, app := newClaudeTestServer(t, nil)
	task := &taskRun{task: "x"}
	run := app.claude.start(claudeAgentName, task)
	body, _ := json.Marshal(map[string]any{"tool_name": "Bash", "tool_input": map[string]any{"command": strings.Repeat("x", maxApprovalText+1)}})
	r := call(t, ts, "POST", "/api/claude/approval", string(body), auth(run.secret)...)
	if r.body["behavior"] != "deny" || !strings.Contains(r.raw, "too large") {
		t.Fatalf("got %s", clip(r.raw, 300))
	}
	if task.denied.Load() != 1 || task.outcome() != outcomeDenied {
		t.Error("a refused step counts as not approved")
	}

	// The hook refuses by itself what the server would not even read.
	t.Setenv("MCPTRACKER_APPROVAL_URL", "http://127.0.0.1:1/")
	t.Setenv("MCPTRACKER_APPROVAL_TOKEN", "mcpt_run_x")
	big := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"` + strings.Repeat("x", maxApprovalRequest) + `"}}`
	var out bytes.Buffer
	if code := runClaudeApproveHook(strings.NewReader(big), &out); code != 0 || !strings.Contains(out.String(), "deny") || !strings.Contains(out.String(), "too large") {
		t.Errorf("hook: exit %d, %s", code, out.String())
	}

	// A message from another agent.
	msg, _ := json.Marshal(map[string]any{"format": "text", "subformat": "english", "content": "please " + strings.Repeat("x", maxApprovalText)})
	if r := call(t, ts, "POST", "/nlip", string(msg), auth("s3cret")...); r.code != 413 {
		t.Errorf("NLIP: got %d, want 413", r.code)
	}
}

func TestAgentMessagesAreShownInFull(t *testing.T) {
	ts, _ := newTestServerCfg(t, func(c *Config) { c.NLIPPolicy = map[string]string{"ai": "consent"} })
	card := nextCard(t, ts, false)
	msg, _ := json.Marshal(map[string]any{"format": "text", "subformat": "english", "content": "please " + strings.Repeat("word ", 800) + "THE-END"})
	if r := call(t, ts, "POST", "/nlip", string(msg), auth("s3cret")...); r.code != 403 {
		t.Fatalf("denied message: %d", r.code)
	}
	if c := <-card; c == nil || !strings.Contains(c["summary"].(string), "THE-END") {
		t.Error("the card does not show the end of the message")
	}
}

// ---------- how tasks end ----------

// scriptedOllama asks for these commands one after another, then answers.
func scriptedOllama(t *testing.T, commands ...string) *httptest.Server {
	step := 0
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		msg := map[string]any{"role": "assistant", "content": "All done."}
		if step < len(commands) {
			msg = map[string]any{"role": "assistant", "content": "", "tool_calls": []any{map[string]any{"function": map[string]any{
				"name": "run_command", "arguments": map[string]any{"command": commands[step], "reason": "test"}}}}}
			step++
		} else {
			step = 0
		}
		json.NewEncoder(w).Encode(map[string]any{"model": "m", "done": true, "message": msg})
	}))
	t.Cleanup(s.Close)
	return s
}

func onlyTask(t *testing.T, ts *httptest.Server) map[string]any {
	t.Helper()
	l := call(t, ts, "GET", "/api/tasks", "", auth("s3cret")...).list
	if len(l) != 1 {
		t.Fatalf("want one task, got %v", l)
	}
	return l[0]
}

func TestDeniedAndPartTasksAreNotComplete(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	ollama := scriptedOllama(t, "echo one", "echo two")
	const ask = "do two things"
	for _, c := range []struct {
		first, second   bool
		status, outcome string
	}{
		{true, true, "complete", ""}, {false, false, "pending", "denied"}, {true, false, "pending", "partial"},
	} {
		ts, _ := newClaudeTestServer(t, func(c *Config) { c.LocalURL, c.LocalModel = ollama.URL, "m" })
		go func() {
			a := <-nextCard(t, ts, c.first)
			b := <-nextCard(t, ts, c.second)
			if a["task"] != ask || b["task"] != ask {
				t.Errorf("every card must say what was asked: %v, %v", a["task"], b["task"])
			}
		}()
		r := call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"`+ask+`","aiProvider":"local"}`, auth("s3cret")...)
		task := onlyTask(t, ts)
		if task["status"] != c.status || toString(task["outcome"]) != c.outcome {
			t.Errorf("approved %v/%v: status %v, outcome %v, want %q %q (%s)", c.first, c.second, task["status"], task["outcome"], c.status, c.outcome, r.raw)
		}
	}
}

func TestFailedTaskCanBeTriedAgain(t *testing.T) {
	ollama := scriptedOllama(t)
	ts, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL, c.LocalModel = "http://127.0.0.1:1", "m" })
	call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"say hi","aiProvider":"local"}`, auth("s3cret")...)
	task := onlyTask(t, ts)
	if task["status"] != "pending" || task["outcome"] != "failed" || toString(task["result"]) == "" {
		t.Fatalf("a failed task stays open and says why: %v", task)
	}
	retry := fmt.Sprintf("/api/tasks/%v/retry", task["id"])
	app.cfg.LocalURL = ollama.URL
	if r := call(t, ts, "POST", retry, "", auth("s3cret")...); r.code != 200 {
		t.Fatalf("try again: %d %s", r.code, r.raw)
	}
	task = onlyTask(t, ts) // the same task, not a second one
	if task["status"] != "complete" || toString(task["outcome"]) != "" || !strings.Contains(toString(task["result"]), "All done.") {
		t.Errorf("after trying again: %v", task)
	}

	app.store.Exec("UPDATE tasks SET outcome = 'running'")
	if r := call(t, ts, "POST", retry, "", auth("s3cret")...); r.code != 409 {
		t.Errorf("a running task must not start twice: %d", r.code)
	}
	if r := call(t, ts, "POST", "/api/tasks/999/retry", "", auth("s3cret")...); r.code != 404 {
		t.Errorf("no such task: %d", r.code)
	}
}

func TestAgentTasksCannotBeRunAgainByTheOperator(t *testing.T) {
	ts, app := newTestServerCfg(t, nil)
	app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "from outside", AIProvider: "local", Untrusted: true, Origin: "peer"})
	if r := call(t, ts, "POST", fmt.Sprintf("/api/tasks/%v/retry", onlyTask(t, ts)["id"]), "", auth("s3cret")...); r.code != 409 {
		t.Errorf("got %d, want 409", r.code)
	}
}

func TestInterruptedTaskIsShownAsFailed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	store, _ := OpenStore(path)
	NewApp(Config{Token: "s3cret", RateLimitPerMinute: 100}, store)
	store.Exec("INSERT INTO tasks (title, status, outcome) VALUES ('was running', 'progress', 'running'), ('by hand', 'progress', '')")
	store.Close()
	store, _ = OpenStore(path)
	defer store.Close()
	NewApp(Config{Token: "s3cret", RateLimitPerMinute: 100}, store)
	rows, _ := store.Query("SELECT status, outcome FROM tasks ORDER BY id")
	if rows[0]["status"] != "pending" || rows[0]["outcome"] != "failed" || rows[1]["status"] != "progress" {
		t.Errorf("after a restart: %v", rows)
	}
}

func TestBuiltInCheckIsNotLabelledAsAModel(t *testing.T) {
	ts, app := newTestServerCfg(t, func(c *Config) { c.AIProvider = "ollama" })
	r := call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"system status"}`, auth("s3cret")...)
	if r.body["type"] != "intent" || r.body["provider"] != "built-in" {
		t.Errorf("got %s", r.raw)
	}
	for _, e := range app.RecentEvents(10) {
		if strings.Contains(strings.ToUpper(fmt.Sprint(e["model"])), "OLLAMA") {
			t.Errorf("no model was asked, but the feed says %v", e["model"])
		}
	}
}

// ---------- what survives a restart ----------

func TestAgentsSessionsAndApprovalSettingSurviveARestart(t *testing.T) {
	peer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer peer-token" {
			w.WriteHeader(401)
			return
		}
		io.WriteString(w, `{"format":"text","subformat":"english","content":"hello back"}`)
	}))
	defer peer.Close()
	path := filepath.Join(t.TempDir(), "x.sqlite")
	start := func(configured string) (*httptest.Server, func()) {
		store, err := OpenStore(path)
		if err != nil {
			t.Fatal(err)
		}
		app := NewApp(Config{Token: "s3cret", RateLimitPerMinute: 1000, NLIPConsentMode: configured}, store)
		ts := httptest.NewServer(app.Routes())
		return ts, func() { app.hub.Close(); ts.Close(); store.Close() }
	}
	get := func(ts *httptest.Server, p string) resp { return call(t, ts, "GET", p, "", auth("s3cret")...) }

	ts, stop := start("approve_host_actions")
	if l := get(ts, "/api/nlip/agents"); strings.Contains(l.raw, "8001") {
		t.Errorf("a new install must not list somebody else's device: %s", l.raw)
	}
	send := `{"target_url":"` + peer.URL + `/nlip","bearer_token":"peer-token","content":"hi"}`
	if r := call(t, ts, "POST", "/api/nlip/agents", `{"name":"My Pi","url":"`+peer.URL+`/nlip","bearer_token":"peer-token"}`, auth("s3cret")...); r.code >= 300 {
		t.Fatalf("save agent: %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/api/nlip/send", send, auth("s3cret")...); r.code != 200 {
		t.Fatalf("send: %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/api/nlip/consent", `{"mode":"strict_all"}`, auth("s3cret")...); r.code != 200 {
		t.Fatalf("set mode: %d %s", r.code, r.raw)
	}
	before := get(ts, "/api/nlip/sessions").raw
	stop()

	ts, stop = start("approve_host_actions")
	if r := get(ts, "/api/nlip/consent"); r.body["mode"] != "strict_all" {
		t.Errorf("the approval setting went back to %v", r.body["mode"])
	}
	agents := get(ts, "/api/nlip/agents")
	if !strings.Contains(agents.raw, "My Pi") || strings.Contains(agents.raw, "peer-token") {
		t.Fatalf("agents after a restart: %s", agents.raw)
	}
	if after := get(ts, "/api/nlip/sessions").raw; after != before || !strings.Contains(after, "hello back") {
		t.Errorf("sessions changed:\n%s\n%s", before, after)
	}
	id := ""
	nlipPeersMu.RLock()
	for _, p := range nlipPeers {
		if p.Name == "My Pi" {
			id = p.ID
		}
	}
	nlipPeersMu.RUnlock()
	if r := call(t, ts, "POST", "/api/nlip/send", `{"peer_id":"`+id+`","content":"again"}`, auth("s3cret")...); r.code != 200 || !strings.Contains(r.raw, "hello back") {
		t.Errorf("the saved token must still work: %d %s", r.code, r.raw)
	}
	call(t, ts, "DELETE", "/api/nlip/agents/"+id, "", auth("s3cret")...)
	stop()

	// A removed agent stays removed, and a later change in .env wins.
	ts, stop = start("auto_approve")
	defer stop()
	if l := get(ts, "/api/nlip/agents"); strings.Contains(l.raw, "My Pi") {
		t.Error("the removed agent came back")
	}
	if r := get(ts, "/api/nlip/consent"); r.body["mode"] != "auto_approve" {
		t.Errorf("a new NLIP_CONSENT_MODE must win, got %v", r.body["mode"])
	}
}

// ---------- secrets at rest ----------

func TestSecretsAtRest(t *testing.T) {
	path := filepath.Join(t.TempDir(), "x.sqlite")
	store, err := OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	// A key written by an older version keeps working and is sealed if possible.
	seed := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{7}, 32))
	if err := store.SetSetting("identity_ed25519_seed", seed); err != nil {
		t.Fatal(err)
	}
	first, err := loadOrCreateIdentity(store)
	if err != nil {
		t.Fatal(err)
	}
	stored, _ := store.Setting("identity_ed25519_seed")
	if sealed := strings.HasPrefix(stored, sealedPrefix); sealed != (runtime.GOOS == "windows") {
		t.Errorf("%s: sealed = %v", runtime.GOOS, sealed)
	}
	again, err := loadOrCreateIdentity(store)
	if err != nil || again.PublicKeyB64() != first.PublicKeyB64() {
		t.Errorf("the key must stay the same: %v", err)
	}
	store.Close()

	s, err := sealSecret("a secret")
	if err != nil {
		t.Fatal(err)
	}
	if p, err := openSecret(s); err != nil || p != "a secret" {
		t.Errorf("round trip: %q %v", p, err)
	}
	if runtime.GOOS == "windows" {
		return
	}
	os.Chmod(path, 0o644) // as older versions left it
	store, err = OpenStore(path)
	if err != nil {
		t.Fatal(err)
	}
	defer store.Close()
	store.SetSetting("x", "y")
	for _, f := range []string{path, path + "-wal", path + "-shm"} {
		if st, err := os.Stat(f); err != nil || st.Mode().Perm() != 0o600 {
			t.Errorf("%s must be readable by its owner only: %v %v", filepath.Base(f), st, err)
		}
	}
}

// ---------- schedules ----------

func TestDatesThatNeverCome(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	for expr, want := range map[string]int{
		"0 9 31 2 *": 400, "0 9 30 2 *": 400, "0 0 31 4,6,9,11 *": 400,
		"0 9 29 2 *": 201, "0 9 31 2,3 *": 201, "0 9 31 2 mon": 201, "0 9 30 4 *": 201,
	} {
		if r := call(t, ts, "POST", "/api/schedules", `{"name":"x","cron_pattern":"`+expr+`"}`, auth("s3cret")...); r.code != want {
			t.Errorf("%q: got %d, want %d (%s)", expr, r.code, want, r.raw)
		}
	}
	for _, s := range call(t, ts, "GET", "/api/schedules", "", auth("s3cret")...).list {
		if n := toString(s["next_run_at"]); n < "2020" {
			t.Errorf("%v: next run %q", s["cron_pattern"], n)
		}
	}
}

func TestNextRun(t *testing.T) {
	leap, _ := ParseCron("30 9 29 2 *")
	for from, want := range map[string]string{"2026-12-27": "2028-02-29 09:30", "2096-03-01": "2104-02-29 09:30"} {
		f, _ := time.Parse("2006-01-02", from)
		if got := leap.Next(f).Format("2006-01-02 15:04"); got != want {
			t.Errorf("after %s: %s, want %s", from, got, want)
		}
	}
	// The quick search must agree with trying every minute, also across clock changes.
	for _, zone := range []string{"UTC", "America/New_York", "Asia/Dhaka", "Australia/Lord_Howe", "America/Santiago", "Asia/Beirut"} {
		loc, err := time.LoadLocation(zone)
		if err != nil {
			t.Logf("%s: no zone data here", zone)
			continue
		}
		for _, expr := range []string{"30 2 * * *", "0 0 * * *", "15 1 8-14 3 *", "5 0 * 3,9 sun", "*/20 */6 1 * *", "59 23 * * 6"} {
			c, _ := ParseCron(expr)
			for _, from := range []time.Time{time.Date(2026, 3, 7, 12, 3, 0, 0, loc), time.Date(2026, 9, 5, 0, 30, 0, 0, loc), time.Date(2026, 10, 31, 23, 59, 0, 0, loc)} {
				want := from.Add(time.Minute)
				for !c.Matches(want) {
					want = want.Add(time.Minute)
				}
				if got := c.Next(from); !got.Equal(want) {
					t.Errorf("%s %q after %s: %s, want %s", zone, expr, from, got, want)
				}
			}
		}
	}
}

// ---------- empty input and projects ----------

func TestEmptyInputIsRefused(t *testing.T) {
	ts, app := newTestServerCfg(t, nil)
	for path, body := range map[string]string{
		"/api/tasks": `{"title":"  "}`, "/api/reminders": `{"title":"","due_at":"2027-01-01T09:00:00Z"}`, "/api/projects": `{"name":" "}`,
		"/api/schedules": `{"name":"","cron_pattern":"@daily"}`, "/api/muse/dispatch": `{"prompt":" "}`,
	} {
		if r := call(t, ts, "POST", path, body, auth("s3cret")...); r.code != 400 {
			t.Errorf("%s %s: got %d, want 400", path, body, r.code)
		}
	}
	id, _ := app.createTask(map[string]any{"title": "real"})
	if r := call(t, ts, "PATCH", fmt.Sprintf("/api/tasks/%d", id), `{"title":" "}`, auth("s3cret")...); r.code != 400 {
		t.Errorf("emptying a title: got %d, want 400", r.code)
	}
}

func TestTasksBelongToRealProjects(t *testing.T) {
	ts, _ := newTestServerCfg(t, nil)
	op := auth("s3cret")
	pid := call(t, ts, "POST", "/api/projects", `{"name":"House"}`, op...).body["id"]
	for v, want := range map[string]int{fmt.Sprint(pid): 201, `"` + fmt.Sprint(pid) + `"`: 201, "null": 201, `""`: 201, "0": 201, "999": 400, "-1": 400, "1.5": 400, `"abc"`: 400, "true": 400} {
		if r := call(t, ts, "POST", "/api/tasks", `{"title":"t","project_id":`+v+`}`, op...); r.code != want {
			t.Errorf("project_id %s: got %d, want %d (%s)", v, r.code, want, r.raw)
		}
	}
	id := call(t, ts, "POST", "/api/tasks", `{"title":"mine"}`, op...).body["id"]
	path := fmt.Sprintf("/api/tasks/%v", id)
	if r := call(t, ts, "PATCH", path, `{"project_id":999}`, op...); r.code != 400 {
		t.Errorf("moving to an unknown project: %d", r.code)
	}
	if r := call(t, ts, "PATCH", path, fmt.Sprintf(`{"project_id":%v}`, pid), op...); r.code != 200 {
		t.Errorf("moving to a project: %d %s", r.code, r.raw)
	}
	call(t, ts, "DELETE", fmt.Sprintf("/api/projects/%v", pid), "", op...)
	tasks := call(t, ts, "GET", "/api/tasks", "", op...).list
	if len(tasks) != 6 {
		t.Errorf("deleting a project must keep its tasks, %d left", len(tasks))
	}
	for _, task := range tasks {
		if task["project_id"] != nil {
			t.Errorf("task still points at the deleted project: %v", task)
		}
	}
}

// ---------- local model size ----------

func TestSmallComputersAreToldAboutASmallerModel(t *testing.T) {
	for mb, want := range map[int64]string{0: "qwen3.5:9b", 3_800: "qwen3.5:2b", 7_900: "qwen3.5:4b", 15_700: "qwen3.5:9b"} {
		if got := modelForMemory(mb); got != want {
			t.Errorf("%d MB: %s, want %s", mb, got, want)
		}
	}
	if h := smallerModelHint("http://192.168.0.9:11434", localDefaultModel); h != "" {
		t.Errorf("another computer's memory is not known: %q", h)
	}
	if h := smallerModelHint("http://127.0.0.1:11434", "my-own-choice"); h != "" {
		t.Errorf("the owner's own choice needs no hint: %q", h)
	}
}
