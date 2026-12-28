package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"sync"
	"time"
)

// App wires together storage, the live hub, telemetry, AI and the scheduler.
type App struct {
	cfg      Config
	store    *Store
	hub      *Hub
	platform *Platform
	ai       *AIConnector
	identity *ServerIdentity    // Ed25519 key: signs replies and audit entries
	audit    *AuditLog          // G8: lasting, signed audit chain
	agents   *agentRegistry     // G11: per-agent tokens
	limiter  *rateLimiter       // ECMA-434 7.2.5 throttling
	guesses  *guessGuard        // blocks an address that guesses tokens
	replay   *replayCache       // G6: nonces already used
	claude   *claudeRunRegistry // v4.4: one-time secrets of running Claude Code tasks
	chats    *chatRegistry      // v4.6: chat replies being written
}

func NewApp(cfg Config, store *Store) *App {
	a := &App{cfg: cfg, store: store, hub: NewHub(), platform: NewPlatform(cfg.NodeName)}
	a.ai = NewAIConnector(a)
	id, err := loadOrCreateIdentity(store)
	if err != nil {
		log.Printf("[mcptracker] WARNING: server identity key unavailable (%v); using a temporary key for this run", err)
		id = temporaryIdentity()
	}
	a.identity = id
	a.audit = newAuditLog(store, id)
	a.agents = &agentRegistry{store: store, lastSeen: map[int64]time.Time{}}
	a.limiter = newRateLimiter(cfg.RateLimitPerMinute)
	a.guesses = newGuessGuard()
	a.replay = newReplayCache()
	a.claude = newClaudeRunRegistry()
	a.chats = newChatRegistry()

	// A task that was running when the server stopped did not finish.
	store.Exec(`UPDATE tasks SET status = 'pending', outcome = ?, updated_at = ?,
		result = 'MCPTracker stopped before this task finished.' WHERE outcome = ?`, outcomeFailed, nowISO(), outcomeRunning)

	mode := cfg.NLIPConsentMode
	if !validConsentModes[mode] {
		if mode != "" {
			log.Printf("[mcptracker] WARNING: NLIP_CONSENT_MODE=%q is not valid; using approve_host_actions", mode)
		}
		mode = "approve_host_actions"
	}
	a.loadNLIPState(mode)
	return a
}

// Start launches background workers. They stop when ctx is cancelled.
func (a *App) Start(ctx context.Context) {
	a.chats.setBase(ctx)
	a.platform.SampleCPU()
	go every(ctx, 2*time.Second, a.platform.SampleCPU)
	go every(ctx, a.cfg.TelemetryEvery, func() {
		if a.hub.Count() > 0 { // only work when someone is watching
			a.hub.Publish("telemetry", a.platform.Telemetry())
		}
	})
	go every(ctx, 15*time.Second, a.checkReminders)
	if a.cfg.DevicePollEvery > 0 {
		go every(ctx, a.cfg.DevicePollEvery, func() { a.PingAllDevices() })
	}
	go every(ctx, 10*time.Minute, func() { a.store.Prune(a.cfg.RetainEvents) })
	go a.runScheduler(ctx)
}

func every(ctx context.Context, d time.Duration, fn func()) {
	if d <= 0 {
		return
	}
	t := time.NewTicker(d)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			fn()
		}
	}
}

// ---------- MCP activity events ----------

type McpEvent struct {
	ID            int64          `json:"id,omitempty"`
	SessionID     string         `json:"session_id"`
	Model         string         `json:"model"`
	ToolName      string         `json:"tool_name"`
	ActionMessage string         `json:"action_message"`
	Progress      int            `json:"progress"`
	Status        string         `json:"status"`
	TargetDevice  string         `json:"target_device"`
	TaskID        *int64         `json:"task_id"`
	Metadata      map[string]any `json:"metadata"`
	CreatedAt     string         `json:"created_at"`
}

// EventInput is what an AI (or the UI) reports. Built leniently from JSON maps
// because LLMs send numbers as strings, omit fields, etc.
type EventInput struct {
	SessionID, Model, ToolName, ActionMessage, Status, TargetDevice string
	Progress                                                        *float64
	TaskID                                                          *int64
	Metadata                                                        map[string]any
	SyncTask                                                        bool
	LinkOnly                                                        bool // attach task_id without overwriting the task
}

