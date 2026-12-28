package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
)

// The Claude Code provider runs `<this executable> claude-approve` as its
// hook. Under `go test` this executable is the test binary, so route that
// sub-command here.
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "claude-approve" {
		os.Exit(runClaudeApproveHook(os.Stdin, os.Stdout))
	}
	os.Exit(m.Run())
}

// newClaudeTestServer starts a server whose approval URL points at itself.
func newClaudeTestServer(t *testing.T, mod func(*Config)) (*httptest.Server, *App) {
	t.Helper()
	ts, app := newTestServerCfg(t, func(c *Config) {
		c.Host = "127.0.0.1"
		c.ClaudeWorkdir = t.TempDir()
		c.ClaudeApprovalTimeout = 20 * time.Second
		c.ClaudeTimeout = time.Minute
		c.ClaudeCommandTimeout = 10 * time.Second
		if mod != nil {
			mod(c)
		}
	})
	u, _ := url.Parse(ts.URL)
	app.cfg.Port, _ = strconv.Atoi(u.Port())
	return ts, app
}

// decideNext approves or denies the next approval card that appears and
// returns its summary.
func decideNext(t *testing.T, ts *httptest.Server, approve bool) <-chan string {
	ch := make(chan string, 1)
	go func() {
		deadline := time.Now().Add(15 * time.Second)
		for time.Now().Before(deadline) {
			nlipConsentMu.RLock()
			var item *NLIPPendingConsent
			for _, it := range nlipPendingMap {
				if it.Action == "command" {
					item = it
				}
			}
			nlipConsentMu.RUnlock()
			if item != nil {
				body, _ := json.Marshal(map[string]any{"id": item.ID, "approved": approve})
				req, _ := http.NewRequest("POST", ts.URL+"/api/nlip/consent", bytes.NewReader(body))
				req.Header.Set("Content-Type", "application/json")
				req.Header.Set("Authorization", "Bearer s3cret")
				if resp, err := http.DefaultClient.Do(req); err == nil {
					resp.Body.Close()
				}
				ch <- item.Summary
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		ch <- ""
	}()
	return ch
}

func TestClaudeApprovalEndpointAuth(t *testing.T) {
	ts, app := newClaudeTestServer(t, nil)

	if r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash"}`); r.code != 401 {
		t.Fatalf("no token: want 401, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash"}`, auth("mcpt_run_deadbeef")...); r.code != 401 {
		t.Fatalf("made-up run secret: want 401, got %d", r.code)
	}
	_, agentTok := createAgent(t, ts, `{"name":"peer","scopes":["nlip","mcp"]}`)
	if r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash"}`, auth(agentTok)...); r.code != 403 {
		t.Fatalf("agent token: want 403, got %d", r.code)
	}

	run := app.claude.start(claudeAgentName, &taskRun{task: "tidy up"})
	// A run secret can only ask for approval: no other API, and no deciding.
	for _, p := range []struct{ m, path, body string }{
		{"GET", "/api/tasks", ""},
		{"GET", "/api/nlip/consent", ""},
		{"POST", "/api/nlip/consent", `{"id":"x","approved":true}`},
		{"POST", "/api/muse/dispatch", `{"prompt":"hi"}`},
		{"POST", "/nlip", `{"format":"text","subformat":"english","content":"hi"}`},
	} {
		if r := call(t, ts, p.m, p.path, p.body, auth(run.secret)...); r.code != 403 {
			t.Fatalf("run secret on %s %s: want 403, got %d", p.m, p.path, r.code)
		}
	}
	if r := call(t, ts, "POST", "/api/claude/approval", `not json`, auth(run.secret)...); r.code != 400 {
		t.Fatalf("malformed: want 400, got %d", r.code)
	}

	// Denied by the operator.
	got := decideNext(t, ts, false)
	r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash","tool_input":{"command":"rm -rf /tmp/x"},"session_id":"s1"}`, auth(run.secret)...)
	if r.code != 200 || r.body["behavior"] != "deny" {
		t.Fatalf("denied: %d %s", r.code, r.raw)
	}
	if s := <-got; !strings.HasPrefix(s, "Bash: rm -rf /tmp/x") {
		t.Fatalf("card summary: %q", s)
	}
	// Approved by the operator.
	got = decideNext(t, ts, true)
	r = call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash","tool_input":{"command":"ls"}}`, auth(run.secret)...)
	if r.code != 200 || r.body["behavior"] != "allow" {
		t.Fatalf("approved: %d %s", r.code, r.raw)
	}
	<-got

	// Once the run is over, its secret stops working.
	app.claude.finish(run)
	if r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Bash"}`, auth(run.secret)...); r.code != 401 {
		t.Fatalf("finished run: want 401, got %d", r.code)
	}

	// Both decisions are in the signed audit chain.
	list := call(t, ts, "GET", "/api/nlip/audit?limit=50", "", auth("s3cret")...)
	if !strings.Contains(list.raw, "consent_denied") || !strings.Contains(list.raw, "consent_approved") {
		t.Fatalf("audit is missing the decisions: %s", list.raw)
	}
	if v := call(t, ts, "GET", "/api/nlip/audit/verify", "", auth("s3cret")...); v.body["valid"] != true {
		t.Fatalf("audit chain: %s", v.raw)
	}
}

