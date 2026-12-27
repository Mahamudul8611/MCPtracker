package main

// The models behind the Chats page: Ollama on this device, Claude Code with
// the operator's own sign-in, and the Claude API. All three stream, all three
// get the whole conversation each time (so the model can change mid-chat), and
// none of them gets a tool.

import (
	"bufio"
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"sort"
	"strings"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	anthropicconfig "github.com/anthropics/anthropic-sdk-go/v2/config"
)

const chatDefaultAPIModel = "claude-opus-5-6"

// ---------- which models can be picked ----------

type chatModel struct {
	Provider string `json:"provider"`
	Model    string `json:"model"`
	Label    string `json:"label"`
	Detail   string `json:"detail,omitempty"`
}

type chatModelGroup struct {
	Name   string      `json:"name"`
	Models []chatModel `json:"models"`
	Note   string      `json:"note,omitempty"` // why nothing can be picked, and what to do
}

func (a *App) chatModels(ctx context.Context) map[string]any {
	local := a.localChatModels(ctx)

	code := chatModelGroup{Name: "Claude (Claude Code)", Models: []chatModel{}}
	if _, err := exec.LookPath(a.cfg.ClaudeCLIPath); err != nil {
		code.Note = "Claude Code was not found. Install it from https://code.claude.com and sign in once by running claude in a terminal, or set CLAUDE_CLI_PATH."
	} else {
		// Aliases: Claude Code resolves them to its newest model of that name.
		code.Models = []chatModel{
			{"claude", "", "Claude", firstNonEmpty(a.cfg.ClaudeModel, "Your Claude Code default")},
			{"claude", "opus", "Claude Opus", "For complex work"},
			{"claude", "sonnet", "Claude Sonnet", "For everyday tasks"},
			{"claude", "haiku", "Claude Haiku", "For quick answers"},
		}
	}

	api := chatModelGroup{Name: "Claude API", Models: []chatModel{}}
	if !anthropicCredentials() {
		api.Note = "Not set up. Run ant auth login or set ANTHROPIC_API_KEY. Not needed if you use Claude Code."
	} else {
		known := []chatModel{
			{"claude-api", "claude-opus-5-6", "Opus 5.6 API", "For complex work"},
			{"claude-api", "claude-sonnet-5-6", "Sonnet 5.6 API", "For everyday tasks"},
			{"claude-api", "claude-haiku-5-5", "Haiku 5.5 API", "For quick answers"},
		}
		if m := a.cfg.ClaudeModel; m != "" && m != known[0].Model && m != known[1].Model && m != known[2].Model {
			api.Models = append(api.Models, chatModel{"claude-api", m, m + " API", "CLAUDE_MODEL"})
		}
		api.Models = append(api.Models, known...)
	}

	// Start with a model on this device when there is one.
	var def *chatModel
	for _, g := range []chatModelGroup{local, code, api} {
		if def == nil && len(g.Models) > 0 {
			def = &g.Models[0]
		}
	}
	return map[string]any{"groups": []chatModelGroup{local, code, api}, "default": def}
}

// anthropicCredentials reports whether the SDK would find a sign-in.
func anthropicCredentials() bool {
	for _, k := range []string{"ANTHROPIC_API_KEY", "ANTHROPIC_AUTH_TOKEN", "ANTHROPIC_PROFILE", "ANTHROPIC_FEDERATION_RULE_ID"} {
		if os.Getenv(k) != "" {
			return true
		}
	}
	dir := anthropicconfig.DefaultDir()
	if dir == "" {
		return false
	}
	names, err := anthropicconfig.ListProfiles(dir)
	return err == nil && len(names) > 0
}

