package main

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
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

const tinyPNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNk+M9QDwADhgGAWjR9awAAAABJRU5ErkJggg=="

// chatOllama is a fake Ollama that streams an answer and records each request.
func chatOllama(t *testing.T, last *atomic.Value, hold <-chan struct{}) *httptest.Server {
	s := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/tags" {
			io.WriteString(w, `{"models":[
				{"name":"nomic-embed-text:latest","size":1,"details":{"family":"nomic-bert"}},
				{"name":"gemma4:latest","size":3300000000,"details":{"family":"gemma4","parameter_size":"4B"}},
				{"name":"gpt-oss:120b-cloud","size":300,"remote_host":"https://ollama.com","details":{"family":"gptoss"}},
				{"name":"qwen3.5:9b","size":6600000000,"details":{"family":"qwen35","parameter_size":"9B"}}]}`)
			return
		}
		b, _ := io.ReadAll(r.Body)
		if strings.Contains(string(b), `"model":"plain"`) && strings.Contains(string(b), `"think"`) {
			w.WriteHeader(400)
			io.WriteString(w, `{"error":"\"plain\" does not support thinking"}`)
			return
		}
		last.Store(string(b))
		io.WriteString(w, `{"message":{"role":"assistant","content":"","thinking":"Let me see."},"done":false}`+"\n")
		io.WriteString(w, `{"message":{"role":"assistant","content":"Hello "},"done":false}`+"\n")
		w.(http.Flusher).Flush()
		if hold != nil {
			select {
			case <-hold:
			case <-r.Context().Done():
				return
			}
		}
		io.WriteString(w, `{"message":{"role":"assistant","content":"there."},"done":true,"done_reason":"stop"}`+"\n")
	}))
	t.Cleanup(s.Close)
	return s
}

func newChat(t *testing.T, ts *httptest.Server, body string) string {
	t.Helper()
	r := call(t, ts, "POST", "/api/chats", body, auth("s3cret")...)
	if r.code != 201 {
		t.Fatalf("create chat: %d %s", r.code, r.raw)
	}
	return fmt.Sprintf("/api/chats/%v", r.body["id"])
}

// waitReply reads the live stream to its end and returns the streamed text and
// the saved last message.
func waitReply(t *testing.T, ts *httptest.Server, chat string) (string, map[string]any) {
	t.Helper()
	req, _ := http.NewRequest("GET", ts.URL+chat+"/stream", nil)
	req.Header.Set("Authorization", "Bearer s3cret")
	resp, err := (&http.Client{Timeout: 20 * time.Second}).Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(resp.Body)
	if !strings.Contains(string(raw), "event: done") {
		t.Fatalf("stream did not finish: %s", raw)
	}
	streamed := ""
	for _, line := range strings.Split(string(raw), "\n") {
		var d struct{ Text string }
		if data, ok := strings.CutPrefix(line, "data: "); ok && json.Unmarshal([]byte(data), &d) == nil {
			streamed += d.Text
		}
	}
	msgs := getChat(t, ts, chat)["messages"].([]any)
	return streamed, msgs[len(msgs)-1].(map[string]any)
}

func getChat(t *testing.T, ts *httptest.Server, chat string) map[string]any {
	t.Helper()
	r := call(t, ts, "GET", chat, "", auth("s3cret")...)
	if r.code != 200 {
		t.Fatalf("get chat: %d %s", r.code, r.raw)
	}
	return r.body
}