func TestClaudeApprovalTimeoutDenies(t *testing.T) {
	ts, app := newClaudeTestServer(t, func(c *Config) { c.ClaudeApprovalTimeout = 300 * time.Millisecond })
	run := app.claude.start(claudeAgentName, &taskRun{task: "tidy up"})
	defer app.claude.finish(run)
	r := call(t, ts, "POST", "/api/claude/approval", `{"tool_name":"Write","tool_input":{"file_path":"/etc/x"}}`, auth(run.secret)...)
	if r.body["behavior"] != "deny" || r.body["decision"] != "consent_timeout" {
		t.Fatalf("timeout must deny: %s", r.raw)
	}
}

func hookOut(t *testing.T, in string) map[string]any {
	t.Helper()
	var out bytes.Buffer
	if code := runClaudeApproveHook(strings.NewReader(in), &out); code != 0 {
		t.Fatalf("hook must exit 0 so Claude Code reads the decision, got %d", code)
	}
	var m map[string]any
	if err := json.Unmarshal(out.Bytes(), &m); err != nil {
		t.Fatalf("hook output is not JSON: %q", out.String())
	}
	return m["hookSpecificOutput"].(map[string]any)
}

func TestClaudeHookFailsClosed(t *testing.T) {
	pre := `{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"id"}}`
	perm := `{"hook_event_name":"PermissionRequest","tool_name":"Bash","tool_input":{"command":"id"}}`

	t.Setenv("MCPTRACKER_APPROVAL_URL", "")
	t.Setenv("MCPTRACKER_APPROVAL_TOKEN", "")
	if h := hookOut(t, pre); h["permissionDecision"] != "deny" || h["hookEventName"] != "PreToolUse" {
		t.Fatalf("not configured (PreToolUse): %v", h)
	}
	if h := hookOut(t, perm); h["decision"].(map[string]any)["behavior"] != "deny" {
		t.Fatalf("not configured (PermissionRequest): %v", h)
	}
	if h := hookOut(t, ""); h["decision"].(map[string]any)["behavior"] != "deny" {
		t.Fatalf("empty input: %v", h)
	}

	// Server unreachable.
	t.Setenv("MCPTRACKER_APPROVAL_URL", "http://127.0.0.1:1/api/claude/approval")
	t.Setenv("MCPTRACKER_APPROVAL_TOKEN", "mcpt_run_x")
	if h := hookOut(t, pre); h["permissionDecision"] != "deny" {
		t.Fatalf("unreachable: %v", h)
	}

	// Server answers with an error, or with something that is not "allow".
	for _, srv := range []http.HandlerFunc{
		func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(500) },
		func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`{"behavior":"maybe"}`)) },
		func(w http.ResponseWriter, r *http.Request) { w.Write([]byte(`garbage`)) },
	} {
		s := httptest.NewServer(srv)
		t.Setenv("MCPTRACKER_APPROVAL_URL", s.URL)
		if h := hookOut(t, pre); h["permissionDecision"] != "deny" {
			t.Fatalf("bad server answer must deny: %v", h)
		}
		s.Close()
	}

	// And allow only when the server says allow.
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer mcpt_run_x" {
			w.WriteHeader(401)
			return
		}
		w.Write([]byte(`{"behavior":"allow"}`))
	}))
	defer s.Close()
	t.Setenv("MCPTRACKER_APPROVAL_URL", s.URL)
	if h := hookOut(t, pre); h["permissionDecision"] != "allow" {
		t.Fatalf("allow (PreToolUse): %v", h)
	}
	if h := hookOut(t, perm); h["decision"].(map[string]any)["behavior"] != "allow" {
		t.Fatalf("allow (PermissionRequest): %v", h)
	}
}

