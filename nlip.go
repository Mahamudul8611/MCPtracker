package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"time"
)

// NLIPSubmessage implements ECMA-430 submessage structure.
type NLIPSubmessage struct {
	Format    string `json:"format"`
	Subformat string `json:"subformat"`
	Content   any    `json:"content"`
	Label     string `json:"label,omitempty"`
}

// NLIPMessage implements ECMA-430 top-level JSON message envelope.
type NLIPMessage struct {
	MessageType string           `json:"messagetype,omitempty"`
	Control     *bool            `json:"control,omitempty"`
	Format      string           `json:"format"`
	Subformat   string           `json:"subformat"`
	Content     any              `json:"content"`
	Label       string           `json:"label,omitempty"`
	Submessages []NLIPSubmessage `json:"submessages,omitempty"`
}

// NLIPAgentPeer stores discovered or saved external NLIP-compliant endpoints.
type NLIPAgentPeer struct {
	ID               string `json:"id"`
	Name             string `json:"name"`
	URL              string `json:"url"`
	Builtin          bool   `json:"builtin"`
	HasToken         bool   `json:"has_token"`
	bearerToken      string
	Protocol         string   `json:"protocol"`
	Runtime          string   `json:"runtime,omitempty"`
	SupportedFormats []string `json:"supported_formats"`
	Capabilities     []string `json:"capabilities"`
	AuthProfile      string   `json:"auth_profile"`
	LastStatus       string   `json:"last_status"`
	LastSeenAt       string   `json:"last_seen_at,omitempty"`
	AddedAt          string   `json:"added_at"`
	TLSFingerprint   string   `json:"tls_fingerprint,omitempty"` // certificate the operator trusted (filled in for the list)
}

type NLIPOutboundRequest struct {
	PeerID         string           `json:"peer_id,omitempty"`
	TargetURL      string           `json:"target_url,omitempty"`
	AgentName      string           `json:"agent_name,omitempty"`
	BearerToken    string           `json:"bearer_token,omitempty"`
	SessionID      string           `json:"session_id,omitempty"`
	Control        bool             `json:"control,omitempty"`
	Format         string           `json:"format,omitempty"`
	Subformat      string           `json:"subformat,omitempty"`
	Content        any              `json:"content"`
	AttachmentName string           `json:"attachment_name,omitempty"`
	AttachmentMime string           `json:"attachment_mime,omitempty"`
	AttachmentB64  string           `json:"attachment_base64,omitempty"`
	Location       string           `json:"location,omitempty"`
	Submessages    []NLIPSubmessage `json:"submessages,omitempty"`
}

type NLIPSessionTurn struct {
	TurnNumber      int         `json:"turn_number"`
	Timestamp       string      `json:"timestamp"`
	TargetURL       string      `json:"target_url"`
	Mode            string      `json:"mode"`
	RequestSummary  string      `json:"request_summary"`
	ResponseSummary string      `json:"response_summary"`
	HTTPStatus      int         `json:"http_status"`
	TokenEchoed     bool        `json:"token_echoed"`
	SentEnvelope    NLIPMessage `json:"sent_envelope"`
	ReceivedMessage NLIPMessage `json:"received_message"`
}

type NLIPSession struct {
	ID        string            `json:"id"`
	Title     string            `json:"title"`
	PeerURL   string            `json:"peer_url"`
	PeerName  string            `json:"peer_name"`
	TurnCount int               `json:"turn_count"`
	CreatedAt string            `json:"created_at"`
	UpdatedAt string            `json:"updated_at"`
	Turns     []NLIPSessionTurn `json:"turns"`
}

type NLIPPendingConsent struct {
	ID          string           `json:"id"`
	Action      string           `json:"action"` // containers | pods | vms | telemetry | ai
	CallerAddr  string           `json:"caller_addr"`
	CallerAgent string           `json:"caller_agent"`
	CallerID    string           `json:"caller_id"`
	AgentName   string           `json:"agent_name"`
	SessionID   string           `json:"session_id"`
	Format      string           `json:"format"`
	Subformat   string           `json:"subformat"`
	Task        string           `json:"task,omitempty"` // what the operator asked for (commands from AI dispatch)
	Summary     string           `json:"summary"`
	Submessages []NLIPSubmessage `json:"submessages,omitempty"`
	CreatedAt   string           `json:"created_at"`
	ExpiresAt   string           `json:"expires_at"`
	Status      string           `json:"status"`
	decisionCh  chan bool
}

// selfPeer is this device's own entry, always first in the list.
func selfPeer() NLIPAgentPeer {
	return NLIPAgentPeer{
		ID:               "self",
		Name:             "This device (MCPTRACKER)",
		URL:              "http://127.0.0.1:3000/nlip",
		Builtin:          true,
		Protocol:         "ECMA-430 / ECMA-431",
		Runtime:          "Go " + runtime.Version(),
		SupportedFormats: []string{"text", "token", "structured", "binary", "location", "generic"},
		Capabilities:     []string{"device_telemetry", "virtual_machines", "docker_containers", "kubernetes_pods", "consent_gate"},
		AuthProfile:      "Operator token (this device)",
		LastStatus:       "local",
		AddedAt:          time.Now().UTC().Format(time.RFC3339),
	}
}

func newPeerID() string {
	return fmt.Sprintf("peer-%d-%s", time.Now().UnixMilli(), mustRandomHex(3))
}

var (
	nlipPeersMu sync.RWMutex
	nlipPeers   = []NLIPAgentPeer{selfPeer()}

	nlipSessionsMu sync.RWMutex
	nlipSessions   = map[string]*NLIPSession{}

	nlipConsentMu   sync.RWMutex
	nlipConsentMode = "approve_host_actions" // approve_host_actions | strict_all | auto_approve
	nlipPendingMap  = map[string]*NLIPPendingConsent{}
)

func nlipBoolPtr(b bool) *bool { return &b }

