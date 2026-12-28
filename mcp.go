package main

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
)

// MCP (Model Context Protocol) server over JSON-RPC 2.0.
//
// Served at POST /mcp (Streamable HTTP transport — connect Claude Code, Cursor,
// VS Code, etc. directly) and POST /api/mcp/rpc (v3-compatible path used by the
// stdio bridge). Every tool call is reported live to the dashboard, so you can
// watch exactly what each model is doing on the device.

var supportedProtocols = []string{"2025-11-25", "2025-06-18", "2025-03-26", "2024-11-05"}

const mcpInstructions = `You are connected to MCPTRACKER, a live dashboard that shows the user what you are doing on this device.
While you work on a multi-step task, call report_live_activity:
1. before each major step, with status "running", a clear action_message (e.g. "CURRENTLY I AM OPENING THE MUSIC FOLDER") and an estimated progress 0-99;
2. when finished, with progress 100 and status "complete" (or status "error" if it failed).
Pass sync_task: true on the first call to create a tracked task, then send the returned task_id on later calls.`

type rpcRequest struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type rpcError struct {
	Code    int    `json:"code"`
	Message string `json:"message"`
}

type rpcResponse struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  any             `json:"result,omitempty"`
	Error   *rpcError       `json:"error,omitempty"`
}

// mcpSessions maps Mcp-Session-Id -> client name (e.g. "gemini-cli 0.9"), so
// events are labelled with the real client even if it never says its model.
type mcpSessions struct {
	mu sync.Mutex
	m  map[string]string
}

var sessions = &mcpSessions{m: map[string]string{}}

func (s *mcpSessions) create(client string) string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	id := hex.EncodeToString(b)
	s.mu.Lock()
	if len(s.m) > 1000 { // bounded memory
		s.m = map[string]string{}
	}
	s.m[id] = client
	s.mu.Unlock()
	return id
}

func (s *mcpSessions) client(id string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.m[id]
}

func (s *mcpSessions) remove(id string) {
	s.mu.Lock()
	delete(s.m, id)
	s.mu.Unlock()
}

type tool struct {
	Name        string         `json:"name"`
	Description string         `json:"description"`
	InputSchema map[string]any `json:"inputSchema"`
}

func obj(props map[string]any, required ...string) map[string]any {
	s := map[string]any{"type": "object", "properties": props}
	if len(required) > 0 {
		s["required"] = required
	}
	return s
}

var mcpTools = []tool{
	{"report_live_activity", "Show the user, in real time, what you are doing on this device right now (e.g. 'CURRENTLY I AM OPENING THE MUSIC FOLDER'). Call it before each step and when done.",
		obj(map[string]any{
			"action_message": map[string]any{"type": "string", "description": "Human-readable description of the current step"},
			"progress":       map[string]any{"type": "number", "minimum": 0, "maximum": 100},
			"status":         map[string]any{"type": "string", "enum": []string{"running", "complete", "error", "idle"}},
			"model":          map[string]any{"type": "string", "description": "Your model name, e.g. 'Gemini 2.5 Pro'"},
			"tool_name":      map[string]any{"type": "string", "description": "The tool/action being used, e.g. 'fs.open_folder'"},
			"sync_task":      map[string]any{"type": "boolean", "description": "Create a tracked task for this activity (first call only)"},
			"task_id":        map[string]any{"type": "number", "description": "Task id returned by an earlier sync_task call"},
			"session_id":     map[string]any{"type": "string"},
		}, "action_message")},
	{"get_device_telemetry", "Get live OS, CPU %, RAM, temperature, throttling and uptime of this device.", obj(map[string]any{})},
	{"list_virtual_machines", "List virtual machines across KVM/virt-manager, Oracle VirtualBox and VMware.", obj(map[string]any{})},
	{"list_containers", "List Docker containers on this host.", obj(map[string]any{})},
	{"list_pods", "List Kubernetes pods across all namespaces.", obj(map[string]any{})},
	{"list_tasks", "List tracked tasks, optionally filtered by status.",
		obj(map[string]any{"status": map[string]any{"type": "string", "enum": []string{"pending", "progress", "complete"}}})},
	{"create_task", "Create a tracked task on the dashboard.",
		obj(map[string]any{
			"title":       map[string]any{"type": "string"},
			"description": map[string]any{"type": "string"},
			"priority":    map[string]any{"type": "string", "enum": []string{"low", "medium", "high", "critical"}},
			"status":      map[string]any{"type": "string", "enum": []string{"pending", "progress", "complete"}},
		}, "title")},
	{"update_task", "Update a tracked task's status and/or result.",
		obj(map[string]any{
			"task_id": map[string]any{"type": "number"},
			"status":  map[string]any{"type": "string", "enum": []string{"pending", "progress", "complete"}},
			"result":  map[string]any{"type": "string"},
		}, "task_id")},
}

