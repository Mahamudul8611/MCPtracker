package main

// Chats (v4.6): a conversation page on the dashboard.
//
// The operator talks to an open model on this device (Ollama), to Claude
// through Claude Code, or to the Claude API, and can switch model at any point
// in a chat. This file holds storage, the HTTP API and the live reply stream;
// chat_models.go talks to the models.
//
// Rules:
//   - A chat only writes text. The models get no tools here, so nothing in a
//     chat can run a command or change a file on this device. AI dispatch is
//     the place for that, behind the approval cards.
//   - Every route is under /api/ and therefore operator-only (routeAdmin).
//   - A reply is generated on the server, independent of the page: closing or
//     reloading the page does not lose it. One reply at a time per chat.

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"
)

const (
	chatMaxFiles     = 10
	chatMaxImageSize = 5 << 20
	chatMaxTextSize  = 512 << 10
	chatMaxMessage   = 400_000 // characters typed into one message
	chatBodyLimit    = 24 << 20
)

const chatSchema = `
CREATE TABLE IF NOT EXISTS chats (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  title TEXT NOT NULL,
  project_id INTEGER,
  provider TEXT DEFAULT '',
  model TEXT DEFAULT '',
  pinned INTEGER DEFAULT 0,
  created_at TEXT,
  updated_at TEXT
);
CREATE TABLE IF NOT EXISTS chat_messages (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  chat_id INTEGER NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
  role TEXT CHECK(role IN ('user','assistant')) NOT NULL,
  content TEXT NOT NULL DEFAULT '',
  thinking TEXT DEFAULT '',
  provider TEXT DEFAULT '',
  model TEXT DEFAULT '',
  status TEXT DEFAULT 'done',
  error TEXT DEFAULT '',
  created_at TEXT
);
CREATE TABLE IF NOT EXISTS chat_files (
  id INTEGER PRIMARY KEY AUTOINCREMENT,
  chat_id INTEGER NOT NULL REFERENCES chats(id) ON DELETE CASCADE,
  message_id INTEGER NOT NULL REFERENCES chat_messages(id) ON DELETE CASCADE,
  name TEXT NOT NULL,
  mime TEXT NOT NULL,
  size INTEGER NOT NULL,
  data BLOB NOT NULL,
  created_at TEXT
);
CREATE INDEX IF NOT EXISTS idx_chat_messages_chat ON chat_messages(chat_id, id);
CREATE INDEX IF NOT EXISTS idx_chat_files_message ON chat_files(message_id);
CREATE INDEX IF NOT EXISTS idx_chat_files_chat ON chat_files(chat_id);
`

var chatImageTypes = map[string]bool{"image/png": true, "image/jpeg": true, "image/gif": true, "image/webp": true}