func extractTokenSubmessages(msg NLIPMessage) []NLIPSubmessage {
	var tokens []NLIPSubmessage
	for _, sm := range msg.Submessages {
		if strings.EqualFold(strings.TrimSpace(sm.Format), "token") {
			tokens = append(tokens, sm)
		}
	}
	return tokens
}

func extractSessionIDFromTokens(tokens []NLIPSubmessage) string {
	for _, t := range tokens {
		if t.Content != nil {
			s := strings.TrimSpace(fmt.Sprintf("%v", t.Content))
			if s != "" {
				return s
			}
		}
	}
	return "stateless"
}

func validateNLIPMessage(msg NLIPMessage) error {
	f := strings.ToLower(strings.TrimSpace(msg.Format))
	if f == "" {
		return fmt.Errorf("missing required ECMA-430 field: 'format'")
	}
	switch f {
	case "text", "token", "structured", "binary", "location", "generic":
	default:
		return fmt.Errorf("unsupported NLIP format '%s' (allowed: text, token, structured, binary, location, generic)", msg.Format)
	}
	if strings.TrimSpace(msg.Subformat) == "" {
		return fmt.Errorf("missing required ECMA-430 field: 'subformat'")
	}
	if msg.Content == nil {
		return fmt.Errorf("missing required ECMA-430 field: 'content'")
	}
	return nil
}

// emitNLIPActivity records a live event in-process. (v4.2 posted it back to
// http://127.0.0.1:$PORT/api/mcp/events with the server token, which broke
// under TLS and borrowed the token; see G7.)
func (a *App) emitNLIPActivity(model, toolName, actionMsg string, progress int, status string) {
	if a == nil || a.store == nil {
		return
	}
	a.event(model, toolName, clip(actionMsg, 1000), float64(progress), status)
}

// selfNLIPURL is where this server's own NLIP endpoint answers locally.
func (a *App) selfNLIPURL() string {
	scheme := "http"
	if a.cfg.TLSEnabled {
		scheme = "https"
	}
	port := a.cfg.Port
	if port == 0 {
		port = 3000
	}
	return fmt.Sprintf("%s://127.0.0.1:%d/nlip", scheme, port)
}

// securityPosture describes, honestly, what this server provides against
// ECMA-434 Profile 1 (7.1.1 TLS, 7.1.2 agent authentication, 7.1.3 ethics).
func (a *App) securityPosture() map[string]any {
	p := map[string]any{
		"tls":                        a.cfg.TLSEnabled,
		"client_auth":                "bearer token per agent (operator token + agent tokens)",
		"signature_scheme":           signatureScheme,
		"hmac_signing":               a.hmacKey() != nil,
		"ethics_statement":           "/.well-known/nlip-ethics",
		"security_statement":         "/.well-known/nlip-security",
		"rate_limit_per_minute":      a.cfg.RateLimitPerMinute,
		"ecma434_profile1_tls":       a.cfg.TLSEnabled,
		"ecma434_profile1_agent_id":  a.cfg.TLSEnabled,
		"ecma434_profile1_ethics":    true,
		"ecma434_profile1_satisfied": a.cfg.TLSEnabled,
	}
	if a.cfg.TLSEnabled {
		p["tls_cert_sha256"] = a.cfg.TLSFingerprint
	}
	if a.identity != nil {
		p["server_public_key_ed25519"] = a.identity.PublicKeyB64()
	}
	return p
}

func (a *App) buildNLIPCapabilitiesResponse(echoTokens []NLIPSubmessage) NLIPMessage {
	hostname := a.cfg.NodeName
	if hostname == "" {
		hostname, _ = os.Hostname()
	}
	nlipConsentMu.RLock()
	cMode := nlipConsentMode
	nlipConsentMu.RUnlock()

	policy := map[string]any{
		"protocol":           "ECMA-430",
		"http_binding":       "ECMA-431",
		"agent_name":         "MCPTRACKER v" + AppVersion,
		"node":               hostname,
		"os":                 runtime.GOOS,
		"arch":               runtime.GOARCH,
		"runtime":            runtime.Version(),
		"supported_formats":  []string{"text", "token", "structured", "binary", "location", "generic"},
		"capabilities":       []string{"device_telemetry", "virtual_machines", "docker_containers", "kubernetes_pods", "ai_dispatch", "consent_gate"},
		"intents":            []string{"telemetry", "containers", "pods", "vms", "ai"},
		"intent_hint":        `add a submessage {"format":"structured","subformat":"json","label":"intent","content":{"action":"telemetry"}}`,
		"auth_profile":       "Bearer token (one per agent)",
		"consent_policy":     cMode,
		"security":           a.securityPosture(),
		"realtime_dashboard": true,
	}

	subs := append([]NLIPSubmessage{
		{
			Format:    "structured",
			Subformat: "json",
			Label:     "capabilities",
			Content:   policy,
		},
	}, echoTokens...)

	return NLIPMessage{
		MessageType: "Response",
		Control:     nlipBoolPtr(true),
		Format:      "text",
		Subformat:   "english",
		Content:     fmt.Sprintf("MCPTRACKER (%s) supports ECMA-430/431 NLIP over HTTP with formats [text, token, structured, binary, location, generic], multi-turn sessions, and tool-boundary consent.", hostname),
		Submessages: subs,
	}
}