// localChatModels asks Ollama which models are downloaded. LOCAL_MODEL, which
// AI dispatch uses, comes first.
func (a *App) localChatModels(ctx context.Context) chatModelGroup {
	g := chatModelGroup{Name: "On this device", Models: []chatModel{}}
	preferred := firstNonEmpty(a.cfg.LocalModel, localDefaultModel)
	ctx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()
	var out struct {
		Models []struct {
			Name       string `json:"name"`
			Size       int64  `json:"size"`
			RemoteHost string `json:"remote_host"`
			Details    struct {
				Family string `json:"family"`
				Params string `json:"parameter_size"`
			} `json:"details"`
		} `json:"models"`
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, a.cfg.LocalURL+"/api/tags", nil)
	if err == nil {
		var resp *http.Response
		if resp, err = a.ai.client.Do(req); err == nil {
			defer resp.Body.Close()
			if resp.StatusCode != http.StatusOK {
				err = fmt.Errorf("HTTP %d", resp.StatusCode)
			} else {
				err = json.NewDecoder(io.LimitReader(resp.Body, 8<<20)).Decode(&out)
			}
		}
	}
	if err != nil {
		g.Note = fmt.Sprintf("Ollama is not answering at %s. Install it from https://ollama.com or start it, then run: ollama pull %s", a.cfg.LocalURL, preferred)
		return g
	}
	for _, m := range out.Models {
		if strings.Contains(m.Details.Family, "bert") || strings.Contains(strings.ToLower(m.Name), "embed") {
			continue // embedding models can't chat
		}
		detail := []string{}
		if m.Details.Params != "" {
			detail = append(detail, m.Details.Params)
		}
		if m.RemoteHost != "" || strings.HasSuffix(m.Name, "-cloud") || strings.HasSuffix(m.Name, ":cloud") {
			detail = append(detail, "runs in Ollama's cloud, not on this device")
		} else if m.Size > 0 {
			detail = append(detail, fmt.Sprintf("%.1f GB", float64(m.Size)/1e9))
		}
		g.Models = append(g.Models, chatModel{"local", m.Name, strings.TrimSuffix(m.Name, ":latest"), strings.Join(detail, " · ")})
	}
	isPreferred := func(m chatModel) bool { return m.Model == preferred || m.Model == preferred+":latest" }
	sort.SliceStable(g.Models, func(i, j int) bool { return isPreferred(g.Models[i]) && !isPreferred(g.Models[j]) })
	if len(g.Models) == 0 {
		g.Note = "Ollama is running but has no chat model yet. Run: ollama pull " + preferred
	}
	return g
}

// ---------- the conversation ----------

type chatImage struct {
	Mime string
	Data string // base64
}

type chatTurn struct {
	Role   string
	Text   string
	Images []chatImage
}

// chatTurns loads what the model should see: every message except failed
// replies. Text files become part of the message they came with.
func (a *App) chatTurns(id int64) ([]chatTurn, error) {
	c, err := a.store.QueryOne(`SELECT p.name, p.description FROM chats c LEFT JOIN projects p ON p.id = c.project_id WHERE c.id = ?`, id)
	if err != nil {
		return nil, err
	}
	files := map[int64][]chatFileIn{}
	rows, err := a.store.db.Query("SELECT message_id, name, mime, data FROM chat_files WHERE chat_id = ? ORDER BY id", id)
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var msg int64
		var f chatFileIn
		if err := rows.Scan(&msg, &f.Name, &f.Mime, &f.raw); err != nil {
			rows.Close()
			return nil, err
		}
		files[msg] = append(files[msg], f)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	msgs, err := a.store.Query("SELECT id, role, content FROM chat_messages WHERE chat_id = ? AND (role = 'user' OR (status != 'error' AND content != '')) ORDER BY id", id)
	if err != nil {
		return nil, err
	}
	var turns []chatTurn
	for i, m := range msgs {
		msgID, _ := m["id"].(int64)
		role, _ := m["role"].(string)
		content, _ := m["content"].(string)
		t := chatTurn{Role: role}
		var b strings.Builder
		if name, _ := c["name"].(string); i == 0 && name != "" {
			fmt.Fprintf(&b, "(This chat belongs to my project %q.", name)
			if d, _ := c["description"].(string); d != "" {
				b.WriteString(" About the project: " + d)
			}
			b.WriteString(")\n\n")
		}
		for _, f := range files[msgID] {
			if chatImageTypes[f.Mime] {
				t.Images = append(t.Images, chatImage{f.Mime, base64.StdEncoding.EncodeToString(f.raw)})
			} else {
				fmt.Fprintf(&b, "Attached file %q:\n<file>\n%s\n</file>\n\n", f.Name, f.raw)
			}
		}
		b.WriteString(content)
		if t.Text = strings.TrimSpace(b.String()); t.Text == "" {
			t.Text = "(see the attached image)"
		}
		turns = append(turns, t)
	}
	if len(turns) == 0 || turns[len(turns)-1].Role != "user" {
		return nil, errors.New("there is no message to answer")
	}
	return turns, nil
}