func TestChatLocalConversation(t *testing.T) {
	var last atomic.Value
	api := chatOllama(t, &last, nil)
	ts, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL = api.URL; c.LocalThink = true })
	p := call(t, ts, "POST", "/api/projects", `{"name":"Garden"}`, auth("s3cret")...)
	chat := newChat(t, ts, fmt.Sprintf(`{"title":"Say hi","project_id":%v}`, p.body["id"]))

	file := base64.StdEncoding.EncodeToString([]byte("tomatoes: 4"))
	r := call(t, ts, "POST", chat+"/messages", `{"content":"hi","provider":"local","model":"qwen3.5:9b","files":[
		{"name":"C:\\x\\plan.txt","data":"`+file+`"},{"name":"a.png","data":"`+tinyPNG+`"}]}`, auth("s3cret")...)
	if r.code != 202 {
		t.Fatalf("send: %d %s", r.code, r.raw)
	}
	streamed, msg := waitReply(t, ts, chat)
	if streamed != "Hello there." || msg["content"] != "Hello there." || msg["thinking"] != "Let me see." || msg["status"] != "done" || msg["model"] != "qwen3.5:9b" {
		t.Fatalf("reply: %q %v", streamed, msg)
	}
	b := last.Load().(string)
	for _, want := range []string{"tomatoes: 4", `plan.txt`, `"images":["` + tinyPNG, "Garden", `"num_ctx"`} {
		if !strings.Contains(b, want) {
			t.Fatalf("model did not get %q: %s", want, b)
		}
	}
	if strings.Contains(b, `"tools"`) {
		t.Fatal("a chat must not offer tools")
	}

	// The next turn carries the history. A model without thinking still works.
	call(t, ts, "POST", chat+"/messages", `{"content":"and now?","provider":"local","model":"plain"}`, auth("s3cret")...)
	waitReply(t, ts, chat)
	if b = last.Load().(string); !strings.Contains(b, "Hello there.") || !strings.Contains(b, "and now?") {
		t.Fatalf("history missing: %s", b)
	}
	// Retry replaces the last reply only.
	if r := call(t, ts, "POST", chat+"/retry", `{"provider":"local","model":"qwen3.5:9b"}`, auth("s3cret")...); r.code != 202 {
		t.Fatalf("retry: %d %s", r.code, r.raw)
	}
	waitReply(t, ts, chat)
	if n := len(getChat(t, ts, chat)["messages"].([]any)); n != 4 {
		t.Fatalf("messages after retry: %d", n)
	}
	// Chats are not tasks and leave the activity feed alone.
	if rows, _ := app.store.Query("SELECT id FROM tasks"); len(rows) != 0 {
		t.Fatal("a chat created a task")
	}

	// Search looks in titles and messages; % is an ordinary character.
	for q, want := range map[string]int{"SAY": 1, "and+now": 1, "nothing-here": 0, "%25": 0} {
		if r := call(t, ts, "GET", "/api/chats?q="+q, "", auth("s3cret")...); strings.Count(r.raw, `"title"`) != want {
			t.Fatalf("search %q: %s", q, r.raw)
		}
	}
	if r := call(t, ts, "GET", "/api/chat-library", "", auth("s3cret")...); len(r.body["files"].([]any)) != 2 {
		t.Fatalf("library: %s", r.raw)
	}

	// Deleting the project keeps the chat; deleting the chat removes everything.
	call(t, ts, "DELETE", fmt.Sprintf("/api/projects/%v", p.body["id"]), "", auth("s3cret")...)
	if c := getChat(t, ts, chat); c["project_id"] != nil {
		t.Fatalf("chat still in a deleted project: %v", c)
	}
	call(t, ts, "DELETE", chat, "", auth("s3cret")...)
	for _, table := range []string{"chats", "chat_messages", "chat_files"} {
		if rows, _ := app.store.Query("SELECT id FROM " + table); len(rows) != 0 {
			t.Fatalf("%s not empty after delete", table)
		}
	}
}

func TestChatStopBusyAndDelete(t *testing.T) {
	var last atomic.Value
	api := chatOllama(t, &last, make(chan struct{}))
	ts, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL = api.URL })
	start := func() string {
		chat := newChat(t, ts, `{"title":"x"}`)
		call(t, ts, "POST", chat+"/messages", `{"content":"hi","provider":"local"}`, auth("s3cret")...)
		id, _ := app.store.QueryOne("SELECT MAX(id) AS id FROM chats")
		for i := 0; i < 500; i++ { // until the first words are in
			if run := app.chats.get(id["id"].(int64)); run != nil {
				if text, _, _, _ := run.snapshot(); text != "" {
					return chat
				}
			}
			time.Sleep(10 * time.Millisecond)
		}
		t.Fatal("no reply started")
		return ""
	}
	chat := start()
	if getChat(t, ts, chat)["running"] != true {
		t.Fatal("chat should be running")
	}
	if r := call(t, ts, "POST", chat+"/messages", `{"content":"again","provider":"local"}`, auth("s3cret")...); r.code != 409 {
		t.Fatalf("second message while busy: %d", r.code)
	}
	call(t, ts, "POST", chat+"/stop", "", auth("s3cret")...)
	if _, msg := waitReply(t, ts, chat); msg["status"] != "stopped" || msg["content"] != "Hello" {
		t.Fatalf("stopped reply: %v", msg)
	}

	chat = start()
	call(t, ts, "DELETE", chat, "", auth("s3cret")...)
	id, _ := strconv.ParseInt(strings.TrimPrefix(chat, "/api/chats/"), 10, 64)
	for i := 0; i < 500 && app.chats.get(id) != nil; i++ {
		time.Sleep(10 * time.Millisecond)
	}
	if rows, _ := app.store.Query("SELECT id FROM chat_messages WHERE status = 'stopped'"); len(rows) != 1 {
		t.Fatalf("a deleted chat kept its reply: %v", rows)
	}
}