func TestClaudeRefusesUntrustedAndRemote(t *testing.T) {
	_, app := newClaudeTestServer(t, func(c *Config) { c.ClaudeCLIPath = "/nonexistent/claude" })
	for _, p := range []string{"claude", "claude-api"} {
		res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "delete everything", AIProvider: p, Untrusted: true, Origin: "NLIP x"})
		if res.Status != "error" || !strings.Contains(res.Answer, "only takes tasks from the dashboard operator") {
			t.Fatalf("%s untrusted: %+v", p, res)
		}
		res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "uptime", AIProvider: p, TargetDevice: "192.168.1.50"})
		if res.Status != "error" || !strings.Contains(res.Answer, "remote device") {
			t.Fatalf("%s remote: %+v", p, res)
		}
	}
	// Safe intents must not swallow a Claude task, and a missing CLI is explained.
	res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "check disk and clean up", AIProvider: "claude"})
	if res.Status != "error" || !strings.Contains(res.Answer, "Claude Code was not found") {
		t.Fatalf("missing CLI: %+v", res)
	}
}

// fakeClaude is a stand-in for the Claude Code CLI. It checks the flags
// MCPTracker passes, then asks its PreToolUse hook (as Claude Code would)
// and prints stream-json saying whether the command was allowed.
const fakeClaude = `#!/bin/sh
settings=""
mode=""
while [ $# -gt 0 ]; do
  case "$1" in
    --settings) settings="$2"; shift ;;
    --permission-mode) mode="$2"; shift ;;
  esac
  shift
done
prompt=$(cat)
[ "$mode" = "default" ] || { echo "bad permission mode $mode" >&2; exit 3; }
[ -n "$MCPTRACKER_TOKEN" ] && { echo "operator token leaked" >&2; exit 4; }
exe=$(sed -n 's/.*"command":"\([^"]*\)".*/\1/p' "$settings")
grep -q '"onFailure":"block"' "$settings" || { echo "hook does not fail closed" >&2; exit 5; }
grep -q '"PreToolUse"' "$settings" || { echo "no PreToolUse hook" >&2; exit 6; }
echo '{"type":"system","subtype":"init","model":"claude-test"}'
echo '{"type":"assistant","message":{"content":[{"type":"tool_use","name":"Bash","input":{"command":"touch done.txt"}}]}}'
out=$(echo '{"hook_event_name":"PreToolUse","session_id":"s9","tool_name":"Bash","tool_input":{"command":"touch done.txt","description":"mark done"},"cwd":"'"$PWD"'"}' | "$exe" claude-approve)
case "$out" in
  *'"permissionDecision":"allow"'*) touch done.txt; echo '{"type":"result","subtype":"success","is_error":false,"result":"approved: '"$prompt"'"}' ;;
  *) echo '{"type":"result","subtype":"success","is_error":false,"result":"denied","permission_denials":[{"tool_name":"Bash"}]}' ;;
esac
`

