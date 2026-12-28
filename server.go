package main

import (
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"strconv"
	"strings"
	"time"
)

//go:embed web/index.html
var webFS embed.FS

//go:embed ETHICS.md SECURITY.md
var docsFS embed.FS

var (
	validTaskStatus   = map[string]bool{"pending": true, "progress": true, "complete": true}
	validTaskPriority = map[string]bool{"low": true, "medium": true, "high": true, "critical": true}
)

// ---------- JSON helpers ----------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]any{"success": false, "error": msg})
}

// readBody decodes a JSON object body into a map (empty body -> empty map).
func readBody(r *http.Request) (map[string]any, error) {
	m := map[string]any{}
	dec := json.NewDecoder(r.Body)
	dec.UseNumber()
	if err := dec.Decode(&m); err != nil && !errors.Is(err, io.EOF) {
		return nil, fmt.Errorf("invalid JSON body: %v", err)
	}
	// Convert json.Number to float64 for simpler handling.
	for k, v := range m {
		if n, ok := v.(json.Number); ok {
			if f, err := n.Float64(); err == nil {
				m[k] = f
			}
		}
	}
	return m, nil
}

func pathID(r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	return id, err == nil && id > 0
}

// ---------- routes ----------

func (a *App) Routes() http.Handler {
	mux := http.NewServeMux()
	h := func(pattern string, fn http.HandlerFunc) { mux.HandleFunc(pattern, fn) }

	h("GET /api/health", func(w http.ResponseWriter, r *http.Request) {
		resp := map[string]any{"status": "ok", "app": AppName, "version": AppVersion,
			"node": a.cfg.NodeName, "authRequired": a.cfg.Token != "", "tls": a.cfg.TLSEnabled,
			"server_public_key_ed25519": a.identity.PublicKeyB64()}
		if a.cfg.TLSEnabled {
			resp["tls_cert_sha256"] = a.cfg.TLSFingerprint
		}
		writeJSON(w, 200, resp)
	})
	h("GET /api/system/status", func(w http.ResponseWriter, r *http.Request) {
		t := a.platform.Telemetry()
		writeJSON(w, 200, struct {
			Status string `json:"status"`
			Telemetry
			Executable string `json:"executable"` // for the "Connect an AI" snippets
		}{"online", t, executablePath()})
	})

	// --- live stream & MCP activity ---
	h("GET /api/mcp/stream", a.handleStream)
	h("GET /api/mcp/events", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		writeJSON(w, 200, a.RecentEvents(limit))
	})
	h("POST /api/mcp/events", func(w http.ResponseWriter, r *http.Request) {
		body, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		ev, err := a.RecordEvent(EventFromMap(body))
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 201, map[string]any{"success": true, "event": ev})
	})
	h("DELETE /api/mcp/events", func(w http.ResponseWriter, r *http.Request) {
		a.store.Exec("DELETE FROM mcp_events")
		a.hub.Publish("", McpEvent{Model: "MCPTRACKER", ToolName: "system", ActionMessage: "Activity feed cleared.",
			Status: "idle", TargetDevice: a.cfg.NodeName, Metadata: map[string]any{"cleared": true}, CreatedAt: nowISO()})
		writeJSON(w, 200, map[string]any{"success": true})
	})
	mcpHandler := func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			writeErr(w, 400, "could not read body")
			return
		}
		resp, newSession := a.HandleMCP(r.Context(), body, r.Header.Get("Mcp-Session-Id"))
		if newSession != "" {
			w.Header().Set("Mcp-Session-Id", newSession)
		}
		if resp == nil {
			w.WriteHeader(http.StatusAccepted) // notifications only
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.Write(resp)
	}
	h("POST /api/mcp/rpc", mcpHandler)
	h("POST /mcp", mcpHandler)
	h("GET /mcp", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Allow", "POST, DELETE")
		writeErr(w, http.StatusMethodNotAllowed, "this MCP endpoint answers POST requests with JSON (no server-initiated stream)")
	})
	h("DELETE /mcp", func(w http.ResponseWriter, r *http.Request) {
		sessions.remove(r.Header.Get("Mcp-Session-Id"))
		w.WriteHeader(http.StatusNoContent)
	})
	// --- NLIP (ECMA-430 / ECMA-431) Universal Client & Server ---
	h("GET /.well-known/nlip", a.handleNLIPInbound)
	h("GET /nlip", a.handleNLIPInbound)
	h("POST /nlip", a.handleNLIPInbound)
	h("GET /api/nlip", a.handleNLIPInbound)
	h("POST /api/nlip", a.handleNLIPInbound)
	h("POST /api/nlip/discover", a.handleNLIPDiscover)
	h("POST /api/nlip/send", a.handleNLIPOutboundClient)
	h("POST /api/nlip/trust", a.handleNLIPTrust)
	h("GET /api/nlip/agents", a.handleNLIPPeers)
	h("POST /api/nlip/agents", a.handleNLIPPeers)
	h("DELETE /api/nlip/agents/{id}", a.handleNLIPPeers)
	h("DELETE /api/nlip/agents", a.handleNLIPPeers)
	h("GET /api/nlip/sessions", a.handleNLIPSessions)
	h("DELETE /api/nlip/sessions", a.handleNLIPSessions)
	h("GET /api/nlip/consent", a.handleNLIPConsent)
	h("POST /api/nlip/consent", a.handleNLIPConsent)
	h("GET /nlip/ws", a.handleNLIPWebSocket)
	h("GET /api/nlip/audit", a.handleNLIPAuditList)
	h("GET /api/nlip/audit/verify", a.handleNLIPAuditVerify)

	// --- ECMA-434 7.1.3 ethics statement and 7.2.7 security disclosure ---
	serveDoc := func(name string) http.HandlerFunc {
		body, _ := docsFS.ReadFile(name)
		return func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "text/markdown; charset=utf-8")
			w.Write(body)
		}
	}
	h("GET /.well-known/nlip-ethics", serveDoc("ETHICS.md"))
	h("GET /.well-known/nlip-security", serveDoc("SECURITY.md"))

	// --- per-agent tokens (G11) ---
	a.agentTokenRoutes(h)

	// --- chats (v4.6) ---
	a.chatRoutes(h)

	h("POST /api/mcp/simulate", func(w http.ResponseWriter, r *http.Request) {
		steps := []struct {
			delay    time.Duration
			progress float64
			status   string
			tool     string
			msg      string
		}{
			{0, 15, "running", "fs.open_folder", "CURRENTLY I AM OPENING THE MUSIC FOLDER"},
			{1400 * time.Millisecond, 45, "running", "fs.scan_files", "SCANNING AUDIO FILES AND READING METADATA..."},
			{2800 * time.Millisecond, 78, "running", "infra.check", "VERIFYING DOCKER CONTAINERS & VM HEALTH..."},
			{4200 * time.Millisecond, 100, "complete", "task.finish", "COMPLETED MUSIC FOLDER TASK & SYNCED STATE."},
		}
		for _, s := range steps {
			s := s
			time.AfterFunc(s.delay, func() {
				a.RecordEvent(EventInput{SessionID: "demo", Model: "MCP Agent (Demo)", ToolName: s.tool,
					ActionMessage: s.msg, Progress: &s.progress, Status: s.status})
			})
		}
		writeJSON(w, 200, map[string]any{"success": true, "message": "Simulation started"})
	})

	// --- infrastructure ---
	h("GET /api/infra/vms", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, ListVMs()) })
	h("GET /api/infra/containers", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, ListContainers()) })
	h("GET /api/infra/pods", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, ListPods()) })
	h("POST /api/infra/vms/action", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		provider, id, action := str(b, "provider"), str(b, "id"), str(b, "action")
		a.event("MCPTRACKER UI", "vm."+action, fmt.Sprintf("SENDING %s TO %s VM: %s", strings.ToUpper(action), strings.ToUpper(provider), id), 50, "running")
		out, err := ControlVM(provider, id, action)
		a.infraResult(w, "vm."+action, "vms", out, err)
	})
	h("POST /api/infra/containers/action", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		id, action := str(b, "id"), str(b, "action")
		if action != "logs" {
			a.event("MCPTRACKER UI", "docker."+action, fmt.Sprintf("SENDING %s TO CONTAINER %s", strings.ToUpper(action), id), 50, "running")
		}
		out, err := ControlContainer(id, action)
		if action == "logs" && err == nil {
			writeJSON(w, 200, map[string]any{"success": true, "output": out})
			return
		}
		a.infraResult(w, "docker."+action, "containers", out, err)
	})
	h("POST /api/infra/pods/action", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		ns, name, action := str(b, "namespace"), str(b, "name"), str(b, "action")
		out, err := ControlPod(ns, name, action)
		if action == "logs" && err == nil {
			writeJSON(w, 200, map[string]any{"success": true, "output": out})
			return
		}
		a.infraResult(w, "k8s."+action, "pods", out, err)
	})

	// --- tasks ---
	h("GET /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		status := r.URL.Query().Get("status")
		var rows []map[string]any
		var err error
		if status != "" {
			if !validTaskStatus[status] {
				writeErr(w, 400, "status must be pending, progress or complete")
				return
			}
			rows, err = a.store.Query("SELECT * FROM tasks WHERE status = ? ORDER BY id DESC", status)
		} else {
			rows, err = a.store.Query("SELECT * FROM tasks ORDER BY id DESC")
		}
		a.rowsOr500(w, rows, err)
	})
	h("GET /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		row, err := a.store.QueryOne("SELECT * FROM tasks WHERE id = ?", id)
		if err == ErrNotFound {
			writeErr(w, 404, "task not found")
			return
		}
		a.rowsOr500(w, row, err)
	})
	h("POST /api/tasks", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		id, err := a.createTask(b)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		writeJSON(w, 201, map[string]any{"success": true, "id": id})
	})
	h("PATCH /api/tasks/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		if err := a.updateTask(id, b); err != nil {
			code := 400
			if err == ErrNotFound {
				code = 404
			}
			writeErr(w, code, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"success": true})
	})
	h("DELETE /api/tasks/{id}", a.deleteHandler("tasks"))
	h("POST /api/tasks/{id}/retry", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		res, err := a.ai.retryDispatch(r.Context(), id)
		switch {
		case errors.Is(err, ErrNotFound):
			writeErr(w, 404, "task not found")
		case errors.Is(err, errNotRetryable), errors.Is(err, errTaskRunning):
			writeErr(w, 409, err.Error())
		case err != nil:
			writeErr(w, 500, err.Error())
		default:
			writeJSON(w, 200, res)
		}
	})

	// --- reminders ---
	h("GET /api/reminders", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.store.Query("SELECT * FROM reminders ORDER BY is_done ASC, due_at ASC")
		a.rowsOr500(w, rows, err)
	})
	h("POST /api/reminders", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		title := str(b, "title")
		if title == "" {
			writeErr(w, 400, "title is required")
			return
		}
		due, err := parseWhen(str(b, "due_at"))
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		id, err := a.store.Insert("INSERT INTO reminders (title, due_at, is_done) VALUES (?, ?, 0)", clip(title, 500), due)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.hub.Changed("reminders")
		go a.checkReminders() // fire immediately if already due
		writeJSON(w, 201, map[string]any{"success": true, "id": id, "due_at": due})
	})
	h("DELETE /api/reminders/{id}", a.deleteHandler("reminders"))

	// --- projects ---
	h("GET /api/projects", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.store.Query("SELECT * FROM projects ORDER BY id DESC")
		a.rowsOr500(w, rows, err)
	})
	h("POST /api/projects", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		name := str(b, "name")
		if name == "" {
			writeErr(w, 400, "name is required")
			return
		}
		id, err := a.store.Insert("INSERT INTO projects (name, description, created_at) VALUES (?, ?, ?)", clip(name, 200), str(b, "description"), nowISO())
		if isUniqueErr(err) {
			writeErr(w, 409, "a project with that name already exists")
			return
		} else if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.hub.Changed("projects")
		writeJSON(w, 201, map[string]any{"success": true, "id": id})
	})
	deleteProject := a.deleteHandler("projects")
	h("DELETE /api/projects/{id}", func(w http.ResponseWriter, r *http.Request) {
		if id, ok := pathID(r); ok { // its tasks are kept, outside any project
			if _, err := a.store.Exec("UPDATE tasks SET project_id = NULL WHERE project_id = ?", id); err != nil {
				writeErr(w, 500, err.Error())
				return
			}
			a.hub.Changed("tasks")
		}
		deleteProject(w, r)
	})

	// --- schedules ---
	h("GET /api/schedules", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.store.Query("SELECT * FROM schedules ORDER BY id DESC")
		for _, s := range rows {
			if c, err := ParseCron(fmt.Sprint(s["cron_pattern"])); err == nil {
				s["next_run_at"] = nil
				if next := c.Next(time.Now()); !next.IsZero() {
					s["next_run_at"] = next.UTC().Format("2006-01-02T15:04:05.000Z")
				}
			} else {
				s["next_run_at"] = nil
				s["cron_error"] = err.Error()
			}
		}
		a.rowsOr500(w, rows, err)
	})
	h("POST /api/schedules", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		name, pattern := str(b, "name"), str(b, "cron_pattern")
		cmd := firstNonEmpty(str(b, "command"), "status")
		if name == "" || pattern == "" {
			writeErr(w, 400, "name and cron_pattern are required")
			return
		}
		if _, err := ParseCron(pattern); err != nil {
			writeErr(w, 400, "invalid cron pattern: "+err.Error())
			return
		}
		id, err := a.store.Insert("INSERT INTO schedules (name, cron_pattern, command, is_active) VALUES (?, ?, ?, 1)", clip(name, 200), pattern, clip(cmd, 2000))
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.hub.Changed("schedules")
		writeJSON(w, 201, map[string]any{"success": true, "id": id})
	})
	h("PATCH /api/schedules/{id}", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		sets, args := []string{}, []any{}
		if v, ok := b["is_active"]; ok {
			active := 0
			if boolean(map[string]any{"v": v}, "v") {
				active = 1
			}
			sets, args = append(sets, "is_active = ?"), append(args, active)
		}
		if p := str(b, "cron_pattern"); p != "" {
			if _, err := ParseCron(p); err != nil {
				writeErr(w, 400, "invalid cron pattern: "+err.Error())
				return
			}
			sets, args = append(sets, "cron_pattern = ?"), append(args, p)
		}
		for _, f := range []string{"name", "command"} {
			if _, ok := b[f]; !ok {
				continue
			}
			v := str(b, f)
			if v == "" {
				writeErr(w, 400, f+" can't be empty")
				return
			}
			sets, args = append(sets, f+" = ?"), append(args, v)
		}
		if len(sets) == 0 {
			writeErr(w, 400, "nothing to update")
			return
		}
		res, err := a.store.Exec("UPDATE schedules SET "+strings.Join(sets, ", ")+" WHERE id = ?", append(args, id)...)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, 404, "schedule not found")
			return
		}
		a.hub.Changed("schedules")
		writeJSON(w, 200, map[string]any{"success": true})
	})
	h("POST /api/schedules/{id}/run", func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		s, err := a.store.QueryOne("SELECT * FROM schedules WHERE id = ?", id)
		if err == ErrNotFound {
			writeErr(w, 404, "schedule not found")
			return
		} else if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		writeJSON(w, 200, map[string]any{"success": true, "result": a.ExecuteSchedule(r.Context(), s)})
	})
	h("DELETE /api/schedules/{id}", a.deleteHandler("schedules"))

	// --- devices / fleet ---
	h("GET /api/devices", func(w http.ResponseWriter, r *http.Request) {
		rows, err := a.store.Query("SELECT * FROM devices ORDER BY id ASC")
		a.rowsOr500(w, rows, err)
	})
	h("POST /api/devices", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		host, ip := str(b, "hostname"), str(b, "ip_address")
		if host == "" || ip == "" {
			writeErr(w, 400, "hostname and ip_address are required")
			return
		}
		if !validHost(ip) {
			writeErr(w, 400, "ip_address must be an IP address or hostname")
			return
		}
		id, err := a.store.Insert("INSERT INTO devices (hostname, ip_address, device_type, status, last_ping) VALUES (?, ?, ?, 'checking', ?)",
			clip(host, 100), ip, firstNonEmpty(str(b, "device_type"), "node"), nowISO())
		if isUniqueErr(err) {
			writeErr(w, 409, "a device with that hostname already exists")
			return
		} else if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		a.hub.Changed("devices")
		go a.pingDevice(id, ip) // real status arrives over the live stream
		writeJSON(w, 201, map[string]any{"success": true, "id": id})
	})
	h("POST /api/devices/ping", func(w http.ResponseWriter, r *http.Request) {
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		f := num(b, "id")
		if f == nil {
			writeErr(w, 400, "id is required")
			return
		}
		id := int64(*f)
		d, err := a.store.QueryOne("SELECT ip_address FROM devices WHERE id = ?", id)
		if err == ErrNotFound {
			writeErr(w, 404, "device not found")
			return
		}
		status, ms := a.pingDevice(id, fmt.Sprint(d["ip_address"]))
		writeJSON(w, 200, map[string]any{"id": id, "status": status, "latency_ms": ms})
	})
	h("POST /api/devices/ping-all", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, 200, map[string]any{"success": true, "results": a.PingAllDevices()})
	})
	h("DELETE /api/devices/{id}", a.deleteHandler("devices"))

	// --- AI dispatch ---
	dispatch := func(w http.ResponseWriter, r *http.Request) {
		var req DispatchRequest
		b, err := readBody(r)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		req.Prompt, req.AIProvider, req.TargetDevice, req.Model = str(b, "prompt"), str(b, "aiProvider"), str(b, "target_device"), str(b, "model")
		if strings.TrimSpace(req.Prompt) == "" {
			writeErr(w, 400, "prompt is required")
			return
		}
		writeJSON(w, 200, a.ai.Dispatch(r.Context(), req))
	}
	h("POST /api/muse/dispatch", dispatch)
	h("POST /api/claude/approval", a.handleClaudeApproval)
	h("POST /api/ai/dispatch", dispatch)

	// --- logs ---
	h("GET /api/logs", func(w http.ResponseWriter, r *http.Request) {
		limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
		if limit < 1 || limit > 1000 {
			limit = 100
		}
		rows, err := a.store.Query("SELECT * FROM system_logs ORDER BY id DESC LIMIT ?", limit)
		a.rowsOr500(w, rows, err)
	})
	h("DELETE /api/logs", func(w http.ResponseWriter, r *http.Request) {
		a.store.Exec("DELETE FROM system_logs")
		writeJSON(w, 200, map[string]any{"success": true})
	})

	// --- UI ---
	page, _ := webFS.ReadFile("web/index.html")
	h("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Header().Set("Cache-Control", "no-cache")
		w.Write(page)
	})
	h("/api/", func(w http.ResponseWriter, r *http.Request) {
		writeErr(w, 404, "no such endpoint: "+r.Method+" "+r.URL.Path)
	})
	h("/", func(w http.ResponseWriter, r *http.Request) { http.Redirect(w, r, "/", http.StatusFound) })

	return a.middleware(mux)
}