// A model name may never look like a command-line flag.
var chatModelName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:/@\[\]-]{0,199}$`)

var validChatProvider = map[string]bool{"local": true, "claude": true, "claude-api": true}

// ---------- replies in progress ----------

// chatRun is one reply being written. Readers get everything written so far
// and then wait on changed, so a slow or late reader never misses a word.
type chatRun struct {
	cancel context.CancelFunc

	mu       sync.Mutex
	text     string
	thinking string
	finished bool
	changed  chan struct{}
}

func (r *chatRun) update(fn func()) {
	r.mu.Lock()
	fn()
	close(r.changed)
	r.changed = make(chan struct{})
	r.mu.Unlock()
}

func (r *chatRun) addText(s string)     { r.update(func() { r.text += s }) }
func (r *chatRun) addThinking(s string) { r.update(func() { r.thinking += s }) }

func (r *chatRun) snapshot() (text, thinking string, finished bool, changed <-chan struct{}) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.text, r.thinking, r.finished, r.changed
}

type chatRegistry struct {
	mu   sync.Mutex
	base context.Context
	runs map[int64]*chatRun
}

func newChatRegistry() *chatRegistry {
	return &chatRegistry{base: context.Background(), runs: map[int64]*chatRun{}}
}

// setBase ties replies to the server's lifetime, so a shutdown stops them.
func (g *chatRegistry) setBase(ctx context.Context) {
	g.mu.Lock()
	g.base = ctx
	g.mu.Unlock()
}

// begin reserves the chat for one reply. ok=false means one is being written.
func (g *chatRegistry) begin(id int64, timeout time.Duration) (*chatRun, context.Context, bool) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.runs[id] != nil {
		return nil, nil, false
	}
	ctx, cancel := context.WithTimeout(g.base, timeout)
	run := &chatRun{cancel: cancel, changed: make(chan struct{})}
	g.runs[id] = run
	return run, ctx, true
}

func (g *chatRegistry) end(id int64, run *chatRun) {
	run.cancel()
	g.mu.Lock()
	if g.runs[id] == run {
		delete(g.runs, id)
	}
	g.mu.Unlock()
	run.update(func() { run.finished = true })
}

func (g *chatRegistry) get(id int64) *chatRun {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.runs[id]
}

// ---------- routes ----------

func (a *App) chatRoutes(h func(string, http.HandlerFunc)) {
	h("GET /api/chat-models", func(w http.ResponseWriter, r *http.Request) { writeJSON(w, 200, a.chatModels(r.Context())) })
	h("GET /api/chat-library", a.handleChatLibrary)
	h("GET /api/chat-files/{id}", a.handleChatFile)
	h("GET /api/chats", a.handleChatList)
	h("POST /api/chats", a.handleChatCreate)
	h("GET /api/chats/{id}", a.handleChatGet)
	h("PATCH /api/chats/{id}", a.handleChatUpdate)
	h("DELETE /api/chats/{id}", a.handleChatDelete)
	h("POST /api/chats/{id}/messages", a.handleChatSend)
	h("POST /api/chats/{id}/retry", a.handleChatRetry)
	h("POST /api/chats/{id}/stop", a.handleChatStop)
	h("GET /api/chats/{id}/stream", a.handleChatStream)
}

const chatListSQL = `SELECT c.id, c.title, c.provider, c.model, c.pinned, c.created_at, c.updated_at,
  p.id AS project_id, p.name AS project_name
  FROM chats c LEFT JOIN projects p ON p.id = c.project_id`

func (a *App) handleChatList(w http.ResponseWriter, r *http.Request) {
	where, args := []string{}, []any{}
	if q := strings.TrimSpace(r.URL.Query().Get("q")); q != "" {
		like := "%" + strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(q) + "%"
		where = append(where, `(c.title LIKE ? ESCAPE '\' OR EXISTS (SELECT 1 FROM chat_messages m WHERE m.chat_id = c.id AND m.content LIKE ? ESCAPE '\'))`)
		args = append(args, like, like)
	}
	if p, err := strconv.ParseInt(r.URL.Query().Get("project_id"), 10, 64); err == nil {
		where, args = append(where, "p.id = ?"), append(args, p)
	}
	sql := chatListSQL
	if len(where) > 0 {
		sql += " WHERE " + strings.Join(where, " AND ")
	}
	rows, err := a.store.Query(sql+" ORDER BY c.updated_at DESC, c.id DESC", args...)
	for _, c := range rows {
		id, _ := c["id"].(int64)
		c["running"] = a.chats.get(id) != nil
	}
	a.rowsOr500(w, rows, err)
}

// chatProject checks an optional project id. nil means "no project".
func (a *App) chatProject(b map[string]any) (any, error) {
	f := num(b, "project_id")
	if f == nil || *f <= 0 {
		return nil, nil
	}
	if _, err := a.store.QueryOne("SELECT id FROM projects WHERE id = ?", int64(*f)); err != nil {
		return nil, errors.New("project not found")
	}
	return int64(*f), nil
}