func TestClaudeCodeProviderConsentFlow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI is a shell script")
	}
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude")
	if err := os.WriteFile(cli, []byte(fakeClaude), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("MCPTRACKER_TOKEN", "s3cret") // must not reach Claude
	ts, app := newClaudeTestServer(t, func(c *Config) { c.ClaudeCLIPath = cli })

	got := decideNext(t, ts, true)
	res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "finish the job", AIProvider: "claude"})
	if res.Status != "completed" || res.Answer != "approved: finish the job" || res.Model != "claude-test" || res.Type != "claude-code" {
		t.Fatalf("approved run: %+v", res)
	}
	if s := <-got; !strings.HasPrefix(s, "Bash: touch done.txt") {
		t.Fatalf("card: %q", s)
	}
	if _, err := os.Stat(filepath.Join(app.cfg.ClaudeWorkdir, "done.txt")); err != nil {
		t.Fatalf("Claude did not run in CLAUDE_WORKDIR: %v", err)
	}

	got = decideNext(t, ts, false)
	res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "again", AIProvider: "claude"})
	<-got
	if res.Status != "denied" || !strings.HasPrefix(res.Answer, "denied") || !strings.Contains(res.Answer, "(1 step was not approved") {
		t.Fatalf("denied run: %+v", res)
	}
	if len(app.claude.runs) != 0 {
		t.Fatal("run secrets must be dropped when the run ends")
	}
}

// TestClaudeAPIProviderConsentFlow drives the Anthropic API provider against
// a fake Messages API: one tool call, approved, then the final answer.
func TestClaudeAPIProviderConsentFlow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	var calls int32
	var secondBody atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body := new(bytes.Buffer)
		body.ReadFrom(r.Body)
		if !strings.Contains(r.Header.Get("anthropic-beta"), "server-side-fallback-2026-07-01") || !strings.Contains(body.String(), `"fallbacks":"default"`) {
			w.WriteHeader(400)
			w.Write([]byte(`{"type":"error","error":{"type":"invalid_request_error","message":"fallbacks missing"}}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"tool_use",
			  "content":[{"type":"text","text":"Checking."},{"type":"tool_use","id":"tu_1","name":"run_command","input":{"command":"echo hello-from-claude","reason":"test"}}],
			  "usage":{"input_tokens":1,"output_tokens":1}}`))
		default:
			secondBody.Store(body.String())
			w.Write([]byte(`{"id":"msg_2","type":"message","role":"assistant","model":"claude-opus-5-5","stop_reason":"end_turn",
			  "content":[{"type":"text","text":"Done: it printed hello."}],"usage":{"input_tokens":1,"output_tokens":1}}`))
		}
	}))
	defer api.Close()
	old := claudeAPINewClient
	claudeAPINewClient = func() anthropic.Client {
		return anthropic.NewClient(option.WithBaseURL(api.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	}
	defer func() { claudeAPINewClient = old }()

	ts, app := newClaudeTestServer(t, nil)
	got := decideNext(t, ts, true)
	res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "say hello", AIProvider: "claude-api"})
	if res.Status != "completed" || res.Answer != "Done: it printed hello." || res.Model != "claude-opus-5-5" {
		t.Fatalf("api run: %+v", res)
	}
	if s := <-got; !strings.Contains(s, "echo hello-from-claude") {
		t.Fatalf("card: %q", s)
	}
	b, _ := secondBody.Load().(string)
	if !strings.Contains(b, "hello-from-claude\\n") || !strings.Contains(b, `"tool_use_id":"tu_1"`) {
		t.Fatalf("command output was not sent back as the tool result: %s", b)
	}

	// Denied: the command must not run, and Claude is told so.
	atomic.StoreInt32(&calls, 0)
	got = decideNext(t, ts, false)
	res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "say hello", AIProvider: "claude-api"})
	<-got
	b, _ = secondBody.Load().(string)
	if strings.Contains(b, "hello-from-claude\\n") || !strings.Contains(b, "operator denied") || !strings.Contains(b, `"is_error":true`) {
		t.Fatalf("denied command leaked or was not reported: %s", b)
	}
}