func runQuickCmd(bin string, args ...string) string {
	path, err := exec.LookPath(bin)
	if err != nil {
		return ""
	}
	out, err := exec.Command(path, args...).CombinedOutput()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func newConsentID() string {
	h, _ := randomHex(8)
	return "consent-" + h
}

// waitForOperatorConsent holds the request until the operator decides, for at
// most 45 seconds. The decision is written to the audit log (P3).
func (a *App) waitForOperatorConsent(ctx context.Context, info nlipRequestInfo, msg NLIPMessage, action, summary, sessionID string) bool {
	id := newConsentID()
	ua := info.userAgent
	if ua == "" {
		ua = "NLIP Peer"
	}
	now := time.Now().UTC()
	item := &NLIPPendingConsent{
		ID:          id,
		Action:      action,
		CallerAddr:  info.remote,
		CallerAgent: ua,
		CallerID:    info.caller.ID,
		AgentName:   info.caller.Name,
		SessionID:   sessionID,
		Format:      msg.Format,
		Subformat:   msg.Subformat,
		Summary:     visibleText(summary),
		Submessages: msg.Submessages,
		CreatedAt:   now.Format(time.RFC3339),
		ExpiresAt:   now.Add(45 * time.Second).Format(time.RFC3339),
		Status:      "pending",
		decisionCh:  make(chan bool, 1),
	}

	decision, approved := a.awaitConsent(ctx, item, 45*time.Second,
		fmt.Sprintf("CONSENT REQUIRED [%s] (%s) from %s (%s): %s", id, action, info.caller.Name, info.remote, ellipsis(summary, 300)))
	if a.audit != nil {
		a.audit.Append("consent-gate", info.caller.ID, sessionID, action, info.sigStatus, decision+" "+id, []byte(summary))
	}
	return approved
}

// awaitConsent puts item in the dashboard's consent dock and waits for the
// operator. It returns the decision (consent_approved, consent_denied,
// consent_timeout or consent_abandoned) and whether the item was approved.
// Anything other than an explicit approval counts as a refusal.
func (a *App) awaitConsent(ctx context.Context, item *NLIPPendingConsent, timeout time.Duration, activity string) (string, bool) {
	if item.decisionCh == nil {
		item.decisionCh = make(chan bool, 1)
	}
	nlipConsentMu.Lock()
	nlipPendingMap[item.ID] = item
	nlipConsentMu.Unlock()

	if a.hub != nil {
		a.hub.Publish("nlip_consent", item)
	}
	a.emitNLIPActivity("SafeOSE Consent Gate", "nlip.consent_required", activity, 50, "running")

	defer func() {
		nlipConsentMu.Lock()
		delete(nlipPendingMap, item.ID)
		nlipConsentMu.Unlock()
		if a.hub != nil {
			a.hub.Publish("change", map[string]any{"topic": "nlip_consent"})
		}
	}()

	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case approved := <-item.decisionCh:
		if approved {
			return "consent_approved", true
		}
		return "consent_denied", false
	case <-timer.C:
		return "consent_timeout", false
	case <-ctx.Done():
		return "consent_abandoned", false
	}
}

func summarizeMultimodalSubmessages(subs []NLIPSubmessage) []map[string]any {
	var attachments []map[string]any
	for _, sm := range subs {
		f := strings.ToLower(strings.TrimSpace(sm.Format))
		if f == "binary" || f == "location" || f == "generic" {
			raw := fmt.Sprintf("%v", sm.Content)
			attachments = append(attachments, map[string]any{
				"format":    sm.Format,
				"subformat": sm.Subformat,
				"label":     sm.Label,
				"size":      len(raw),
			})
		}
	}
	return attachments
}

// processNLIPContent runs one approved action. The "ai" action calls the AI
// connector in-process, marked as untrusted input (G7, G10).
func (a *App) processNLIPContent(ctx context.Context, msg NLIPMessage, action string, caller *Caller) (string, any) {
	var textInput string
	switch v := msg.Content.(type) {
	case string:
		textInput = v
	default:
		b, _ := json.Marshal(v)
		textInput = string(b)
	}

	attachments := summarizeMultimodalSubmessages(msg.Submessages)
	attNote := ""
	if len(attachments) > 0 {
		attNote = fmt.Sprintf(" (+%d multimodal submessage(s))", len(attachments))
	}

	hostname := a.cfg.NodeName
	if hostname == "" {
		hostname, _ = os.Hostname()
	}

	switch action {
	case "containers":
		out := runQuickCmd("docker", "ps", "--format", "{{.Names}} ({{.Image}}) - {{.Status}}")
		if out == "" {
			out = "No running Docker containers found or Docker CLI unavailable."
		}
		return "Docker Containers on " + hostname + attNote + ":\n" + out, map[string]any{"source": "docker", "raw": out, "attachments": attachments}

	case "pods":
		out := runQuickCmd("kubectl", "get", "pods", "-A", "--no-headers")
		if out == "" {
			out = "No Kubernetes pods found or kubectl unavailable."
		}
		return "Kubernetes Pods on " + hostname + attNote + ":\n" + out, map[string]any{"source": "kubernetes", "raw": out, "attachments": attachments}

	case "vms":
		kvm := runQuickCmd("virsh", "list", "--all")
		vbox := runQuickCmd("VBoxManage", "list", "vms")
		combined := strings.TrimSpace(kvm + "\n" + vbox)
		if combined == "" {
			combined = "No KVM or VirtualBox VMs detected."
		}
		return "Virtual Machines on " + hostname + attNote + ":\n" + combined, map[string]any{"source": "hypervisors", "raw": combined, "attachments": attachments}

	case "telemetry":
		uptime := runQuickCmd("uptime", "-p")
		summary := fmt.Sprintf("Node %s (%s/%s) online%s. Uptime: %s. CPUs: %d.", hostname, runtime.GOOS, runtime.GOARCH, attNote, uptime, runtime.NumCPU())
		return summary, map[string]any{"node": hostname, "os": runtime.GOOS, "arch": runtime.GOARCH, "cpus": runtime.NumCPU(), "uptime": uptime, "attachments": attachments}
	}

	if a.ai != nil {
		res := a.ai.Dispatch(ctx, DispatchRequest{Prompt: textInput, TargetDevice: "localhost", Untrusted: true, Origin: "NLIP " + caller.Name})
		if res.Answer != "" {
			return res.Answer + attNote, res
		}
	}
	return fmt.Sprintf("MCPTRACKER (%s) processed NLIP [%s/%s]%s: %s", hostname, msg.Format, msg.Subformat, attNote, textInput), map[string]any{"attachments": attachments}
}

