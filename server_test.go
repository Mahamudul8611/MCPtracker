package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func newTestServer(t *testing.T, token string) (*httptest.Server, *App) {
	t.Helper()
	cfg := loadConfig()
	cfg.Token = token
	cfg.NodeName = "test-node"
	cfg.AIProvider = "offline"
	cfg.DevicePollEvery = 0
	store, err := OpenStore(filepath.Join(t.TempDir(), "test.sqlite"))
	if err != nil {
		t.Fatal(err)
	}
	app := NewApp(cfg, store)
	ts := httptest.NewServer(app.Routes())
	t.Cleanup(func() { app.hub.Close(); ts.Close(); store.Close() })
	return ts, app
}

type resp struct {
	code int
	body map[string]any
	list []map[string]any
	raw  string
}

func call(t *testing.T, ts *httptest.Server, method, path, body string, headers ...string) resp {
	t.Helper()
	req, _ := http.NewRequest(method, ts.URL+path, strings.NewReader(body))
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
	if json.Unmarshal(b, &r.body) != nil {
		_ = json.Unmarshal(b, &r.list)
	}
	return r
}

func TestCron(t *testing.T) {
	at := func(s string) time.Time { tm, _ := time.ParseInLocation("2006-01-02 15:04", s, time.Local); return tm }
	cases := []struct {
		expr string
		when string
		want bool
	}{
		{"*/15 * * * *", "2026-11-24 10:30", true},
		{"*/15 * * * *", "2026-11-24 10:31", false},
		{"0 9 * * mon-fri", "2026-11-24 09:00", true}, // Tuesday
		{"0 9 * * sat,sun", "2026-11-24 09:00", false},
		{"0 0 * * 7", "2026-11-29 00:00", true}, // Sunday as 7
		{"0-30/10 * * * *", "2026-11-24 10:20", true},
		{"0-30/10 * * * *", "2026-11-24 10:40", false},
		{"@daily", "2026-11-24 00:00", true},
		{"0 12 1 * 1", "2026-11-24 12:00", false}, // neither 1st nor Monday
		{"0 12 1 * 2", "2026-11-24 12:00", true},  // Tuesday -> OR rule
	}
	for _, c := range cases {
		cr, err := ParseCron(c.expr)
		if err != nil {
			t.Fatalf("%s: %v", c.expr, err)
		}
		if got := cr.Matches(at(c.when)); got != c.want {
			t.Errorf("%s @ %s = %v, want %v", c.expr, c.when, got, c.want)
		}
	}
	for _, bad := range []string{"", "* * * *", "61 * * * *", "*/0 * * * *", "a b c d e", "5-1 * * * *"} {
		if _, err := ParseCron(bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	c, _ := ParseCron("30 8 * * *")
	if n := c.Next(at("2026-11-24 09:00")); n.Format("2006-01-02 15:04") != "2026-11-25 08:30" {
		t.Errorf("Next = %v", n)
	}
}

func TestTasksCRUDAndValidation(t *testing.T) {
	ts, _ := newTestServer(t, "")
	r := call(t, ts, "POST", "/api/tasks", `{"title":"Backup Pi","priority":"high"}`)
	if r.code != 201 {
		t.Fatalf("create: %d %s", r.code, r.raw)
	}
	id := int(r.body["id"].(float64))
	if r := call(t, ts, "POST", "/api/tasks", `{"title":"x","status":"bogus"}`); r.code != 400 {
		t.Errorf("bad status should be 400, got %d", r.code)
	}
	if r := call(t, ts, "PATCH", fmt.Sprintf("/api/tasks/%d", id), `{"status":"progress","result":"halfway"}`); r.code != 200 {
		t.Errorf("patch: %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "PATCH", "/api/tasks/99999", `{"status":"complete"}`); r.code != 404 {
		t.Errorf("patch missing should 404, got %d", r.code)
	}
	r = call(t, ts, "GET", "/api/tasks?status=progress", "")
	if len(r.list) != 1 || r.list[0]["result"] != "halfway" {
		t.Fatalf("list: %s", r.raw)
	}
	if ts := r.list[0]["created_at"].(string); !strings.HasSuffix(ts, "Z") {
		t.Errorf("timestamp should be UTC ISO with Z, got %q", ts)
	}
	if r := call(t, ts, "DELETE", fmt.Sprintf("/api/tasks/%d", id), ""); r.code != 200 {
		t.Errorf("delete: %d", r.code)
	}
	if r := call(t, ts, "DELETE", fmt.Sprintf("/api/tasks/%d", id), ""); r.code != 404 {
		t.Errorf("second delete should 404, got %d", r.code)
	}
	if r := call(t, ts, "GET", "/api/nope", ""); r.code != 404 || r.body["error"] == nil {
		t.Errorf("unknown api route should be JSON 404: %d %s", r.code, r.raw)
	}
}

func TestProjectsRemindersSchedulesDevices(t *testing.T) {
	ts, _ := newTestServer(t, "")
	if r := call(t, ts, "POST", "/api/projects", `{"name":"Home Lab"}`); r.code != 201 {
		t.Fatalf("project: %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/api/projects", `{"name":"Home Lab"}`); r.code != 409 {
		t.Errorf("duplicate project should be 409, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/api/reminders", `{"title":""}`); r.code != 400 {
		t.Errorf("empty reminder should be 400, got %d", r.code)
	}
	r := call(t, ts, "POST", "/api/reminders", `{"title":"Check backups","due_at":"2099-01-01T10:00"}`)
	if r.code != 201 || !strings.HasSuffix(r.body["due_at"].(string), "Z") {
		t.Fatalf("reminder: %d %s", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/api/schedules", `{"name":"x","cron_pattern":"99 * * * *"}`); r.code != 400 {
		t.Errorf("bad cron should be 400, got %d", r.code)
	}
	r = call(t, ts, "POST", "/api/schedules", `{"name":"Status","cron_pattern":"*/5 * * * *","command":"muse: uptime"}`)
	if r.code != 201 {
		t.Fatalf("schedule: %d %s", r.code, r.raw)
	}
	sid := int(r.body["id"].(float64))
	r = call(t, ts, "POST", fmt.Sprintf("/api/schedules/%d/run", sid), "")
	if r.code != 200 || !strings.Contains(fmt.Sprint(r.body["result"]), "uptime") {
		t.Errorf("run schedule: %d %s", r.code, r.raw)
	}
	r = call(t, ts, "GET", "/api/schedules", "")
	if len(r.list) != 1 || r.list[0]["next_run_at"] == nil || r.list[0]["last_result"] == nil {
		t.Errorf("schedules list: %s", r.raw)
	}
	r = call(t, ts, "POST", "/api/schedules", `{"name":"sh","cron_pattern":"@hourly","command":"shell: echo hi"}`)
	r = call(t, ts, "POST", fmt.Sprintf("/api/schedules/%d/run", int(r.body["id"].(float64))), "")
	if !strings.Contains(fmt.Sprint(r.body["result"]), "Blocked") {
		t.Errorf("shell schedules must be blocked by default: %s", r.raw)
	}
	if r := call(t, ts, "POST", "/api/devices", `{"hostname":"pi","ip_address":"-c 1000 x"}`); r.code != 400 {
		t.Errorf("flag-like ip should be rejected, got %d", r.code)
	}
	r = call(t, ts, "POST", "/api/devices", `{"hostname":"loop","ip_address":"127.0.0.1"}`)
	if r.code != 201 {
		t.Fatalf("device: %d %s", r.code, r.raw)
	}
	r = call(t, ts, "POST", "/api/devices/ping", fmt.Sprintf(`{"id":%d}`, int(r.body["id"].(float64))))
	if r.body["status"] != "online" {
		t.Errorf("127.0.0.1 should ping online: %s", r.raw)
	}
}

func TestDispatchOfflineCreatesTask(t *testing.T) {
	ts, _ := newTestServer(t, "")
	r := call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"memory usage","aiProvider":"offline"}`)
	if r.code != 200 || r.body["type"] != "intent" || !strings.Contains(fmt.Sprint(r.body["answer"]), "RAM used") {
		t.Fatalf("dispatch: %d %s", r.code, r.raw)
	}
	r = call(t, ts, "GET", "/api/tasks?status=complete", "")
	if len(r.list) != 1 || !strings.Contains(fmt.Sprint(r.list[0]["result"]), "RAM used") {
		t.Errorf("dispatch should leave a completed task with the answer: %s", r.raw)
	}
	if r := call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"  "}`); r.code != 400 {
		t.Errorf("empty prompt should be 400, got %d", r.code)
	}
	r = call(t, ts, "POST", "/api/muse/dispatch", `{"prompt":"hello","aiProvider":"meta"}`)
	if r.body["status"] != "error" {
		t.Errorf("unconfigured meta should return a clear error: %s", r.raw)
	}
}

func TestMCPProtocol(t *testing.T) {
	ts, _ := newTestServer(t, "")
	// initialize returns a session id and instructions
	req, _ := http.NewRequest("POST", ts.URL+"/mcp", strings.NewReader(
		`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","clientInfo":{"name":"test-client","version":"1.0"}}}`))
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	var init map[string]any
	json.NewDecoder(res.Body).Decode(&init)
	res.Body.Close()
	sid := res.Header.Get("Mcp-Session-Id")
	result := init["result"].(map[string]any)
	if sid == "" || result["protocolVersion"] != "2025-06-18" || result["instructions"] == nil {
		t.Fatalf("initialize: sid=%q %v", sid, init)
	}
	// notification -> 202, no body
	if r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","method":"notifications/initialized"}`); r.code != 202 || r.raw != "" {
		t.Errorf("notification: %d %q", r.code, r.raw)
	}
	if r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":2,"method":"ping"}`); r.body["result"] == nil {
		t.Errorf("ping: %s", r.raw)
	}
	r := call(t, ts, "POST", "/api/mcp/rpc", `{"jsonrpc":"2.0","id":3,"method":"tools/list"}`)
	tools := r.body["result"].(map[string]any)["tools"].([]any)
	if len(tools) != len(mcpTools) {
		t.Errorf("tools/list returned %d tools", len(tools))
	}
	// report_live_activity with sync_task creates a task and labels the session's client
	r = call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"report_live_activity","arguments":{"action_message":"CURRENTLY I AM OPENING THE MUSIC FOLDER","progress":"35","sync_task":true}}}`,
		"Mcp-Session-Id", sid)
	text := r.body["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var ev McpEvent
	json.Unmarshal([]byte(text), &ev)
	if ev.TaskID == nil || ev.Progress != 35 || !strings.HasPrefix(ev.Model, "test-client") {
		t.Errorf("report_live_activity: %s", text)
	}
	// tool errors come back as isError results, unknown tools as protocol errors
	r = call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"report_live_activity","arguments":{}}}`)
	if r.body["result"].(map[string]any)["isError"] != true {
		t.Errorf("missing action_message should be isError: %s", r.raw)
	}
	if r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"nope"}}`); r.body["error"] == nil {
		t.Errorf("unknown tool should be an error: %s", r.raw)
	}
	// batch with one notification -> one response
	r = call(t, ts, "POST", "/mcp", `[{"jsonrpc":"2.0","id":7,"method":"ping"},{"jsonrpc":"2.0","method":"notifications/x"}]`)
	if len(r.list) != 1 {
		t.Errorf("batch: %s", r.raw)
	}
	if r := call(t, ts, "POST", "/mcp", `{bad json`); r.body["error"] == nil {
		t.Errorf("parse error expected: %s", r.raw)
	}
	r = call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":8,"method":"tools/call","params":{"name":"create_task","arguments":{"title":"From MCP"}}}`)
	if !strings.Contains(r.raw, "task_id") {
		t.Errorf("create_task: %s", r.raw)
	}
}