// ---------- shared handler logic ----------

func (a *App) rowsOr500(w http.ResponseWriter, v any, err error) {
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	writeJSON(w, 200, v)
}

func (a *App) deleteHandler(table string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		id, ok := pathID(r)
		if !ok {
			writeErr(w, 400, "invalid id")
			return
		}
		res, err := a.store.Exec("DELETE FROM "+table+" WHERE id = ?", id)
		if err != nil {
			writeErr(w, 500, err.Error())
			return
		}
		if n, _ := res.RowsAffected(); n == 0 {
			writeErr(w, 404, "not found")
			return
		}
		a.hub.Changed(table)
		writeJSON(w, 200, map[string]any{"success": true})
	}
}

func (a *App) infraResult(w http.ResponseWriter, tool, topic, out string, err error) {
	if err != nil {
		a.event("MCPTRACKER UI", tool, "FAILED: "+clip(err.Error(), 300), 100, "error")
		writeErr(w, 400, err.Error())
		return
	}
	a.event("MCPTRACKER UI", tool, clip(out, 300), 100, "complete")
	a.hub.Changed(topic)
	writeJSON(w, 200, map[string]any{"success": true, "output": out})
}

func (a *App) pingDevice(id int64, ip string) (string, int64) {
	ok, ms := Ping(ip)
	status := "offline"
	if ok {
		status = "online"
	}
	a.store.Exec("UPDATE devices SET status = ?, last_ping = ?, latency_ms = ? WHERE id = ?", status, nowISO(), ms, id)
	a.hub.Changed("devices")
	return status, ms
}