func (a *App) handleChatCreate(w http.ResponseWriter, r *http.Request) {
	b, err := readBody(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	project, err := a.chatProject(b)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	id, err := a.store.Insert("INSERT INTO chats (title, project_id, created_at, updated_at) VALUES (?,?,?,?)",
		chatTitle(str(b, "title")), project, nowISO(), nowISO())
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.hub.Changed("chats")
	writeJSON(w, 201, map[string]any{"success": true, "id": id})
}

// chatByID answers the request itself when the chat can't be used.
func (a *App) chatByID(w http.ResponseWriter, r *http.Request) (map[string]any, int64, bool) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "invalid id")
		return nil, 0, false
	}
	c, err := a.store.QueryOne(chatListSQL+" WHERE c.id = ?", id)
	if errors.Is(err, ErrNotFound) {
		writeErr(w, 404, "chat not found")
		return nil, 0, false
	} else if err != nil {
		writeErr(w, 500, err.Error())
		return nil, 0, false
	}
	return c, id, true
}

func (a *App) handleChatGet(w http.ResponseWriter, r *http.Request) {
	// Read the run first: if it ends in between, the page asks for a finished
	// stream and reloads, instead of missing the reply.
	id, _ := pathID(r)
	running := a.chats.get(id) != nil
	c, id, ok := a.chatByID(w, r)
	if !ok {
		return
	}
	msgs, err := a.store.Query("SELECT * FROM chat_messages WHERE chat_id = ? ORDER BY id", id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	files, err := a.store.Query("SELECT id, message_id, name, mime, size FROM chat_files WHERE chat_id = ? ORDER BY id", id)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	byMessage := map[any][]map[string]any{}
	for _, f := range files {
		byMessage[f["message_id"]] = append(byMessage[f["message_id"]], f)
	}
	for _, m := range msgs {
		m["files"] = append([]map[string]any{}, byMessage[m["id"]]...)
	}
	c["running"], c["messages"] = running, msgs
	writeJSON(w, 200, c)
}

func (a *App) handleChatUpdate(w http.ResponseWriter, r *http.Request) {
	_, id, ok := a.chatByID(w, r)
	if !ok {
		return
	}
	b, err := readBody(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	sets, args := []string{}, []any{}
	if t := str(b, "title"); t != "" {
		sets, args = append(sets, "title = ?"), append(args, clip(t, 200))
	}
	if _, has := b["pinned"]; has {
		pinned := 0
		if boolean(b, "pinned") {
			pinned = 1
		}
		sets, args = append(sets, "pinned = ?"), append(args, pinned)
	}
	if _, has := b["project_id"]; has {
		project, err := a.chatProject(b)
		if err != nil {
			writeErr(w, 400, err.Error())
			return
		}
		sets, args = append(sets, "project_id = ?"), append(args, project)
	}
	if len(sets) == 0 {
		writeErr(w, 400, "nothing to update")
		return
	}
	if _, err := a.store.Exec("UPDATE chats SET "+strings.Join(sets, ", ")+" WHERE id = ?", append(args, id)...); err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	a.hub.Changed("chats")
	writeJSON(w, 200, map[string]any{"success": true})
}

func (a *App) handleChatDelete(w http.ResponseWriter, r *http.Request) {
	_, id, ok := a.chatByID(w, r)
	if !ok {
		return
	}
	if run := a.chats.get(id); run != nil {
		run.cancel()
	}
	if _, err := a.store.Exec("DELETE FROM chats WHERE id = ?", id); err != nil { // messages and files cascade
		writeErr(w, 500, err.Error())
		return
	}
	a.hub.Changed("chats")
	writeJSON(w, 200, map[string]any{"success": true})
}

// ---------- sending ----------

type chatFileIn struct {
	Name string `json:"name"`
	Mime string `json:"mime"`
	Data string `json:"data"` // base64

	raw []byte
}

type chatSendRequest struct {
	Content  string       `json:"content"`
	Provider string       `json:"provider"`
	Model    string       `json:"model"`
	Files    []chatFileIn `json:"files"`
}

func (q *chatSendRequest) check() error {
	if !validChatProvider[q.Provider] {
		return errors.New("provider must be local, claude or claude-api")
	}
	if q.Model != "" && !chatModelName.MatchString(q.Model) {
		return errors.New("invalid model name")
	}
	if utf8.RuneCountInString(q.Content) > chatMaxMessage {
		return fmt.Errorf("the message is too long (over %d characters)", chatMaxMessage)
	}
	if len(q.Files) > chatMaxFiles {
		return fmt.Errorf("attach at most %d files to one message", chatMaxFiles)
	}
	for i := range q.Files {
		f := &q.Files[i]
		f.Name = clip(firstNonEmpty(filepath.Base(strings.ReplaceAll(f.Name, `\`, "/")), "file"), 200)
		raw, err := base64.StdEncoding.DecodeString(f.Data)
		if err != nil || len(raw) == 0 {
			return fmt.Errorf("%s is empty or could not be read", f.Name)
		}
		// The content decides what a file is, not the name or the browser.
		if t := http.DetectContentType(raw); chatImageTypes[t] {
			if len(raw) > chatMaxImageSize {
				return fmt.Errorf("%s is too large (images up to 5 MB)", f.Name)
			}
			f.Mime = t
		} else if utf8.Valid(raw) && !strings.ContainsRune(string(raw), 0) {
			if len(raw) > chatMaxTextSize {
				return fmt.Errorf("%s is too large (text files up to 512 KB)", f.Name)
			}
			f.Mime = "text/plain"
		} else {
			return fmt.Errorf("%s can't be attached: use an image (PNG, JPEG, GIF, WebP) or a text file", f.Name)
		}
		f.raw, f.Data = raw, ""
	}
	if strings.TrimSpace(q.Content) == "" && len(q.Files) == 0 {
		return errors.New("type a message first")
	}
	return nil
}

func (a *App) chatTimeout() time.Duration {
	if a.cfg.ClaudeTimeout > 0 {
		return a.cfg.ClaudeTimeout
	}
	return 15 * time.Minute
}

func (a *App) handleChatSend(w http.ResponseWriter, r *http.Request) {
	_, id, ok := a.chatByID(w, r)
	if !ok {
		return
	}
	var req chatSendRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		var tooBig *http.MaxBytesError
		if errors.As(err, &tooBig) {
			writeErr(w, 413, "the attachments are too large together")
			return
		}
		writeErr(w, 400, "invalid JSON body: "+err.Error())
		return
	}
	if err := req.check(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	run, ctx, ok := a.chats.begin(id, a.chatTimeout())
	if !ok {
		writeErr(w, 409, "this chat is still answering")
		return
	}
	msgID, err := a.saveUserMessage(id, &req)
	if err != nil {
		a.chats.end(id, run)
		writeErr(w, 500, err.Error())
		return
	}
	a.hub.Changed("chats")
	go a.writeChatReply(ctx, id, run, req.Provider, req.Model)
	writeJSON(w, 202, map[string]any{"success": true, "message_id": msgID})
}

func (a *App) saveUserMessage(id int64, req *chatSendRequest) (int64, error) {
	tx, err := a.store.db.Begin()
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT INTO chat_messages (chat_id, role, content, created_at) VALUES (?, 'user', ?, ?)", id, req.Content, nowISO())
	if err != nil {
		return 0, err
	}
	msgID, _ := res.LastInsertId()
	for _, f := range req.Files {
		if _, err := tx.Exec("INSERT INTO chat_files (chat_id, message_id, name, mime, size, data, created_at) VALUES (?,?,?,?,?,?,?)",
			id, msgID, f.Name, f.Mime, len(f.raw), f.raw, nowISO()); err != nil {
			return 0, err
		}
	}
	if _, err := tx.Exec("UPDATE chats SET provider = ?, model = ?, updated_at = ? WHERE id = ?", req.Provider, req.Model, nowISO(), id); err != nil {
		return 0, err
	}
	return msgID, tx.Commit()
}

// handleChatRetry writes the last reply again, with the same or another model.
func (a *App) handleChatRetry(w http.ResponseWriter, r *http.Request) {
	_, id, ok := a.chatByID(w, r)
	if !ok {
		return
	}
	b, err := readBody(r)
	if err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	req := chatSendRequest{Content: "retry", Provider: str(b, "provider"), Model: str(b, "model")}
	if err := req.check(); err != nil {
		writeErr(w, 400, err.Error())
		return
	}
	run, ctx, ok := a.chats.begin(id, a.chatTimeout())
	if !ok {
		writeErr(w, 409, "this chat is still answering")
		return
	}
	last, err := a.store.QueryOne("SELECT MAX(id) AS id FROM chat_messages WHERE chat_id = ? AND role = 'user'", id)
	if err != nil || last["id"] == nil {
		a.chats.end(id, run)
		writeErr(w, 400, "there is no message to answer")
		return
	}
	_, err = a.store.Exec("DELETE FROM chat_messages WHERE chat_id = ? AND id > ?", id, last["id"])
	if err == nil {
		_, err = a.store.Exec("UPDATE chats SET provider = ?, model = ?, updated_at = ? WHERE id = ?", req.Provider, req.Model, nowISO(), id)
	}
	if err != nil {
		a.chats.end(id, run)
		writeErr(w, 500, err.Error())
		return
	}
	a.hub.Changed("chats")
	go a.writeChatReply(ctx, id, run, req.Provider, req.Model)
	writeJSON(w, 202, map[string]any{"success": true})
}

func (a *App) handleChatStop(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "invalid id")
		return
	}
	run := a.chats.get(id)
	if run != nil {
		run.cancel()
	}
	writeJSON(w, 200, map[string]any{"success": true, "stopped": run != nil})
}

// writeChatReply runs the model and saves what it wrote, also when it was
// stopped or failed half-way.
func (a *App) writeChatReply(ctx context.Context, id int64, run *chatRun, provider, model string) {
	defer func() {
		a.chats.end(id, run)
		a.hub.Changed("chats")
	}()
	usedModel, err := func() (used string, err error) {
		defer func() { // a bug in one reply must not take the server down
			if rec := recover(); rec != nil {
				err = fmt.Errorf("internal error: %v", rec)
			}
		}()
		turns, err := a.chatTurns(id)
		if err != nil {
			return "", err
		}
		return a.ai.chatReply(ctx, provider, model, turns, run)
	}()

	text, thinking, _, _ := run.snapshot()
	text = strings.TrimSpace(text)
	status, errText := "done", ""
	switch {
	case errors.Is(ctx.Err(), context.DeadlineExceeded):
		status, errText = "error", fmt.Sprintf("The reply took longer than %s (CLAUDE_TIMEOUT_MINUTES).", a.chatTimeout())
	case ctx.Err() != nil:
		status = "stopped"
	case err != nil:
		status, errText = "error", err.Error()
	case text == "":
		status, errText = "error", "The model returned no answer."
	}
	if errText != "" {
		a.store.Log("CHAT", fmt.Sprintf("Chat %d (%s): %s", id, provider, errText))
	}
	// The foreign key makes this a no-op if the chat was deleted meanwhile.
	if _, err := a.store.Exec(`INSERT INTO chat_messages (chat_id, role, content, thinking, provider, model, status, error, created_at)
		VALUES (?, 'assistant', ?, ?, ?, ?, ?, ?, ?)`, id, text, strings.TrimSpace(thinking), provider,
		firstNonEmpty(usedModel, model), status, errText, nowISO()); err == nil {
		a.store.Exec("UPDATE chats SET updated_at = ? WHERE id = ?", nowISO(), id)
	}
}

// ---------- live reply ----------

// handleChatStream sends the reply being written: first what is there already,
// then each new piece, then "done". The page then reloads the saved chat.
func (a *App) handleChatStream(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "invalid id")
		return
	}
	rc := http.NewResponseController(w)
	h := w.Header()
	h.Set("Content-Type", "text/event-stream")
	h.Set("Cache-Control", "no-cache")
	h.Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	send := func(event string, v any) bool {
		if _, err := w.Write(FormatSSE(event, v)); err != nil {
			return false
		}
		return rc.Flush() == nil
	}
	keepalive := time.NewTicker(15 * time.Second)
	defer keepalive.Stop()
	if run := a.chats.get(id); run != nil {
		sentText, sentThinking := 0, 0
		for {
			text, thinking, finished, changed := run.snapshot()
			if len(text) > sentText || len(thinking) > sentThinking {
				if !send("delta", map[string]string{"text": text[sentText:], "thinking": thinking[sentThinking:]}) {
					return
				}
				sentText, sentThinking = len(text), len(thinking)
			}
			if finished {
				break
			}
			select {
			case <-r.Context().Done():
				return
			case <-changed:
			case <-keepalive.C:
				if _, err := w.Write([]byte(": keepalive\n\n")); err != nil || rc.Flush() != nil {
					return
				}
			}
		}
	}
	send("done", map[string]any{"id": id})
}

// ---------- files and library ----------

func (a *App) handleChatFile(w http.ResponseWriter, r *http.Request) {
	id, ok := pathID(r)
	if !ok {
		writeErr(w, 400, "invalid id")
		return
	}
	var name, mimeType string
	var data []byte
	if err := a.store.db.QueryRow("SELECT name, mime, data FROM chat_files WHERE id = ?", id).Scan(&name, &mimeType, &data); err != nil {
		writeErr(w, 404, "file not found")
		return
	}
	if mimeType == "text/plain" {
		mimeType += "; charset=utf-8"
	}
	w.Header().Set("Content-Type", mimeType)
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "private, max-age=3600")
	w.Write(data)
}

// handleChatLibrary lists what the chats produced: attached files and the code
// blocks the models wrote, newest first.
func (a *App) handleChatLibrary(w http.ResponseWriter, r *http.Request) {
	files, err := a.store.Query(`SELECT f.id, f.name, f.mime, f.size, f.created_at, f.chat_id, c.title AS chat_title
		FROM chat_files f JOIN chats c ON c.id = f.chat_id ORDER BY f.id DESC LIMIT 200`)
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	msgs, err := a.store.Query("SELECT m.id, m.content, m.created_at, m.chat_id, c.title AS chat_title " +
		"FROM chat_messages m JOIN chats c ON c.id = m.chat_id " +
		"WHERE m.role = 'assistant' AND m.content LIKE '%```%' ORDER BY m.id DESC LIMIT 200")
	if err != nil {
		writeErr(w, 500, err.Error())
		return
	}
	code := []map[string]any{}
	for _, m := range msgs {
		text, _ := m["content"].(string)
		for _, b := range codeBlocks(text) {
			if len(code) == 200 {
				break
			}
			code = append(code, map[string]any{"language": b.Language, "content": b.Content,
				"created_at": m["created_at"], "chat_id": m["chat_id"], "chat_title": m["chat_title"]})
		}
	}
	writeJSON(w, 200, map[string]any{"files": files, "code": code})
}

type codeBlock struct{ Language, Content string }

// codeBlocks finds the ``` fenced blocks in a Markdown text.
func codeBlocks(text string) []codeBlock {
	var out []codeBlock
	var cur []string
	lang, fence, indent := "", "", 0
	for _, line := range strings.Split(text, "\n") {
		t := strings.TrimSpace(line)
		if fence == "" {
			if n := len(t) - len(strings.TrimLeft(t, "`")); n >= 3 && !strings.Contains(t[n:], "`") {
				fence, lang, cur = t[:n], "", nil
				indent = len(line) - len(strings.TrimLeft(line, " "))
				if f := strings.Fields(t[n:]); len(f) > 0 {
					lang = clip(f[0], 40)
				}
			}
			continue
		}
		if strings.HasPrefix(t, fence) && strings.Trim(t, "`") == "" {
			if body := strings.Join(cur, "\n"); strings.TrimSpace(body) != "" {
				out = append(out, codeBlock{lang, body})
			}
			fence = ""
			continue
		}
		// A block inside a list is indented with it; that is not part of the code.
		cur = append(cur, line[min(indent, len(line)-len(strings.TrimLeft(line, " "))):])
	}
	return out
}

// chatTitle makes a one-line title from the first message.
func chatTitle(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if s == "" {
		return "New chat"
	}
	r := []rune(s)
	if len(r) <= 60 {
		return s
	}
	cut := string(r[:60])
	if i := strings.LastIndex(cut, " "); i > 30 {
		cut = cut[:i]
	}
	return strings.TrimRight(cut, " ,.;:") + "…"
}
