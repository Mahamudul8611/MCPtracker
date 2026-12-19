package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

// runBridge implements "mcptracker bridge": a stdio MCP server for clients that
// only speak stdio (Gemini CLI, Claude Desktop, ...). Each newline-delimited
// JSON-RPC message from stdin is forwarded to MCPTRACKER's HTTP endpoint and the
// reply is written to stdout. Logs go to stderr only, keeping stdout clean.
//
// Environment:
//
//	MCPTRACKER_URL    server URL (default http://127.0.0.1:3000)
//	MCPTRACKER_TOKEN  bearer token: the operator token or an agent token with the "mcp" scope
//	MCPTRACKER_TLS_FINGERPRINT  SHA-256 of the server certificate to pin (https URLs)
//	MCPTRACKER_CA_FILE          PEM CA bundle to trust instead of the system roots
//	MCP_MODEL_NAME    label shown on the dashboard (e.g. "Gemini"); optional
//	MCP_TIMEOUT_MS    per-request timeout (default 60000)
func runBridge() int {
	base := strings.TrimRight(env("MCPTRACKER_URL", "http://127.0.0.1:3000"), "/")
	rpcURL := base + "/api/mcp/rpc"
	token := env("MCPTRACKER_TOKEN", env("MUSETRACK_TOKEN", ""))
	modelName := env("MCP_MODEL_NAME", "")
	client := &http.Client{Timeout: time.Duration(envInt("MCP_TIMEOUT_MS", 60000)) * time.Millisecond}

	logf := func(format string, a ...any) { fmt.Fprintf(os.Stderr, "[mcptracker-bridge] "+format+"\n", a...) }

	// ECMA-434 7.1.2: the client authenticates the server by its certificate.
	tlsCfg, err := clientTLSConfig(env("MCPTRACKER_TLS_FINGERPRINT", ""), env("MCPTRACKER_CA_FILE", ""))
	if err != nil {
		logf("TLS settings: %v", err)
		return 1
	}
	if tlsCfg != nil {
		client.Transport = &http.Transport{TLSClientConfig: tlsCfg}
	}
	if strings.HasPrefix(base, "http://") && !isLoopbackURL(base) {
		logf("WARNING: %s is plain HTTP: the token crosses the network readable. Use https://", base)
	}

	var outMu sync.Mutex
	write := func(b []byte) {
		outMu.Lock()
		os.Stdout.Write(append(bytes.TrimSpace(b), '\n'))
		outMu.Unlock()
	}

	var sessMu sync.Mutex
	sessionID := ""

	errorReply := func(id json.RawMessage, msg string) []byte {
		if len(id) == 0 {
			return nil
		}
		return mustJSON(rpcResponse{JSONRPC: "2.0", ID: id, Error: &rpcError{-32001, msg}})
	}

	handle := func(line []byte) {
		var msg map[string]json.RawMessage
		if err := json.Unmarshal(line, &msg); err != nil {
			if bytes.HasPrefix(bytes.TrimSpace(line), []byte("[")) { // batch: forward unchanged
				msg = nil
			} else {
				logf("invalid JSON from client: %v", err)
				return
			}
		}
		var id json.RawMessage
		method := ""
		if msg != nil {
			id = msg["id"]
			_ = json.Unmarshal(msg["method"], &method)
			// Label the caller on the dashboard.
			if method == "tools/call" && modelName != "" {
				var params map[string]any
				_ = json.Unmarshal(msg["params"], &params)
				if params == nil {
					params = map[string]any{}
				}
				meta, _ := params["_meta"].(map[string]any)
				if meta == nil {
					meta = map[string]any{}
				}
				meta["model"] = modelName
				params["_meta"] = meta
				if args, ok := params["arguments"].(map[string]any); ok && params["name"] == "report_live_activity" {
					if s, _ := args["model"].(string); s == "" {
						args["model"] = modelName
					}
				}
				msg["params"] = mustJSON(params)
				line = mustJSON(msg)
			}
		}

		req, _ := http.NewRequest(http.MethodPost, rpcURL, bytes.NewReader(line))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		sessMu.Lock()
		if sessionID != "" {
			req.Header.Set("Mcp-Session-Id", sessionID)
		}
		sessMu.Unlock()

		resp, err := client.Do(req)
		if err != nil {
			logf("forward %s failed: %v", method, err)
			if method == "initialize" { // let the client start even if the server is down
				write(mustJSON(rpcResponse{JSONRPC: "2.0", ID: id, Result: map[string]any{
					"protocolVersion": supportedProtocols[0],
					"serverInfo":      map[string]any{"name": AppName, "version": AppVersion},
					"capabilities":    map[string]any{"tools": map[string]any{}},
				}}))
				return
			}
			if r := errorReply(id, "MCPTRACKER unreachable at "+base+": "+err.Error()); r != nil {
				write(r)
			}
			return
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 16<<20))
		if s := resp.Header.Get("Mcp-Session-Id"); s != "" {
			sessMu.Lock()
			sessionID = s
			sessMu.Unlock()
		}
		switch {
		case resp.StatusCode == http.StatusAccepted || len(bytes.TrimSpace(body)) == 0:
			return // notification acknowledged
		case resp.StatusCode >= 300:
			logf("HTTP %d for %s: %s", resp.StatusCode, method, clip(string(body), 300))
			if r := errorReply(id, fmt.Sprintf("MCPTRACKER HTTP %d: %s", resp.StatusCode, clip(string(body), 300))); r != nil {
				write(r)
			}
		default:
			write(body)
		}
	}

	logf("forwarding stdio -> %s", rpcURL)
	reader := bufio.NewReaderSize(os.Stdin, 1<<20)
	var wg sync.WaitGroup
	for {
		line, err := reader.ReadBytes('\n')
		if trimmed := bytes.TrimSpace(line); len(trimmed) > 0 {
			wg.Add(1)
			go func(b []byte) { defer wg.Done(); handle(b) }(trimmed)
		}
		if err != nil {
			break // EOF: client closed stdin
		}
	}
	wg.Wait()
	return 0
}

func isLoopbackURL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && isLoopbackHost(u.Hostname())
}