type nlipRequestInfo struct {
	caller    *Caller
	remote    string
	userAgent string
	binding   string
	sigStatus string
	raw       []byte
}

type nlipResult struct {
	status    int
	reply     NLIPMessage
	auditHash string
}

func nlipTextReply(label, text string, echo []NLIPSubmessage) NLIPMessage {
	return NLIPMessage{MessageType: "Response", Control: nlipBoolPtr(true), Format: "text", Subformat: "english",
		Label: label, Content: text, Submessages: echo}
}

// serveNLIP is the one path every inbound NLIP request takes, over HTTP or
// WebSocket, with the caller's own identity (G7, G9, G10, G11).
func (a *App) serveNLIP(ctx context.Context, info nlipRequestInfo, msg NLIPMessage) nlipResult {
	if info.caller == nil {
		info.caller = operatorCaller
	}
	if info.sigStatus == "" {
		info.sigStatus = sigUnsigned
	}
	echoTokens := extractTokenSubmessages(msg)
	// Activity is recorded in order (no goroutines): the dashboard shows an
	// agent's latest event, so the closing one must come last.
	agent, started := "NLIP "+info.caller.Name, false
	finish := func(status int, decision string, reply NLIPMessage) nlipResult {
		res := nlipResult{status: status, reply: reply}
		if a.audit != nil {
			res.auditHash = a.audit.Append(info.binding, info.caller.ID, extractSessionIDFromTokens(echoTokens), msg.Format, info.sigStatus, decision, info.raw).EntryHash
		}
		if started && status >= 400 {
			a.emitNLIPActivity(agent, "nlip.response", fmt.Sprintf("NLIP REFUSED (%s): %s", decision, clip(valueString(reply.Content), 300)), 100, "error")
		}
		return res
	}

	if err := validateNLIPMessage(msg); err != nil {
		return finish(http.StatusBadRequest, "schema_rejected", nlipTextReply("error", err.Error(), echoTokens))
	}
	sessionID := extractSessionIDFromTokens(echoTokens)
	isControl := (msg.Control != nil && *msg.Control) || strings.EqualFold(msg.MessageType, "Control")
	summaryText := valueString(msg.Content)

	if isControl {
		// Answered at once, so it is a single finished event.
		a.emitNLIPActivity(agent, "nlip.discover", fmt.Sprintf("NLIP DISCOVERY from %s: capabilities sent", info.caller.Name), 100, "complete")
		return finish(http.StatusOK, "capabilities", a.buildNLIPCapabilitiesResponse(echoTokens))
	}

	started = true
	a.emitNLIPActivity(
		agent,
		fmt.Sprintf("nlip.%s/%s", strings.ToLower(msg.Format), strings.ToLower(msg.Subformat)),
		fmt.Sprintf("NLIP INBOUND [%s/%s] from %s (session=%s): %s", msg.Format, msg.Subformat, info.caller.Name, sessionID, clip(summaryText, 300)),
		30,
		"running",
	)

	action, err := explicitIntent(msg)
	if err != nil {
		return finish(http.StatusBadRequest, "intent_rejected", nlipTextReply("error", err.Error(), echoTokens))
	}
	if action == "" {
		action = classifyNLIPAction(summaryText)
	}

	switch a.nlipVerdict(action, info.caller) {
	case verdictDeny:
		a.emitNLIPActivity("SafeOSE Consent Gate", "nlip.policy_denied", fmt.Sprintf("POLICY DENIED %s FOR %s", action, info.caller.Name), 100, "error")
		return finish(http.StatusForbidden, "policy_denied:"+action, nlipTextReply("policy_denied",
			fmt.Sprintf("The '%s' action is not allowed for this agent by MCPTRACKER policy.", action), echoTokens))
	case verdictConsent:
		if tooLargeToShow(visibleText(summaryText)) {
			return finish(http.StatusRequestEntityTooLarge, decisionTooLarge+":"+action, nlipTextReply(decisionTooLarge,
				fmt.Sprintf("This message needs the operator's approval, but it is too large to show in full (limit %d characters). Send a shorter one.", maxApprovalText), echoTokens))
		}
		if !a.waitForOperatorConsent(ctx, info, msg, action, summaryText, sessionID) {
			a.emitNLIPActivity("SafeOSE Consent Gate", "nlip.consent_denied", "DENIED NLIP ACTION: "+clip(summaryText, 300), 100, "error")
			return finish(http.StatusForbidden, "consent_denied:"+action, nlipTextReply("consent_denied",
				"Execution denied or timed out at MCPTRACKER operator consent gate.", echoTokens))
		}
		a.emitNLIPActivity("SafeOSE Consent Gate", "nlip.consent_approved", "APPROVED NLIP ACTION: "+clip(summaryText, 300), 100, "complete")
		a.emitNLIPActivity(agent, "nlip.running", fmt.Sprintf("WORKING ON (%s): %s", action, clip(summaryText, 300)), 60, "running")
	}

	answerText, structuredData := a.processNLIPContent(ctx, msg, action, info.caller)
	progressStatus := "complete"
	if d, ok := structuredData.(DispatchResult); ok && d.Status == "error" {
		progressStatus = "error"
	}
	if a.cfg.NLIPOutputFilter {
		rd := a.newRedactor()
		answerText = rd.text(answerText)
		if structuredData != nil {
			b, _ := json.Marshal(structuredData)
			var generic any
			if json.Unmarshal(b, &generic) == nil {
				structuredData = rd.any(generic)
			}
		}
	}
	subs := append([]NLIPSubmessage{}, echoTokens...)
	if structuredData != nil {
		subs = append(subs, NLIPSubmessage{Format: "structured", Subformat: "json", Label: "execution_result", Content: structuredData})
	}
	reply := NLIPMessage{
		MessageType: "Response",
		Control:     nlipBoolPtr(false),
		Format:      "text",
		Subformat:   "english",
		Label:       "action:" + action,
		Content:     answerText,
		Submessages: subs,
	}
	a.emitNLIPActivity(agent, "nlip.response", fmt.Sprintf("NLIP RESPONDED (%s): %s", action, clip(answerText, 300)), 100, progressStatus)
	return finish(http.StatusOK, "allowed:"+action, reply)
}