func (a *App) createTask(b map[string]any) (int64, error) {
	title := str(b, "title")
	if title == "" {
		return 0, fmt.Errorf("title is required")
	}
	status := firstNonEmpty(str(b, "status"), "pending")
	priority := firstNonEmpty(str(b, "priority"), "medium")
	if !validTaskStatus[status] {
		return 0, fmt.Errorf("status must be pending, progress or complete")
	}
	if !validTaskPriority[priority] {
		return 0, fmt.Errorf("priority must be low, medium, high or critical")
	}
	project, err := a.taskProject(b)
	if err != nil {
		return 0, err
	}
	id, err := a.store.Insert(
		"INSERT INTO tasks (title, description, priority, target_device, status, result, project_id, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
		clip(title, 500), str(b, "description"), priority, firstNonEmpty(str(b, "target_device"), "localhost"),
		status, str(b, "result"), project, nowISO(), nowISO())
	if err == nil {
		a.hub.Changed("tasks")
	}
	return id, err
}

// taskProject reads an optional project_id. Missing, null, 0 and "" mean no
// project; anything else must be a project that exists.
func (a *App) taskProject(b map[string]any) (any, error) {
	switch v := b["project_id"].(type) {
	case nil:
		return nil, nil
	case string:
		if strings.TrimSpace(v) == "" {
			return nil, nil
		}
	}
	f := num(b, "project_id")
	if f == nil {
		return nil, fmt.Errorf("project_id must be a number")
	}
	if *f == 0 {
		return nil, nil
	}
	id := int64(*f)
	if _, err := a.store.QueryOne("SELECT id FROM projects WHERE id = ?", id); err != nil || float64(id) != *f {
		return nil, fmt.Errorf("project not found")
	}
	return id, nil
}