func TestAuthAndCSRF(t *testing.T) {
	ts, _ := newTestServer(t, "s3cret")
	if r := call(t, ts, "GET", "/api/health", ""); r.code != 200 || r.body["authRequired"] != true {
		t.Errorf("health must be public: %d", r.code)
	}
	if r := call(t, ts, "GET", "/api/tasks", ""); r.code != 401 {
		t.Errorf("no token should be 401, got %d", r.code)
	}
	if r := call(t, ts, "GET", "/api/tasks", "", "Authorization", "Bearer wrong"); r.code != 401 {
		t.Errorf("wrong token should be 401, got %d", r.code)
	}
	if r := call(t, ts, "GET", "/api/tasks", "", "Authorization", "Bearer s3cret"); r.code != 200 {
		t.Errorf("right token should be 200, got %d", r.code)
	}
	// G2: tokens in the URL are refused unless MCPTRACKER_ALLOW_QUERY_TOKEN=1.
	if r := call(t, ts, "GET", "/api/tasks?token=s3cret", ""); r.code != 401 {
		t.Errorf("query token should be refused (401), got %d", r.code)
	}
	if r := call(t, ts, "POST", "/mcp", `{"jsonrpc":"2.0","id":1,"method":"ping"}`); r.code != 401 {
		t.Errorf("/mcp must require the token, got %d", r.code)
	}
	if r := call(t, ts, "POST", "/api/tasks", `{"title":"x"}`, "Authorization", "Bearer s3cret", "Origin", "https://evil.example"); r.code != 403 {
		t.Errorf("cross-site POST should be 403, got %d", r.code)
	}
	req, _ := http.NewRequest("POST", ts.URL+"/api/tasks", strings.NewReader(`{"title":"x"}`))
	req.Header.Set("Content-Type", "text/plain")
	req.Header.Set("Authorization", "Bearer s3cret")
	res, _ := http.DefaultClient.Do(req)
	if res.StatusCode != 415 {
		t.Errorf("text/plain body should be 415, got %d", res.StatusCode)
	}
	res.Body.Close()
}