// handleNLIPInbound serves GET/POST /nlip, /api/nlip, and GET /.well-known/nlip.
func (a *App) handleNLIPInbound(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodGet {
		w.Header().Set("Content-Type", "application/json")
		json.NewEncoder(w).Encode(a.buildNLIPCapabilitiesResponse(nil))
		return
	}
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}
	bodyBytes, err := io.ReadAll(io.LimitReader(r.Body, 8<<20))
	if err != nil {
		writeNLIPError(w, http.StatusBadRequest, "Failed to read NLIP request body", nil)
		return
	}
	var msg NLIPMessage
	if err := json.Unmarshal(bodyBytes, &msg); err != nil {
		writeNLIPError(w, http.StatusBadRequest, "Invalid JSON in NLIP envelope: "+err.Error(), nil)
		return
	}
	res := a.serveNLIP(r.Context(), nlipRequestInfo{caller: callerFrom(r.Context()), remote: r.RemoteAddr,
		userAgent: r.Header.Get("User-Agent"), binding: "ECMA-431/ISO-26638-HTTP", raw: bodyBytes}, msg)
	if res.auditHash != "" {
		w.Header().Set("X-NLIP-Audit-Hash", res.auditHash)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(res.status)
	json.NewEncoder(w).Encode(res.reply)
}

func writeNLIPError(w http.ResponseWriter, code int, reason string, echoTokens []NLIPSubmessage) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	json.NewEncoder(w).Encode(nlipTextReply("error", reason, echoTokens))
}

// resolveNLIPTarget finds the URL and token for an outbound call. The
// built-in "self" peer uses the operator token: the operator is already
// authenticated to /api/nlip/send, and the call never leaves this machine.
func (a *App) resolveNLIPTarget(peerID, rawURL, overrideToken string) (targetURL, peerName, token string, peerIdx int, err error) {
	targetURL, peerName, token, peerIdx, err = resolveNLIPTargetRaw(peerID, rawURL, overrideToken)
	if err == nil && token == "" && peerIdx == 0 {
		token = a.cfg.Token
	}
	return
}

func resolveNLIPTargetRaw(peerID, rawURL, overrideToken string) (targetURL, peerName, token string, peerIdx int, err error) {
	nlipPeersMu.RLock()
	defer nlipPeersMu.RUnlock()

	if peerID != "" {
		for i, p := range nlipPeers {
			if p.ID == peerID {
				tok := strings.TrimSpace(overrideToken)
				if tok == "" {
					tok = p.bearerToken
				}
				return p.URL, p.Name, tok, i, nil
			}
		}
		return "", "", "", -1, fmt.Errorf("saved peer '%s' not found", peerID)
	}

	targetURL = strings.TrimSpace(rawURL)
	if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
		return "", "", "", -1, fmt.Errorf("target_url must start with http:// or https://")
	}
	for i, p := range nlipPeers {
		if p.URL == targetURL {
			tok := strings.TrimSpace(overrideToken)
			if tok == "" {
				tok = p.bearerToken
			}
			return p.URL, p.Name, tok, i, nil
		}
	}
	return targetURL, targetURL, strings.TrimSpace(overrideToken), -1, nil
}