// chatSystemPrompt stays on one line without quotes: Claude Code gets it as a
// command-line argument, also on Windows.
func (c *AIConnector) chatSystemPrompt() string {
	return "You are a helpful assistant in the Chats page of MCPTracker, a dashboard the user runs on their own device. " +
		"Today is " + time.Now().Format("Monday, 2 January 2006") + ". Answer in the language of the user and format answers in Markdown. " +
		"You have no tools here: you cannot run commands, open files or browse the web. " +
		"If the user wants something done on the device, say that AI dispatch on the Tasks page can do it, with their approval."
}

func (c *AIConnector) chatReply(ctx context.Context, provider, model string, turns []chatTurn, run *chatRun) (string, error) {
	switch provider {
	case "local":
		return c.chatLocal(ctx, model, turns, run)
	case "claude":
		return c.chatClaudeCode(ctx, model, turns, run)
	case "claude-api":
		return c.chatClaudeAPI(ctx, model, turns, run)
	}
	return "", errors.New("unknown provider " + provider)
}

// ---------- Ollama ----------

type ollamaChatTurn struct {
	Role    string   `json:"role"`
	Content string   `json:"content"`
	Images  []string `json:"images,omitempty"`
}

func (c *AIConnector) chatLocal(ctx context.Context, model string, turns []chatTurn, run *chatRun) (string, error) {
	cfg := c.app.cfg
	model = firstNonEmpty(model, cfg.LocalModel, localDefaultModel)
	numCtx := cfg.LocalNumCtx
	if numCtx <= 0 {
		numCtx = 16384
	}
	// Ollama drops the oldest messages when a chat outgrows the context, but
	// it would cut a single oversized message without telling anyone.
	if last := turns[len(turns)-1].Text; len(last)/4 > numCtx {
		return model, fmt.Errorf("this message is too long for the local model's context (LOCAL_NUM_CTX=%d). Shorten it, raise LOCAL_NUM_CTX, or pick Claude", numCtx)
	}
	messages := []ollamaChatTurn{{Role: "system", Content: c.chatSystemPrompt()}}
	for _, t := range turns {
		m := ollamaChatTurn{Role: t.Role, Content: t.Text}
		for _, img := range t.Images {
			m.Images = append(m.Images, img.Data)
		}
		messages = append(messages, m)
	}
	body := map[string]any{
		"model": model, "stream": true, "messages": messages, "think": cfg.LocalThink, "keep_alive": "30m",
		"options": map[string]any{"num_ctx": numCtx}, // same as AI dispatch, so Ollama keeps one copy loaded
	}
	err := c.ollamaStream(ctx, cfg.LocalURL+"/api/chat", body, run)
	if err != nil && strings.Contains(err.Error(), "does not support thinking") {
		delete(body, "think")
		err = c.ollamaStream(ctx, cfg.LocalURL+"/api/chat", body, run)
	}
	if err != nil {
		return model, localError(err, cfg.LocalURL, model)
	}
	return model, nil
}

// ollamaStream reads one JSON object per line and passes each piece on.
func (c *AIConnector) ollamaStream(ctx context.Context, url string, body any, run *chatRun) error {
	b, _ := json.Marshal(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(b))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := c.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, firstNonEmpty(e.Error, clip(string(raw), 300)))
	}
	dec := json.NewDecoder(resp.Body)
	for {
		var part struct {
			Message    ollamaMessage `json:"message"`
			Done       bool          `json:"done"`
			DoneReason string        `json:"done_reason"`
			Error      string        `json:"error"`
		}
		if err := dec.Decode(&part); err != nil {
			if errors.Is(err, io.EOF) {
				return errors.New("Ollama stopped before the answer was finished")
			}
			return err
		}
		if part.Error != "" {
			return errors.New(part.Error)
		}
		if part.Message.Thinking != "" {
			run.addThinking(part.Message.Thinking)
		}
		if part.Message.Content != "" {
			run.addText(part.Message.Content)
		}
		if part.Done {
			if part.DoneReason == "length" {
				run.addText("\n\n*(Answer cut off: raise LOCAL_NUM_CTX.)*")
			}
			return nil
		}
	}
}