func negotiateProtocol(requested string) string {
	for _, v := range supportedProtocols {
		if v == requested {
			return v
		}
	}
	return supportedProtocols[0]
}

// HandleMCP processes a single JSON-RPC message or a batch. It returns the
// encoded response (nil when only notifications were sent) and, for
// "initialize", a new session id to hand back in the Mcp-Session-Id header.
func (a *App) HandleMCP(ctx context.Context, body []byte, sessionID string) (resp []byte, newSession string) {
	body = bytes.TrimSpace(body)
	if len(body) == 0 {
		return mustJSON(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32600, "empty request"}}), ""
	}
	if body[0] == '[' {
		var batch []json.RawMessage
		if err := json.Unmarshal(body, &batch); err != nil || len(batch) == 0 {
			return mustJSON(rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}), ""
		}
		out := []rpcResponse{}
		for _, raw := range batch {
			if r, ns := a.handleOne(ctx, raw, sessionID); r != nil {
				out = append(out, *r)
				if ns != "" {
					newSession = ns
				}
			}
		}
		if len(out) == 0 {
			return nil, newSession
		}
		return mustJSON(out), newSession
	}
	r, ns := a.handleOne(ctx, body, sessionID)
	if r == nil {
		return nil, ns
	}
	return mustJSON(r), ns
}

func mustJSON(v any) []byte {
	b, _ := json.Marshal(v)
	return b
}

func (a *App) handleOne(ctx context.Context, raw json.RawMessage, sessionID string) (*rpcResponse, string) {
	var req rpcRequest
	if err := json.Unmarshal(raw, &req); err != nil {
		return &rpcResponse{JSONRPC: "2.0", ID: json.RawMessage("null"), Error: &rpcError{-32700, "parse error"}}, ""
	}
	isNotification := len(req.ID) == 0 || strings.HasPrefix(req.Method, "notifications/")
	if req.Method == "" || isNotification {
		return nil, "" // client responses and notifications get no reply
	}
	reply := func(result any) *rpcResponse { return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Result: result} }
	fail := func(code int, msg string) *rpcResponse {
		return &rpcResponse{JSONRPC: "2.0", ID: req.ID, Error: &rpcError{code, msg}}
	}

	var params map[string]any
	if len(req.Params) > 0 {
		dec := json.NewDecoder(bytes.NewReader(req.Params))
		dec.UseNumber()
		_ = dec.Decode(&params)
	}
	if params == nil {
		params = map[string]any{}
	}

	switch req.Method {
	case "initialize":
		client := "MCP Client"
		if ci, ok := params["clientInfo"].(map[string]any); ok {
			client = strings.TrimSpace(firstNonEmpty(str(ci, "title"), str(ci, "name"), client) + " " + str(ci, "version"))
		}
		ns := sessions.create(client)
		a.event(client, "mcp.initialize", "MCP CLIENT CONNECTED: "+client, 100, "idle")
		return reply(map[string]any{
			"protocolVersion": negotiateProtocol(str(params, "protocolVersion")),
			"serverInfo":      map[string]any{"name": AppName, "title": "MCPTRACKER", "version": AppVersion},
			"capabilities":    map[string]any{"tools": map[string]any{"listChanged": false}},
			"instructions":    mcpInstructions,
		}), ns
	case "ping", "logging/setLevel":
		return reply(map[string]any{}), ""
	case "tools/list":
		return reply(map[string]any{"tools": a.enabledTools()}), ""
	case "resources/list":
		return reply(map[string]any{"resources": []any{}}), ""
	case "resources/templates/list":
		return reply(map[string]any{"resourceTemplates": []any{}}), ""
	case "prompts/list":
		return reply(map[string]any{"prompts": []any{}}), ""
	case "tools/call":
		name := str(params, "name")
		args, _ := params["arguments"].(map[string]any)
		if args == nil {
			args = map[string]any{}
		}
		caller := str(args, "model")
		if caller == "" {
			if meta, ok := params["_meta"].(map[string]any); ok {
				caller = str(meta, "model")
			}
		}
		if caller == "" {
			caller = firstNonEmpty(sessions.client(sessionID), "MCP Client")
		}
		// G11: an agent token names the caller; a self-reported model name
		// is shown next to it but can no longer impersonate another agent.
		if who := callerFrom(ctx); !who.Admin {
			if caller != who.Name && caller != "" {
				caller = who.Name + " (" + caller + ")"
			} else {
				caller = who.Name
			}
			args["model"] = caller
		}
		if a.cfg.MCPDisabledTools[strings.ToLower(name)] {
			// G13: the operator switched this tool off (MCP_DISABLED_TOOLS).
			return fail(-32602, "Tool disabled on this server: "+name), ""
		}
		data, err := a.callTool(ctx, name, args, caller)
		if err == errUnknownTool {
			return fail(-32602, "Unknown tool: "+name), ""
		}
		if err != nil {
			// Tool failures are results with isError, so the model can read and react.
			return reply(map[string]any{"content": []map[string]any{{"type": "text", "text": "Error: " + err.Error()}}, "isError": true}), ""
		}
		text, _ := json.MarshalIndent(data, "", "  ")
		return reply(map[string]any{"content": []map[string]any{{"type": "text", "text": string(text)}}}), ""
	}
	return fail(-32601, "Method not found: "+req.Method), ""
}