// handleNLIPDiscover probes an external NLIP agent via ECMA-430 control negotiation and saves/updates it.
func (a *App) handleNLIPDiscover(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req struct {
		PeerID      string `json:"peer_id"`
		TargetURL   string `json:"target_url"`
		Name        string `json:"name"`
		BearerToken string `json:"bearer_token"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid JSON"}`, http.StatusBadRequest)
		return
	}

	targetURL, existingName, token, _, err := a.resolveNLIPTarget(req.PeerID, req.TargetURL, req.BearerToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}

	probeToken := fmt.Sprintf("discover-%d", time.Now().UnixMilli())
	probeEnv := NLIPMessage{
		MessageType: "Control",
		Control:     nlipBoolPtr(true),
		Format:      "text",
		Subformat:   "english",
		Content:     "Discover NLIP capabilities and supported formats",
		Submessages: []NLIPSubmessage{
			{Format: "token", Subformat: "discovery", Content: probeToken},
		},
	}

	wireBytes, _ := json.Marshal(probeEnv)
	httpReq, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(wireBytes))
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}

	client, err := a.nlipHTTPClient(targetURL, 10*time.Second)
	var resp *http.Response
	if err == nil {
		resp, err = client.Do(httpReq)
	}
	if err != nil {
		if writeUntrustedCert(w, targetURL, err) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{"success": false, "http_status": 502, "error": err.Error()})
		return
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 2<<20))
	var reply NLIPMessage
	json.Unmarshal(respBytes, &reply)

	formats := []string{"text", "token"}
	caps := []string{"nlip_endpoint"}
	agentName := strings.TrimSpace(req.Name)
	if agentName == "" && existingName != targetURL {
		agentName = existingName
	}
	runtimeInfo := ""
	tokenEchoed := false

	for _, sm := range reply.Submessages {
		if strings.EqualFold(sm.Format, "token") && fmt.Sprintf("%v", sm.Content) == probeToken {
			tokenEchoed = true
		}
		if strings.EqualFold(sm.Format, "structured") {
			if m, ok := sm.Content.(map[string]any); ok {
				if an, ok := m["agent_name"].(string); ok && an != "" && (agentName == "" || strings.HasPrefix(agentName, "http")) {
					agentName = an
				}
				if rt, ok := m["runtime"].(string); ok {
					runtimeInfo = rt
				}
				if sf, ok := m["supported_formats"].([]any); ok {
					formats = nil
					for _, x := range sf {
						formats = append(formats, fmt.Sprintf("%v", x))
					}
				}
				if cp, ok := m["capabilities"].([]any); ok {
					caps = nil
					for _, x := range cp {
						caps = append(caps, fmt.Sprintf("%v", x))
					}
				}
			}
		}
	}

	if agentName == "" {
		agentName = targetURL
	}

	okStatus := resp.StatusCode >= 200 && resp.StatusCode < 300
	statusStr := "offline"
	if okStatus {
		if req.PeerID == "self" {
			statusStr = "local"
		} else {
			statusStr = "online"
		}
	}

	authProfile := "Open / Token Echo"
	if token != "" {
		authProfile = "Bearer token"
	}

	now := time.Now().UTC().Format(time.RFC3339)
	var savedPeer NLIPAgentPeer

	nlipPeersMu.Lock()
	foundIdx := -1
	for i := range nlipPeers {
		if (req.PeerID != "" && nlipPeers[i].ID == req.PeerID) || nlipPeers[i].URL == targetURL {
			foundIdx = i
			break
		}
	}
	if foundIdx >= 0 {
		p := &nlipPeers[foundIdx]
		if !p.Builtin && agentName != "" {
			p.Name = agentName
		}
		if strings.TrimSpace(req.BearerToken) != "" {
			p.bearerToken = strings.TrimSpace(req.BearerToken)
			p.HasToken = true
		}
		if runtimeInfo != "" {
			p.Runtime = runtimeInfo
		}
		p.SupportedFormats = formats
		p.Capabilities = caps
		p.AuthProfile = authProfile
		p.LastStatus = statusStr
		p.LastSeenAt = now
		savedPeer = *p
	} else {
		savedPeer = NLIPAgentPeer{
			ID:               newPeerID(),
			Name:             agentName,
			URL:              targetURL,
			Builtin:          false,
			HasToken:         token != "",
			bearerToken:      token,
			Protocol:         "ECMA-430 / ECMA-431",
			Runtime:          runtimeInfo,
			SupportedFormats: formats,
			Capabilities:     caps,
			AuthProfile:      authProfile,
			LastStatus:       statusStr,
			LastSeenAt:       now,
			AddedAt:          now,
		}
		nlipPeers = append(nlipPeers, savedPeer)
	}
	a.savePeer(savedPeer)
	nlipPeersMu.Unlock()

	if a != nil && a.hub != nil {
		a.hub.Publish("change", map[string]any{"topic": "nlip_peers"})
	}
	go a.emitNLIPActivity("NLIP Discovery", "nlip.discover", fmt.Sprintf("DISCOVERED NLIP AGENT: %s (%s)", savedPeer.Name, targetURL), 100, "complete")

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"success":          okStatus,
		"http_status":      resp.StatusCode,
		"token_echoed":     tokenEchoed,
		"peer":             savedPeer,
		"received_message": reply,
	})
}