func str(m map[string]any, k string) string {
	switch v := m[k].(type) {
	case string:
		return strings.TrimSpace(v)
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case json.Number:
		return v.String()
	case bool:
		return strconv.FormatBool(v)
	}
	return ""
}

func num(m map[string]any, k string) *float64 {
	switch v := m[k].(type) {
	case float64:
		return &v
	case json.Number:
		if f, err := v.Float64(); err == nil {
			return &f
		}
	case string:
		if f, err := strconv.ParseFloat(strings.TrimSuffix(strings.TrimSpace(v), "%"), 64); err == nil {
			return &f
		}
	}
	return nil
}

func boolean(m map[string]any, k string) bool {
	switch v := m[k].(type) {
	case bool:
		return v
	case string:
		return v == "true" || v == "1"
	case float64:
		return v != 0
	}
	return false
}

func EventFromMap(m map[string]any) EventInput {
	in := EventInput{
		SessionID: str(m, "session_id"), Model: str(m, "model"), ToolName: str(m, "tool_name"),
		ActionMessage: str(m, "action_message"), Status: strings.ToLower(str(m, "status")),
		TargetDevice: str(m, "target_device"), Progress: num(m, "progress"), SyncTask: boolean(m, "sync_task"),
	}
	if in.ActionMessage == "" { // friendly aliases
		in.ActionMessage = firstNonEmpty(str(m, "message"), str(m, "action"))
	}
	if f := num(m, "task_id"); f != nil && *f > 0 {
		id := int64(*f)
		in.TaskID = &id
	}
	if md, ok := m["metadata"].(map[string]any); ok {
		in.Metadata = md
	}
	return in
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if strings.TrimSpace(v) != "" {
			return v
		}
	}
	return ""
}

func clip(s string, n int) string {
	if len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n])
}

// taskStateFor turns the status an agent reports into that of its task.
func taskStateFor(eventStatus string) (status, outcome string) {
	switch eventStatus {
	case "complete":
		return "complete", ""
	case "error":
		return "pending", outcomeFailed
	}
	return "progress", ""
}

var validEventStatus = map[string]bool{"running": true, "complete": true, "error": true, "idle": true}

// RecordEvent stores an activity event, optionally creates/updates the linked
// task, and pushes it to every dashboard instantly.
func (a *App) RecordEvent(in EventInput) (McpEvent, error) {
	ev := McpEvent{
		SessionID:     clip(firstNonEmpty(in.SessionID, "default"), 80),
		Model:         clip(firstNonEmpty(in.Model, "Unknown LLM"), 120),
		ToolName:      clip(firstNonEmpty(in.ToolName, "activity"), 80),
		ActionMessage: clip(firstNonEmpty(in.ActionMessage, "Working..."), 1000),
		Status:        in.Status,
		TargetDevice:  clip(firstNonEmpty(in.TargetDevice, a.cfg.NodeName), 100),
		Metadata:      in.Metadata,
		CreatedAt:     nowISO(),
	}
	if !validEventStatus[ev.Status] {
		ev.Status = "running"
	}
	switch {
	case in.Progress != nil:
		ev.Progress = int(math.Round(math.Max(0, math.Min(100, *in.Progress))))
	case ev.Status == "complete":
		ev.Progress = 100
	}
	if ev.Metadata == nil {
		ev.Metadata = map[string]any{}
	}
	md, _ := json.Marshal(ev.Metadata)

	taskChanged := false
	if in.TaskID != nil && in.LinkOnly {
		ev.TaskID = in.TaskID
	} else if in.TaskID != nil {
		ev.TaskID = in.TaskID
		taskStatus, outcome := taskStateFor(ev.Status)
		res, err := a.store.Exec("UPDATE tasks SET status = ?, outcome = ?, result = ?, updated_at = ? WHERE id = ?",
			taskStatus, outcome, fmt.Sprintf("%s (%d%%)", ev.ActionMessage, ev.Progress), nowISO(), *in.TaskID)
		if err == nil {
			if n, _ := res.RowsAffected(); n > 0 {
				taskChanged = true
			}
		}
	} else if in.SyncTask {
		taskStatus, outcome := taskStateFor(ev.Status)
		if ev.Status == "idle" {
			taskStatus = "pending"
		}
		id, err := a.store.Insert(
			"INSERT INTO tasks (title, description, priority, target_device, status, outcome, result, created_at, updated_at) VALUES (?,?,?,?,?,?,?,?,?)",
			fmt.Sprintf("[%s] %s", ev.Model, ev.ActionMessage), "MCP tool: "+ev.ToolName, "high",
			ev.TargetDevice, taskStatus, outcome, ev.ActionMessage, nowISO(), nowISO())
		if err == nil {
			ev.TaskID = &id
			taskChanged = true
		}
	}

	id, err := a.store.Insert(
		`INSERT INTO mcp_events (session_id, model, tool_name, action_message, progress, status, target_device, task_id, metadata, created_at)
		 VALUES (?,?,?,?,?,?,?,?,?,?)`,
		ev.SessionID, ev.Model, ev.ToolName, ev.ActionMessage, ev.Progress, ev.Status, ev.TargetDevice, ev.TaskID, string(md), ev.CreatedAt)
	if err != nil {
		return ev, err
	}
	ev.ID = id
	a.store.Log("MCP", fmt.Sprintf("[%s] (%d%%) %s", ev.Model, ev.Progress, ev.ActionMessage))
	a.hub.Publish("", ev)
	if taskChanged {
		a.hub.Changed("tasks")
	}
	return ev, nil
}