// ---------- Claude Code ----------

// chatCLIPrompt packs the conversation into one user message, because a print
// run of Claude Code only takes new user messages.
func chatCLIPrompt(turns []chatTurn) []map[string]any {
	var blocks []map[string]any
	text := func(s string) { blocks = append(blocks, map[string]any{"type": "text", "text": s}) }
	images := func(t chatTurn) {
		for _, img := range t.Images {
			blocks = append(blocks, map[string]any{"type": "image",
				"source": map[string]any{"type": "base64", "media_type": img.Mime, "data": img.Data}})
		}
	}
	last := turns[len(turns)-1]
	if len(turns) > 1 {
		text("This is our conversation so far. Continue it.")
		for _, t := range turns[:len(turns)-1] {
			images(t)
			who := "User"
			if t.Role == "assistant" {
				who = "You"
			}
			text(who + ":\n" + t.Text)
		}
		text("My new message, which you should answer now:")
	}
	images(last)
	text(last.Text)
	return blocks
}

func (c *AIConnector) chatClaudeCode(ctx context.Context, model string, turns []chatTurn, run *chatRun) (string, error) {
	cfg := c.app.cfg
	bin, err := exec.LookPath(cfg.ClaudeCLIPath)
	if err != nil {
		return model, fmt.Errorf("Claude Code was not found (%s). Install it from https://code.claude.com, sign in once by running `claude` in a terminal, or set CLAUDE_CLI_PATH", cfg.ClaudeCLIPath)
	}
	dir, err := os.MkdirTemp("", "mcptracker-chat-*") // an empty folder: nothing of yours is in view
	if err != nil {
		return model, err
	}
	defer os.RemoveAll(dir)

	// No built-in tools, no MCP servers and no skills: Claude can only write.
	args := []string{"-p", "--input-format", "stream-json", "--output-format", "stream-json", "--verbose",
		"--include-partial-messages", "--no-session-persistence", "--permission-mode", "default",
		"--tools", "", "--strict-mcp-config", "--disable-slash-commands", "--system-prompt", c.chatSystemPrompt()}
	if m := firstNonEmpty(model, cfg.ClaudeModel); m != "" {
		args = append(args, "--model", m)
	}
	input, err := json.Marshal(map[string]any{"type": "user",
		"message": map[string]any{"role": "user", "content": chatCLIPrompt(turns)}})
	if err != nil {
		return model, err
	}
	cmd := exec.CommandContext(ctx, bin, args...)
	cmd.Dir = dir
	cmd.Stdin = bytes.NewReader(append(input, '\n'))
	cmd.WaitDelay = 5 * time.Second
	cmd.Env = claudeEnv()
	hideWindow(cmd)
	var stderr strings.Builder
	cmd.Stderr = &limitedWriter{b: &stderr, max: 16 << 10}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return model, err
	}
	if err := cmd.Start(); err != nil {
		return model, fmt.Errorf("start Claude Code: %w", err)
	}

	var final *claudeStreamMsg
	sc := bufio.NewScanner(stdout)
	sc.Buffer(make([]byte, 64<<10), 16<<20)
	for sc.Scan() {
		var m struct {
			claudeStreamMsg
			Event struct {
				Type  string `json:"type"`
				Delta struct {
					Type     string `json:"type"`
					Text     string `json:"text"`
					Thinking string `json:"thinking"`
				} `json:"delta"`
			} `json:"event"`
		}
		if json.Unmarshal(sc.Bytes(), &m) != nil {
			continue
		}
		switch m.Type {
		case "system":
			if m.Subtype == "init" && m.Model != "" {
				model = m.Model
			}
		case "stream_event":
			switch m.Event.Delta.Type {
			case "text_delta":
				run.addText(m.Event.Delta.Text)
			case "thinking_delta":
				if m.Event.Delta.Thinking != "" {
					run.addThinking(m.Event.Delta.Thinking)
				}
			}
		case "result":
			res := m.claudeStreamMsg
			final = &res
		}
	}
	waitErr := cmd.Wait()
	if ctx.Err() != nil {
		return model, ctx.Err()
	}
	const signIn = " (open a terminal on this device as the user that runs MCPTracker, run `claude` once and sign in)"
	needsSignIn := func(s string) bool {
		s = strings.ToLower(s)
		return strings.Contains(s, "login") || strings.Contains(s, "authenticat") || strings.Contains(s, "not signed in") || strings.Contains(s, "api key")
	}
	if final == nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" && waitErr != nil {
			msg = waitErr.Error()
		}
		if needsSignIn(msg) {
			msg += signIn
		}
		return model, fmt.Errorf("Claude Code ended without a result: %s", clip(firstNonEmpty(msg, "no output"), 800))
	}
	if final.IsError {
		msg := clip(firstNonEmpty(final.Result, final.Subtype, "unknown error"), 1500)
		if needsSignIn(msg) {
			msg += signIn
		}
		return model, fmt.Errorf("Claude Code reported an error: %s", msg)
	}
	if text, _, _, _ := run.snapshot(); strings.TrimSpace(text) == "" {
		run.addText(final.Result) // an older CLI without partial messages
	}
	return model, nil
}