var errUnknownTool = fmt.Errorf("unknown tool")

func (a *App) callTool(ctx context.Context, name string, args map[string]any, caller string) (any, error) {
	// Everything except report_live_activity is auto-reported: the dashboard
	// shows each tool a model calls, even if the model never reports itself.
	track := func(start, done string, fn func() (any, error)) (any, error) {
		a.event(caller, name, start, 40, "running")
		data, err := fn()
		if err != nil {
			a.event(caller, name, "TOOL ERROR: "+err.Error(), 100, "error")
			return nil, err
		}
		switch d := data.(type) { // put counts in the "done" message
		case VMList:
			done = fmt.Sprintf("FOUND %d VIRTUAL MACHINE(S)", len(d.VMs))
		case ContainerList:
			done = fmt.Sprintf("FOUND %d DOCKER CONTAINER(S)", len(d.Containers))
		case PodList:
			done = fmt.Sprintf("FOUND %d KUBERNETES POD(S)", len(d.Pods))
		}
		a.event(caller, name, done, 100, "complete")
		return data, nil
	}

	switch name {
	case "report_live_activity":
		in := EventFromMap(args)
		in.Model = firstNonEmpty(in.Model, caller)
		if in.ToolName == "" {
			in.ToolName = "report_live_activity"
		}
		if in.Progress == nil {
			p := 50.0
			in.Progress = &p
		}
		if strings.TrimSpace(in.ActionMessage) == "" {
			return nil, fmt.Errorf("action_message is required")
		}
		return a.RecordEvent(in)
	case "get_device_telemetry":
		return track("READING DEVICE TELEMETRY...", "TELEMETRY SNAPSHOT RETRIEVED", func() (any, error) {
			return a.platform.Telemetry(), nil
		})
	case "list_virtual_machines":
		return track("SCANNING KVM, VIRTUALBOX AND VMWARE VMs...", "", func() (any, error) {
			return ListVMs(), nil
		})
	case "list_containers":
		return track("INSPECTING DOCKER CONTAINERS...", "DOCKER CONTAINERS LISTED", func() (any, error) {
			return ListContainers(), nil
		})
	case "list_pods":
		return track("QUERYING KUBERNETES PODS...", "KUBERNETES PODS LISTED", func() (any, error) {
			return ListPods(), nil
		})
	case "list_tasks":
		status := str(args, "status")
		return track("READING TASK LIST...", "TASK LIST READ", func() (any, error) {
			if status != "" {
				if !validTaskStatus[status] {
					return nil, fmt.Errorf("invalid status %q", status)
				}
				return a.store.Query("SELECT id, title, status, COALESCE(outcome, '') AS outcome, priority, result, updated_at FROM tasks WHERE status = ? ORDER BY id DESC LIMIT 100", status)
			}
			return a.store.Query("SELECT id, title, status, COALESCE(outcome, '') AS outcome, priority, result, updated_at FROM tasks ORDER BY id DESC LIMIT 100")
		})
	case "create_task":
		title := str(args, "title")
		return track("CREATING TASK: "+clip(title, 100), "TASK CREATED: "+clip(title, 100), func() (any, error) {
			id, err := a.createTask(map[string]any{
				"title": title, "description": str(args, "description"), "priority": str(args, "priority"),
				"status": str(args, "status"), "target_device": a.cfg.NodeName,
			})
			if err != nil {
				return nil, err
			}
			return map[string]any{"task_id": id}, nil
		})
	case "update_task":
		f := num(args, "task_id")
		if f == nil {
			return nil, fmt.Errorf("task_id is required")
		}
		id := int64(*f)
		return track(fmt.Sprintf("UPDATING TASK #%d", id), fmt.Sprintf("TASK #%d UPDATED", id), func() (any, error) {
			fields := map[string]any{}
			if s := str(args, "status"); s != "" {
				fields["status"] = s
			}
			if r, ok := args["result"].(string); ok {
				fields["result"] = r
			}
			if err := a.updateTask(id, fields); err != nil {
				return nil, err
			}
			return map[string]any{"task_id": id, "updated": true}, nil
		})
	}
	return nil, errUnknownTool
}

// enabledTools hides the tools listed in MCP_DISABLED_TOOLS. Whatever a tool
// returns goes to the MCP client and on to that client's model provider (G13).
func (a *App) enabledTools() []tool {
	out := make([]tool, 0, len(mcpTools))
	for _, t := range mcpTools {
		if !a.cfg.MCPDisabledTools[strings.ToLower(t.Name)] {
			out = append(out, t)
		}
	}
	return out
}