// event is a shorthand for internal progress reports.
func (a *App) event(model, tool, msg string, progress float64, status string) {
	_, _ = a.RecordEvent(EventInput{Model: model, ToolName: tool, ActionMessage: msg, Progress: &progress, Status: status})
}

func (a *App) RecentEvents(limit int) []map[string]any {
	if limit < 1 || limit > 500 {
		limit = 40
	}
	rows, err := a.store.Query("SELECT * FROM mcp_events ORDER BY id DESC LIMIT ?", limit)
	if err != nil {
		return []map[string]any{}
	}
	for _, r := range rows {
		var md map[string]any
		if s, ok := r["metadata"].(string); ok && json.Unmarshal([]byte(s), &md) == nil {
			r["metadata"] = md
		} else {
			r["metadata"] = map[string]any{}
		}
	}
	return rows
}

// ---------- devices ----------

// PingAllDevices pings the whole fleet in parallel (a 20-node fleet takes ~2s, not 40s).
func (a *App) PingAllDevices() []map[string]any {
	devices, err := a.store.Query("SELECT id, ip_address, status FROM devices")
	if err != nil || len(devices) == 0 {
		return []map[string]any{}
	}
	results := make([]map[string]any, len(devices))
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	changed := false
	var mu sync.Mutex
	for i, d := range devices {
		wg.Add(1)
		go func(i int, d map[string]any) {
			defer wg.Done()
			sem <- struct{}{}
			defer func() { <-sem }()
			id := d["id"]
			ip, _ := d["ip_address"].(string)
			ok, ms := Ping(ip)
			status := "offline"
			if ok {
				status = "online"
			}
			a.store.Exec("UPDATE devices SET status = ?, last_ping = ?, latency_ms = ? WHERE id = ?", status, nowISO(), ms, id)
			mu.Lock()
			if d["status"] != status {
				changed = true
			}
			mu.Unlock()
			results[i] = map[string]any{"id": id, "status": status, "latency_ms": ms}
		}(i, d)
	}
	wg.Wait()
	if changed {
		a.store.Log("FLEET", "Device status changed")
	}
	a.hub.Changed("devices")
	return results
}

// ---------- reminders ----------

func (a *App) checkReminders() {
	due, err := a.store.Query("SELECT id, title, due_at FROM reminders WHERE is_done = 0 AND due_at <= ?", nowISO())
	if err != nil {
		return
	}
	for _, r := range due {
		a.store.Exec("UPDATE reminders SET is_done = 1 WHERE id = ?", r["id"])
		title, _ := r["title"].(string)
		a.store.Log("REMINDER", title)
		a.hub.Publish("reminder", r)
		a.event("MCPTRACKER", "reminder", "⏰ REMINDER: "+title, 100, "complete")
	}
	if len(due) > 0 {
		a.hub.Changed("reminders")
	}
}