// executablePath is where this program is, or "" if the system can't say.
func executablePath() string {
	p, err := os.Executable()
	if err != nil {
		return ""
	}
	return p
}

func (a *App) updateTask(id int64, b map[string]any) error {
	sets, args := []string{}, []any{}
	if s := str(b, "status"); s != "" {
		if !validTaskStatus[s] {
			return fmt.Errorf("status must be pending, progress or complete")
		}
		// A person or agent decided, so how the last AI run ended no longer counts.
		sets, args = append(sets, "status = ?", "outcome = ''"), append(args, s)
	}
	if p := str(b, "priority"); p != "" {
		if !validTaskPriority[p] {
			return fmt.Errorf("priority must be low, medium, high or critical")
		}
		sets, args = append(sets, "priority = ?"), append(args, p)
	}
	for _, f := range []string{"title", "description", "result", "target_device"} {
		if v, ok := b[f].(string); ok {
			if f == "title" {
				if v = clip(strings.TrimSpace(v), 500); v == "" {
					return fmt.Errorf("title can't be empty")
				}
			}
			sets, args = append(sets, f+" = ?"), append(args, v)
		}
	}
	if _, ok := b["project_id"]; ok {
		project, err := a.taskProject(b)
		if err != nil {
			return err
		}
		sets, args = append(sets, "project_id = ?"), append(args, project)
	}
	if len(sets) == 0 {
		return fmt.Errorf("nothing to update")
	}
	sets, args = append(sets, "updated_at = ?"), append(args, nowISO(), id)
	res, err := a.store.Exec("UPDATE tasks SET "+strings.Join(sets, ", ")+" WHERE id = ?", args...)
	if err != nil {
		return err
	}
	if n, _ := res.RowsAffected(); n == 0 {
		return ErrNotFound
	}
	a.hub.Changed("tasks")
	return nil
}