// handleNLIPOutboundClient serves POST /api/nlip/send with persistent session tracking & multimodal submessages.
func (a *App) handleNLIPOutboundClient(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	var req NLIPOutboundRequest
	if err := json.NewDecoder(io.LimitReader(r.Body, 8<<20)).Decode(&req); err != nil {
		http.Error(w, `{"error":"Invalid request JSON"}`, http.StatusBadRequest)
		return
	}

	targetURL, peerName, token, _, err := a.resolveNLIPTarget(req.PeerID, req.TargetURL, req.BearerToken)
	if err != nil {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		json.NewEncoder(w).Encode(map[string]any{"error": err.Error()})
		return
	}
	if req.AgentName != "" {
		peerName = req.AgentName
	}

	format := req.Format
	if format == "" {
		format = "text"
	}
	subformat := req.Subformat
	if subformat == "" {
		subformat = "english"
	}

	sessionID := strings.TrimSpace(req.SessionID)
	if sessionID == "" {
		sessionID = fmt.Sprintf("sess-%d", time.Now().UnixMilli())
	}

	subs := []NLIPSubmessage{
		{
			Format:    "token",
			Subformat: "session",
			Content:   sessionID,
		},
	}

	if strings.TrimSpace(req.AttachmentB64) != "" {
		ext := strings.TrimPrefix(strings.ToLower(filepath.Ext(req.AttachmentName)), ".")
		if ext == "" {
			ext = "octet-stream"
		}
		subs = append(subs, NLIPSubmessage{
			Format:    "binary",
			Subformat: ext,
			Label:     req.AttachmentName,
			Content:   req.AttachmentB64,
		})
	}

	if strings.TrimSpace(req.Location) != "" {
		subs = append(subs, NLIPSubmessage{
			Format:    "location",
			Subformat: "geo",
			Label:     "location",
			Content:   strings.TrimSpace(req.Location),
		})
	}

	subs = append(subs, req.Submessages...)

	msgType := "Request"
	if req.Control {
		msgType = "Control"
	}

	envelope := NLIPMessage{
		MessageType: msgType,
		Control:     nlipBoolPtr(req.Control),
		Format:      format,
		Subformat:   subformat,
		Content:     req.Content,
		Submessages: subs,
	}

	a.emitNLIPActivity(
		"NLIP Client -> "+peerName,
		"nlip.outbound",
		fmt.Sprintf("SENDING NLIP [%s/%s] (session=%s) TO %s", format, subformat, sessionID, peerName),
		35,
		"running",
	)

	wireBytes, _ := json.Marshal(envelope)
	httpReq, err := http.NewRequest(http.MethodPost, targetURL, bytes.NewReader(wireBytes))
	if err != nil {
		http.Error(w, fmt.Sprintf(`{"error":%q}`, err.Error()), http.StatusBadRequest)
		return
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("Accept", "application/json")
	if token != "" {
		httpReq.Header.Set("Authorization", "Bearer "+token)
	}

	// The other side may wait 45 s for its operator, then for a local model.
	client, err := a.nlipHTTPClient(targetURL, 60*time.Second+a.agentAITimeout())
	var resp *http.Response
	if err == nil {
		resp, err = client.Do(httpReq)
	}
	if err != nil {
		a.emitNLIPActivity("NLIP Client -> "+peerName, "nlip.error", "NLIP SEND FAILED: "+err.Error(), 100, "error")
		if writeUntrustedCert(w, targetURL, err) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadGateway)
		json.NewEncoder(w).Encode(map[string]any{
			"success":     false,
			"http_status": 502,
			"error":       err.Error(),
			"request":     envelope,
		})
		return
	}
	defer resp.Body.Close()

	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 4<<20))
	var parsedReply NLIPMessage
	jsonErr := json.Unmarshal(respBytes, &parsedReply)

	tokenEchoed := false
	if jsonErr == nil {
		for _, sm := range parsedReply.Submessages {
			if strings.EqualFold(sm.Format, "token") && fmt.Sprintf("%v", sm.Content) == sessionID {
				tokenEchoed = true
				break
			}
		}
	}

	now := time.Now().UTC().Format(time.RFC3339)
	reqSummary := fmt.Sprintf("%v", req.Content)
	respSummary := fmt.Sprintf("%v", parsedReply.Content)
	if respSummary == "<nil>" || respSummary == "" {
		respSummary = string(respBytes)
	}

	nlipSessionsMu.Lock()
	sess, exists := nlipSessions[sessionID]
	if !exists {
		title := reqSummary
		if len(title) > 36 {
			title = title[:36] + "..."
		}
		sess = &NLIPSession{
			ID:        sessionID,
			Title:     title,
			PeerURL:   targetURL,
			PeerName:  peerName,
			CreatedAt: now,
		}
		nlipSessions[sessionID] = sess
	}
	sess.PeerURL = targetURL
	sess.PeerName = peerName
	sess.UpdatedAt = now
	sess.Turns = append(sess.Turns, NLIPSessionTurn{
		TurnNumber:      len(sess.Turns) + 1,
		Timestamp:       now,
		TargetURL:       targetURL,
		Mode:            fmt.Sprintf("%s/%s", format, subformat),
		RequestSummary:  reqSummary,
		ResponseSummary: respSummary,
		HTTPStatus:      resp.StatusCode,
		TokenEchoed:     tokenEchoed,
		SentEnvelope:    envelope,
		ReceivedMessage: parsedReply,
	})
	sess.TurnCount = len(sess.Turns)
	sessionSnapshot := *sess
	a.saveSessionTurn(sessionSnapshot, sess.Turns[len(sess.Turns)-1])
	nlipSessionsMu.Unlock()

	if a != nil && a.hub != nil {
		a.hub.Publish("change", map[string]any{"topic": "nlip_sessions"})
	}
	a.emitNLIPActivity(
		"NLIP Client -> "+peerName,
		"nlip.reply",
		fmt.Sprintf("NLIP REPLY (%d, token_echoed=%v): %s", resp.StatusCode, tokenEchoed, respSummary),
		100,
		"complete",
	)

	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(map[string]any{
		"success":          resp.StatusCode >= 200 && resp.StatusCode < 300,
		"http_status":      resp.StatusCode,
		"token_echoed":     tokenEchoed,
		"session_id":       sessionID,
		"session":          sessionSnapshot,
		"sent_envelope":    envelope,
		"received_message": parsedReply,
		"raw_response":     string(respBytes),
	})
}

