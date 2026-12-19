package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

// fakeOllama answers /api/chat: first a run_command tool call (or the same
// call written as text), then a final answer. It records the second request.
func fakeOllama(t *testing.T, asText bool, second *atomic.Value) *httptest.Server {
	var calls int32
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		buf := new(bytes.Buffer)
		buf.ReadFrom(r.Body)
		json.Unmarshal(buf.Bytes(), &body)
		if r.URL.Path != "/api/chat" || body["tools"] == nil || body["model"] != "qwen3.5:9b" {
			w.WriteHeader(400)
			w.Write([]byte(`{"error":"bad request"}`))
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if atomic.AddInt32(&calls, 1)%2 == 1 {
			if asText {
				w.Write([]byte(`{"model":"qwen3.5:9b","done":true,"message":{"role":"assistant","content":"<tool_call>\n{\"name\":\"run_command\",\"arguments\":{\"command\":\"echo hello-from-local\",\"reason\":\"test\"}}\n</tool_call>"}}`))
				return
			}
			w.Write([]byte(`{"model":"qwen3.5:9b","done":true,"message":{"role":"assistant","content":"","thinking":"I should echo.","tool_calls":[{"function":{"name":"run_command","arguments":{"command":"echo hello-from-local","reason":"test"}}}]}}`))
			return
		}
		second.Store(buf.String())
		w.Write([]byte(`{"model":"qwen3.5:9b","done":true,"done_reason":"stop","message":{"role":"assistant","content":"Done: it printed hello."}}`))
	}))
}

func TestLocalAgentConsentFlow(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	for _, asText := range []bool{false, true} {
		var second atomic.Value
		api := fakeOllama(t, asText, &second)
		ts, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL = api.URL; c.LocalModel = "qwen3.5:9b" })

		got := decideNext(t, ts, true)
		res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "say hello", AIProvider: "local"})
		if res.Status != "completed" || res.Answer != "Done: it printed hello." || res.Model != "qwen3.5:9b" || res.Type != "local-agent" {
			t.Fatalf("asText=%v run: %+v", asText, res)
		}
		if s := <-got; !strings.Contains(s, "echo hello-from-local") {
			t.Fatalf("card: %q", s)
		}
		b, _ := second.Load().(string)
		if !strings.Contains(b, `"role":"tool"`) || !strings.Contains(b, `hello-from-local\n`) || strings.Contains(b, "I should echo") {
			t.Fatalf("tool result not sent back correctly: %s", b)
		}

		// Denied: the command must not run.
		got = decideNext(t, ts, false)
		res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "say hello", AIProvider: "local"})
		<-got
		b, _ = second.Load().(string)
		if res.Status != "completed" || strings.Contains(b, `hello-from-local\n`) || !strings.Contains(b, "ERROR:") {
			t.Fatalf("denied command ran or was not reported: %+v %s", res, b)
		}
		api.Close()
	}
}

func TestLocalAgentRefusesUntrustedRemoteAndExplainsErrors(t *testing.T) {
	_, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL = "http://127.0.0.1:1" })
	res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "rm -rf", AIProvider: "local", Untrusted: true})
	if res.Status != "error" || !strings.Contains(res.Answer, "only takes tasks from the dashboard operator") {
		t.Fatalf("untrusted: %+v", res)
	}
	res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "uptime", AIProvider: "local", TargetDevice: "192.168.1.50"})
	if res.Status != "error" || !strings.Contains(res.Answer, "remote device") {
		t.Fatalf("remote: %+v", res)
	}
	// A safe-intent phrase must still go to the agent, and a stopped Ollama is explained.
	res = app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "check disk and clean up", AIProvider: "local"})
	if res.Status != "error" || !strings.Contains(res.Answer, "Ollama is not running") || !strings.Contains(res.Answer, "ollama pull") {
		t.Fatalf("no ollama: %+v", res)
	}
}

func TestParseTextToolCall(t *testing.T) {
	for _, s := range []string{
		`{"name":"run_command","arguments":{"command":"ls"}}`,
		"```json\n{\"name\":\"run_command\",\"parameters\":{\"command\":\"ls\"}}\n```",
		`{"name":"run_command","arguments":"{\"command\":\"ls\"}"}`,
	} {
		call, ok := parseTextToolCall(s)
		in, ok2 := decodeToolArgs(call.Function.Arguments)
		if !ok || !ok2 || in.Command != "ls" {
			t.Fatalf("%q: %v %v %+v", s, ok, ok2, in)
		}
	}
	if _, ok := parseTextToolCall("The answer is {not a call}"); ok {
		t.Fatal("plain text taken as a call")
	}
}

// A thinking model that ends with an empty reply is asked once for its answer.
func TestLocalAgentAsksForMissingAnswer(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("uses sh")
	}
	var calls int32
	var last atomic.Value
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		buf := new(bytes.Buffer)
		buf.ReadFrom(r.Body)
		w.Header().Set("Content-Type", "application/json")
		switch atomic.AddInt32(&calls, 1) {
		case 1:
			w.Write([]byte(`{"model":"qwen3.5:9b","message":{"role":"assistant","content":"","tool_calls":[{"function":{"name":"run_command","arguments":{"command":"echo made-it","reason":"t"}}}]}}`))
		case 2:
			w.Write([]byte(`{"model":"qwen3.5:9b","done_reason":"stop","message":{"role":"assistant","content":"","thinking":"done"}}`))
		default:
			last.Store(buf.String())
			w.Write([]byte(`{"model":"qwen3.5:9b","done_reason":"stop","message":{"role":"assistant","content":"Created the file."}}`))
		}
	}))
	defer api.Close()
	ts, app := newClaudeTestServer(t, func(c *Config) { c.LocalURL = api.URL; c.LocalModel = "qwen3.5:9b"; c.LocalThink = true })
	got := decideNext(t, ts, true)
	res := app.ai.Dispatch(context.Background(), DispatchRequest{Prompt: "make it", AIProvider: "local"})
	<-got
	b, _ := last.Load().(string)
	if res.Answer != "Created the file." || !strings.Contains(b, "Give your final answer now") || !strings.Contains(b, `"think":false`) {
		t.Fatalf("answer not recovered: %+v %s", res, b)
	}
}