// parseWhen accepts ISO-8601 / RFC3339, "YYYY-MM-DDTHH:MM" (local time, what an
// <input type=datetime-local> sends) or empty (now). Result is stored in UTC.
func parseWhen(s string) (string, error) {
	if s == "" {
		return nowISO(), nil
	}
	for _, layout := range []string{time.RFC3339Nano, time.RFC3339} {
		if t, err := time.Parse(layout, s); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.000Z"), nil
		}
	}
	for _, layout := range []string{"2006-01-02T15:04", "2006-01-02T15:04:05", "2006-01-02 15:04", "2006-01-02 15:04:05"} {
		if t, err := time.ParseInLocation(layout, s, time.Local); err == nil {
			return t.UTC().Format("2006-01-02T15:04:05.000Z"), nil
		}
	}
	return "", fmt.Errorf("due_at must be an ISO-8601 date/time")
}

// ---------- SSE ----------

func (a *App) handleStream(w http.ResponseWriter, r *http.Request) {
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("Connection", "keep-alive")
	h.Set("X-Accel-Buffering", "no") // disable proxy buffering (nginx)
	w.WriteHeader(http.StatusOK)

	ch := a.hub.Subscribe()
	defer a.hub.Unsubscribe(ch)

	if _, err := w.Write(FormatSSE("init", map[string]any{
		"connected": true, "recent": a.RecentEvents(15), "telemetry": a.platform.Telemetry(),
		"version": AppVersion, "node": a.cfg.NodeName,
	})); err != nil {
		return
	}
	_ = rc.Flush()

	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	ctx := r.Context()
	for {
		select {
		case <-ctx.Done():
			return
		case frame, ok := <-ch:
			if !ok {
				return
			}
			if _, err := w.Write(frame); err != nil {
				return
			}
			_ = rc.Flush()
		case t := <-keepalive.C:
			if _, err := fmt.Fprintf(w, ": keepalive %d\n\n", t.Unix()); err != nil {
				return
			}
			_ = rc.Flush()
		}
	}
}