func (a *App) handleNLIPSessions(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	switch r.Method {
	case http.MethodGet:
		nlipSessionsMu.RLock()
		list := make([]NLIPSession, 0, len(nlipSessions))
		for _, s := range nlipSessions {
			list = append(list, *s)
		}
		nlipSessionsMu.RUnlock()
		sort.Slice(list, func(i, j int) bool { return list[i].UpdatedAt > list[j].UpdatedAt })
		json.NewEncoder(w).Encode(list)

	case http.MethodDelete:
		id := r.URL.Query().Get("id")
		nlipSessionsMu.Lock()
		if err := a.deleteSessions(id); err != nil {
			nlipSessionsMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": "The sessions could not be removed: " + err.Error()})
			return
		}
		if id != "" {
			delete(nlipSessions, id)
		} else {
			nlipSessions = map[string]*NLIPSession{}
		}
		nlipSessionsMu.Unlock()
		if a != nil && a.hub != nil {
			a.hub.Publish("change", map[string]any{"topic": "nlip_sessions"})
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleNLIPConsent(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		nlipConsentMu.RLock()
		mode := nlipConsentMode
		pending := make([]*NLIPPendingConsent, 0, len(nlipPendingMap))
		for _, item := range nlipPendingMap {
			pending = append(pending, item)
		}
		nlipConsentMu.RUnlock()
		json.NewEncoder(w).Encode(map[string]any{
			"mode":    mode,
			"pending": pending,
		})

	case http.MethodPost:
		var body struct {
			Mode     string `json:"mode,omitempty"`
			ID       string `json:"id,omitempty"`
			Approved *bool  `json:"approved,omitempty"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			http.Error(w, `{"error":"Invalid JSON"}`, http.StatusBadRequest)
			return
		}
		if body.Mode != "" {
			if !validConsentModes[body.Mode] {
				w.WriteHeader(http.StatusBadRequest)
				json.NewEncoder(w).Encode(map[string]any{"error": "mode must be approve_host_actions, strict_all or auto_approve"})
				return
			}
			if err := a.setConsentMode(body.Mode); err != nil {
				w.WriteHeader(http.StatusInternalServerError)
				json.NewEncoder(w).Encode(map[string]any{"error": "The setting could not be saved: " + err.Error()})
				return
			}
			if a != nil && a.hub != nil {
				a.hub.Publish("change", map[string]any{"topic": "nlip_consent"})
			}
			json.NewEncoder(w).Encode(map[string]any{"success": true, "mode": body.Mode})
			return
		}
		if body.ID != "" && body.Approved != nil {
			nlipConsentMu.RLock()
			item, ok := nlipPendingMap[body.ID]
			nlipConsentMu.RUnlock()
			if ok {
				select {
				case item.decisionCh <- *body.Approved:
				default:
				}
			}
			if a != nil && a.hub != nil {
				a.hub.Publish("change", map[string]any{"topic": "nlip_consent"})
			}
			json.NewEncoder(w).Encode(map[string]any{"success": ok, "id": body.ID, "approved": *body.Approved})
			return
		}
		http.Error(w, `{"error":"Specify mode or (id + approved)"}`, http.StatusBadRequest)

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}

func (a *App) handleNLIPPeers(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")

	switch r.Method {
	case http.MethodGet:
		nlipPeersMu.RLock()
		out := make([]NLIPAgentPeer, len(nlipPeers))
		copy(out, nlipPeers)
		nlipPeersMu.RUnlock()
		if r.Host != "" && len(out) > 0 && out[0].ID == "self" {
			scheme := "http"
			if r.TLS != nil {
				scheme = "https"
			}
			out[0].URL = fmt.Sprintf("%s://%s/nlip", scheme, r.Host)
		}
		for i := range out {
			if !out[i].Builtin {
				out[i].TLSFingerprint, _ = a.tlsPin(out[i].URL)
			}
		}
		json.NewEncoder(w).Encode(out)

	case http.MethodPost:
		var req struct {
			Name        string `json:"name"`
			URL         string `json:"url"`
			BearerToken string `json:"bearer_token"`
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || strings.TrimSpace(req.URL) == "" {
			http.Error(w, `{"error":"Valid agent url required"}`, http.StatusBadRequest)
			return
		}
		targetURL := strings.TrimSpace(req.URL)
		if !strings.HasPrefix(targetURL, "http://") && !strings.HasPrefix(targetURL, "https://") {
			http.Error(w, `{"error":"URL must start with http:// or https://"}`, http.StatusBadRequest)
			return
		}
		tok := strings.TrimSpace(req.BearerToken)
		now := time.Now().UTC().Format(time.RFC3339)

		nlipPeersMu.Lock()
		for i := range nlipPeers {
			if nlipPeers[i].URL == targetURL {
				if nlipPeers[i].Builtin {
					nlipPeersMu.Unlock()
					http.Error(w, `{"error":"Built-in peer cannot be overwritten"}`, http.StatusBadRequest)
					return
				}
				if strings.TrimSpace(req.Name) != "" {
					nlipPeers[i].Name = strings.TrimSpace(req.Name)
				}
				if tok != "" {
					nlipPeers[i].bearerToken = tok
					nlipPeers[i].HasToken = true
					nlipPeers[i].AuthProfile = "Bearer token"
				}
				updated := nlipPeers[i]
				a.savePeer(updated)
				nlipPeersMu.Unlock()
				if a != nil && a.hub != nil {
					a.hub.Publish("change", map[string]any{"topic": "nlip_peers"})
				}
				json.NewEncoder(w).Encode(updated)
				return
			}
		}

		name := strings.TrimSpace(req.Name)
		if name == "" {
			name = targetURL
		}
		authProfile := "Open / Token Echo"
		if tok != "" {
			authProfile = "Bearer token"
		}
		peer := NLIPAgentPeer{
			ID:               newPeerID(),
			Name:             name,
			URL:              targetURL,
			Builtin:          false,
			HasToken:         tok != "",
			bearerToken:      tok,
			Protocol:         "ECMA-430 / ECMA-431",
			SupportedFormats: []string{"text", "token", "structured"},
			Capabilities:     []string{"nlip_agent"},
			AuthProfile:      authProfile,
			LastStatus:       "saved",
			AddedAt:          now,
		}
		nlipPeers = append(nlipPeers, peer)
		a.savePeer(peer)
		nlipPeersMu.Unlock()

		if a != nil && a.hub != nil {
			a.hub.Publish("change", map[string]any{"topic": "nlip_peers"})
		}
		w.WriteHeader(http.StatusCreated)
		json.NewEncoder(w).Encode(peer)

	case http.MethodDelete:
		id := r.PathValue("id")
		if id == "" {
			id = r.URL.Query().Get("id")
		}
		nlipPeersMu.Lock()
		if err := a.deletePeer(id); err != nil {
			nlipPeersMu.Unlock()
			w.WriteHeader(http.StatusInternalServerError)
			json.NewEncoder(w).Encode(map[string]any{"error": "The agent could not be removed: " + err.Error()})
			return
		}
		filtered := make([]NLIPAgentPeer, 0, len(nlipPeers))
		removedURL := ""
		for _, p := range nlipPeers {
			if p.ID == id && !p.Builtin {
				removedURL = p.URL
				continue
			}
			filtered = append(filtered, p)
		}
		nlipPeers = filtered
		stillUsed := false
		for _, p := range nlipPeers {
			stillUsed = stillUsed || tlsPinHost(p.URL) == tlsPinHost(removedURL)
		}
		nlipPeersMu.Unlock()
		if !stillUsed {
			a.forgetTLSPin(removedURL)
		}
		if a != nil && a.hub != nil {
			a.hub.Publish("change", map[string]any{"topic": "nlip_peers"})
		}
		json.NewEncoder(w).Encode(map[string]any{"success": true})

	default:
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
	}
}