// ---------- Claude API ----------

func (c *AIConnector) chatClaudeAPI(ctx context.Context, model string, turns []chatTurn, run *chatRun) (string, error) {
	model = firstNonEmpty(model, c.app.cfg.ClaudeModel, chatDefaultAPIModel)
	params := anthropic.BetaMessageNewParams{
		Model:        anthropic.Model(model),
		MaxTokens:    32000,
		System:       []anthropic.BetaTextBlockParam{{Text: c.chatSystemPrompt()}},
		CacheControl: anthropic.NewBetaCacheControlEphemeralParam(), // the history is resent every turn
	}
	if !strings.Contains(model, "haiku") { // Haiku has no server-side refusal fallback
		params.Fallbacks = anthropic.BetaFallbacksParamOfDefault()
		params.Betas = []anthropic.AnthropicBeta{anthropic.AnthropicBetaServerSideFallback2026_07_01}
	}
	for _, t := range turns {
		var blocks []anthropic.BetaContentBlockParamUnion
		for _, img := range t.Images {
			blocks = append(blocks, anthropic.NewBetaImageBlock(anthropic.BetaBase64ImageSourceParam{
				Data: img.Data, MediaType: anthropic.BetaBase64ImageSourceMediaType(img.Mime)}))
		}
		blocks = append(blocks, anthropic.NewBetaTextBlock(t.Text))
		if t.Role == "assistant" {
			params.Messages = append(params.Messages, anthropic.BetaMessageParam{OfAssistant: &anthropic.BetaAssistantMessageParam{Content: blocks}})
		} else {
			params.Messages = append(params.Messages, anthropic.NewBetaUserMessage(blocks...))
		}
	}

	client := claudeAPINewClient()
	stream := client.Beta.Messages.NewStreaming(ctx, params)
	defer stream.Close()
	var stop anthropic.BetaStopReason
	for stream.Next() {
		switch ev := stream.Current().AsAny().(type) {
		case anthropic.BetaRawMessageStartEvent:
			if ev.Message.Model != "" {
				model = string(ev.Message.Model)
			}
		case anthropic.BetaRawContentBlockDeltaEvent:
			switch d := ev.Delta.AsAny().(type) {
			case anthropic.BetaTextDelta:
				run.addText(d.Text)
			case anthropic.BetaThinkingDelta:
				if d.Thinking != "" {
					run.addThinking(d.Thinking)
				}
			}
		case anthropic.BetaRawMessageDeltaEvent:
			stop = ev.Delta.StopReason
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *anthropic.Error
		if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusUnauthorized {
			return model, fmt.Errorf("Anthropic API sign-in missing or invalid: run `ant auth login` or set ANTHROPIC_API_KEY (%v)", err)
		}
		return model, err
	}
	switch stop {
	case anthropic.BetaStopReasonRefusal:
		return model, errors.New("Claude declined to answer this")
	case anthropic.BetaStopReasonMaxTokens:
		run.addText("\n\n*(Answer cut off at the output limit.)*")
	case "":
		return model, errors.New("the connection to the Claude API ended before the answer was finished")
	}
	return model, nil
}