func TestLiveStream(t *testing.T) {
	ts, _ := newTestServer(t, "")
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	req, _ := http.NewRequestWithContext(ctx, "GET", ts.URL+"/api/mcp/stream", nil)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer res.Body.Close()
	if ct := res.Header.Get("Content-Type"); ct != "text/event-stream" {
		t.Fatalf("content-type %q", ct)
	}
	rd := bufio.NewReader(res.Body)
	readFrame := func() (event, data string) {
		for {
			line, err := rd.ReadString('\n')
			if err != nil {
				t.Fatalf("stream read: %v", err)
			}
			line = strings.TrimRight(line, "\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				event = line[7:]
			case strings.HasPrefix(line, "data: "):
				data = line[6:]
			case line == "" && data != "":
				return
			}
		}
	}
	if ev, data := readFrame(); ev != "init" || !strings.Contains(data, `"connected":true`) {
		t.Fatalf("first frame should be init, got %q %s", ev, data)
	}
	start := time.Now()
	go postAsync(ts.URL+"/api/mcp/events", `{"model":"Llama","action_message":"OPENING MUSIC","progress":40}`)
	ev, data := readFrame()
	if ev != "" || !strings.Contains(data, "OPENING MUSIC") {
		t.Fatalf("expected activity event, got %q %s", ev, data)
	}
	if d := time.Since(start); d > time.Second {
		t.Errorf("event took %v to arrive", d)
	}
	go postAsync(ts.URL+"/api/tasks", `{"title":"live"}`)
	if ev, data := readFrame(); ev != "change" || !strings.Contains(data, "tasks") {
		t.Errorf("expected change event, got %q %s", ev, data)
	}
}

func TestReminderFires(t *testing.T) {
	ts, app := newTestServer(t, "")
	call(t, ts, "POST", "/api/reminders", `{"title":"now","due_at":"2000-01-01T00:00:00Z"}`)
	app.checkReminders()
	r := call(t, ts, "GET", "/api/reminders", "")
	if len(r.list) != 1 || r.list[0]["is_done"] != float64(1) {
		t.Errorf("due reminder should be marked done: %s", r.raw)
	}
}

// postAsync is safe to call from a goroutine (no t.Fatal).
func postAsync(url, body string) {
	if res, err := http.Post(url, "application/json", strings.NewReader(body)); err == nil {
		res.Body.Close()
	}
}