func TestChatInputAndAccess(t *testing.T) {
	ts, _ := newClaudeTestServer(t, func(c *Config) { c.LocalURL = "http://127.0.0.1:1"; c.ClaudeCLIPath = "/nonexistent/claude" })
	chat := newChat(t, ts, `{"title":"x"}`)
	zip := base64.StdEncoding.EncodeToString([]byte("PK\x03\x04\x00\x00\xff\xfe"))
	for _, body := range []string{
		`{"content":"","provider":"local"}`,
		`{"content":"hi","provider":"shell"}`,
		`{"content":"hi","provider":"claude","model":"--dangerously-skip-permissions"}`,
		`{"content":"hi","provider":"local","files":[{"name":"a.zip","data":"` + zip + `"}]}`,
	} {
		if r := call(t, ts, "POST", chat+"/messages", body, auth("s3cret")...); r.code != 400 {
			t.Fatalf("%s: want 400, got %d %s", body, r.code, r.raw)
		}
	}
	// Failures are explained in the chat itself.
	for provider, want := range map[string]string{"local": "Ollama is not running", "claude": "Claude Code was not found"} {
		call(t, ts, "POST", chat+"/messages", `{"content":"hi","provider":"`+provider+`"}`, auth("s3cret")...)
		if _, msg := waitReply(t, ts, chat); msg["status"] != "error" || !strings.Contains(fmt.Sprint(msg["error"]), want) {
			t.Fatalf("%s: %v", provider, msg)
		}
	}
	// Operator only: agents can neither read nor write chats.
	_, agent := createAgent(t, ts, `{"name":"peer","scopes":["nlip","mcp"]}`)
	for _, p := range []string{"/api/chats", chat, "/api/chat-models", "/api/chat-library", "/api/chat-files/1"} {
		if r := call(t, ts, "GET", p, ""); r.code != 401 {
			t.Fatalf("%s without token: %d", p, r.code)
		}
		if r := call(t, ts, "GET", p, "", auth(agent)...); r.code != 403 {
			t.Fatalf("%s with agent token: %d", p, r.code)
		}
	}
}

func TestChatModels(t *testing.T) {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "ANTHROPIC_FEDERATION_RULE_ID"} {
		t.Setenv(k, "")
	}
	t.Setenv("ANTHROPIC_CONFIG_DIR", t.TempDir())
	var last atomic.Value
	api := chatOllama(t, &last, nil)
	ts, _ := newClaudeTestServer(t, func(c *Config) {
		c.LocalURL = api.URL
		c.LocalModel = "qwen3.5:9b"
		c.ClaudeCLIPath = "/nonexistent/claude"
	})
	r := call(t, ts, "GET", "/api/chat-models", "", auth("s3cret")...)
	groups := r.body["groups"].([]any)
	local := groups[0].(map[string]any)["models"].([]any)
	if len(local) != 3 || local[0].(map[string]any)["model"] != "qwen3.5:9b" || strings.Contains(r.raw, "embed") || !strings.Contains(r.raw, "not on this device") {
		t.Fatalf("local models: %s", r.raw)
	}
	if r.body["default"].(map[string]any)["model"] != "qwen3.5:9b" || groups[1].(map[string]any)["note"] == nil || groups[2].(map[string]any)["note"] == nil {
		t.Fatalf("default or notes: %s", r.raw)
	}
}

const fakeChatClaude = `#!/bin/sh
printf '%s\n' "$@" > "$CHAT_ARGS"
cat > "$CHAT_STDIN"
[ -n "$MCPTRACKER_TOKEN" ] && { echo "operator token leaked" >&2; exit 4; }
echo '{"type":"system","subtype":"init","model":"claude-opus-test"}'
echo '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"thinking_delta","thinking":"hm"}}}'
echo '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"Hi "}}}'
echo '{"type":"stream_event","event":{"type":"content_block_delta","delta":{"type":"text_delta","text":"from Claude"}}}'
echo '{"type":"result","subtype":"success","is_error":false,"result":"Hi from Claude"}'
`

func TestChatClaudeCode(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fake CLI is a shell script")
	}
	dir := t.TempDir()
	cli := filepath.Join(dir, "claude")
	os.WriteFile(cli, []byte(fakeChatClaude), 0o755)
	t.Setenv("CHAT_ARGS", filepath.Join(dir, "args"))
	t.Setenv("CHAT_STDIN", filepath.Join(dir, "stdin"))
	t.Setenv("MCPTRACKER_TOKEN", "s3cret")
	ts, _ := newClaudeTestServer(t, func(c *Config) { c.ClaudeCLIPath = cli })
	chat := newChat(t, ts, `{"title":"x"}`)
	for _, text := range []string{"first question", "second question"} {
		call(t, ts, "POST", chat+"/messages", `{"content":"`+text+`","provider":"claude","model":"opus"}`, auth("s3cret")...)
		if streamed, msg := waitReply(t, ts, chat); streamed != "Hi from Claude" || msg["thinking"] != "hm" || msg["model"] != "claude-opus-test" || msg["status"] != "done" {
			t.Fatalf("reply: %q %v", streamed, msg)
		}
	}
	args, _ := os.ReadFile(filepath.Join(dir, "args"))
	for _, want := range []string{"--tools\n\n", "--strict-mcp-config\n", "--model\nopus\n", "--no-session-persistence\n"} {
		if !strings.Contains(string(args), want) {
			t.Fatalf("missing %q in %s", want, args)
		}
	}
	in, _ := os.ReadFile(filepath.Join(dir, "stdin"))
	if s := string(in); !strings.Contains(s, "first question") || !strings.Contains(s, "Hi from Claude") || !strings.Contains(s, "second question") {
		t.Fatalf("history: %s", s)
	}
}

func TestChatClaudeAPI(t *testing.T) {
	var body atomic.Value
	stop := "end_turn"
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		body.Store(string(b))
		w.Header().Set("Content-Type", "text/event-stream")
		for _, e := range []string{
			`{"type":"message_start","message":{"id":"m","type":"message","role":"assistant","model":"claude-opus-5-6","content":[],"usage":{"input_tokens":1,"output_tokens":1}}}`,
			`{"type":"content_block_start","index":0,"content_block":{"type":"text","text":""}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"From the "}}`,
			`{"type":"content_block_delta","index":0,"delta":{"type":"text_delta","text":"API"}}`,
			`{"type":"content_block_stop","index":0}`,
			`{"type":"message_delta","delta":{"stop_reason":"` + stop + `"},"usage":{"output_tokens":3}}`,
			`{"type":"message_stop"}`,
		} {
			var t struct{ Type string }
			json.Unmarshal([]byte(e), &t)
			fmt.Fprintf(w, "event: %s\ndata: %s\n\n", t.Type, e)
		}
	}))
	defer api.Close()
	old := claudeAPINewClient
	claudeAPINewClient = func() anthropic.Client {
		return anthropic.NewClient(option.WithBaseURL(api.URL), option.WithAPIKey("test"), option.WithMaxRetries(0))
	}
	defer func() { claudeAPINewClient = old }()
	ts, _ := newClaudeTestServer(t, nil)
	chat := newChat(t, ts, `{"title":"x"}`)
	send := func() (string, map[string]any) {
		call(t, ts, "POST", chat+"/messages", `{"content":"hey","provider":"claude-api","files":[{"name":"a.png","data":"`+tinyPNG+`"}]}`, auth("s3cret")...)
		return waitReply(t, ts, chat)
	}
	if streamed, msg := send(); streamed != "From the API" || msg["status"] != "done" || msg["model"] != "claude-opus-5-6" {
		t.Fatalf("reply: %q %v", streamed, msg)
	}
	stop = "refusal"
	if _, msg := send(); msg["status"] != "error" || !strings.Contains(fmt.Sprint(msg["error"]), "declined") {
		t.Fatalf("refusal: %v", msg)
	}
	b := body.Load().(string)
	for _, want := range []string{`"role":"assistant"`, "From the API", tinyPNG, `"cache_control"`, `"fallbacks":"default"`, `"stream":true`} {
		if !strings.Contains(b, want) {
			t.Fatalf("missing %s in %s", want, b)
		}
	}
	if strings.Contains(b, `"tools"`) {
		t.Fatal("a chat must not offer tools")
	}
}

func TestCodeBlocksAndTitle(t *testing.T) {
	got := codeBlocks("a\n```go title\nx := 1\n```\ntext ```inline```\n````md\n```\ninner\n```\n````\n  ```py\n  if a:\n    b\n  ```\n```\nunfinished")
	if len(got) != 3 || got[2] != (codeBlock{"py", "if a:\n  b"}) || got[0] != (codeBlock{"go", "x := 1"}) || got[1] != (codeBlock{"md", "```\ninner\n```"}) {
		t.Fatalf("%+v", got)
	}
	if s := chatTitle("  "); s != "New chat" {
		t.Fatal(s)
	}
	if s := chatTitle(strings.Repeat("word ", 40)); len([]rune(s)) > 61 || !strings.HasSuffix(s, "word…") {
		t.Fatal(s)
	}
}
