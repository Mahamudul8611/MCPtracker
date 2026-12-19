package main

// NLIP over WebSocket (ECMA-432 binding) and the project's message signing.
//
// G4  the upgrade passes the same token and origin checks as every other
//     protected route (the middleware runs before this handler).
// G5  there is no fixed fallback key any more: with no NLIP_SIGNING_KEY and
//     no MCPTRACKER_TOKEN, HMAC signing is switched off and signed frames are
//     refused instead of being "verified" with a key anyone can read.
// G6  v2 signatures cover a nonce and a timestamp; replays and stale frames
//     are refused. Agents that register an Ed25519 public key sign with it,
//     which, unlike a shared HMAC key, identifies the sender. The server signs
//     its replies with its own Ed25519 key (published in the capabilities).
// G7  frames are processed in-process with the caller's own identity; nothing
//     is re-sent to :3000 with the server's token.
//
// Note: ECMA-434 does not define message signatures. The scheme below is
// MCPTRACKER's own and is labelled as such.

import (
	"bufio"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const (
	sigUnsigned  = "unsigned"
	sigHMACv2    = "hmac-sha256-v2"
	sigEd25519v2 = "ed25519-v2"
	sigHMACv1    = "hmac-sha256-v1-legacy"

	signatureScheme = "MCPTRACKER-NLIP-SIG-v2: HMAC-SHA256 or Ed25519 over the JSON array " +
		`["mcptracker-nlip-sig-v2",format,subformat,content,correlation_token,nonce,timestamp] (project-defined; not part of ECMA-434)`

	sigMaxSkew   = 5 * time.Minute
	wsBinding    = "ECMA-432/ISO-26639-WebSocket"
	wsIdleWindow = 10 * time.Minute
)

func canonicalSigV2(format, subformat, content, token, nonce, ts string) []byte {
	b, _ := json.Marshal([]string{"mcptracker-nlip-sig-v2", format, subformat, content, token, nonce, ts})
	return b
}

// hmacKey returns the HMAC key, or nil when signing is off (G5).
func (a *App) hmacKey() []byte {
	if a.cfg.NLIPSigningKey != "" {
		return []byte(a.cfg.NLIPSigningKey)
	}
	if a.cfg.Token != "" {
		return []byte(a.cfg.Token)
	}
	return nil
}

func hmacHex(key, msg []byte) string {
	m := hmac.New(sha256.New, key)
	m.Write(msg)
	return hex.EncodeToString(m.Sum(nil))
}

// legacySigV1 is the v4.2 format, kept only for NLIP_ALLOW_LEGACY_SIGNATURES=1.
func legacySigV1(key []byte, format, subformat, content, token string) string {
	return hmacHex(key, []byte(format+"|"+subformat+"|"+content+"|"+token))
}

// ---------- replay protection ----------

type replayCache struct {
	mu   sync.Mutex
	seen map[string]time.Time
}

func newReplayCache() *replayCache { return &replayCache{seen: map[string]time.Time{}} }

// firstUse records key and reports whether it was new.
func (c *replayCache) firstUse(key string) bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now()
	if len(c.seen) > 50000 {
		for k, t := range c.seen {
			if now.Sub(t) > 2*sigMaxSkew {
				delete(c.seen, k)
			}
		}
	}
	if t, ok := c.seen[key]; ok && now.Sub(t) <= 2*sigMaxSkew {
		return false
	}
	c.seen[key] = now
	return true
}

type wsEnvelope struct {
	MessageType  string           `json:"messagetype"`
	Format       string           `json:"format"`
	Subformat    string           `json:"subformat"`
	Content      json.RawMessage  `json:"content"`
	Label        string           `json:"label"`
	Control      bool             `json:"control"`
	Signature    string           `json:"signature"`
	SignatureAlg string           `json:"signature_alg"`
	Nonce        string           `json:"nonce"`
	Timestamp    string           `json:"timestamp"`
	Submessages  []NLIPSubmessage `json:"submessages"`
}

// contentString is the text that a signature covers: a JSON string's value,
// or the compact JSON of any other content.
func contentString(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var v any
	if json.Unmarshal(raw, &v) == nil {
		b, _ := json.Marshal(v)
		return string(b)
	}
	return string(raw)
}

func valueString(v any) string {
	if s, ok := v.(string); ok {
		return s
	}
	b, _ := json.Marshal(v)
	return string(b)
}

// verifyInboundSignature returns the signature status, or an error code that
// the frame must be refused with.
func (a *App) verifyInboundSignature(env wsEnvelope, caller *Caller, corrToken string) (string, string) {
	content := contentString(env.Content)
	if strings.TrimSpace(env.Signature) == "" {
		if caller.PubKey != nil || a.cfg.NLIPRequireSignature {
			return "", "signature_required"
		}
		return sigUnsigned, ""
	}
	sig := strings.TrimSpace(env.Signature)
	alg := strings.ToLower(strings.TrimSpace(env.SignatureAlg))
	if caller.PubKey != nil && alg != "ed25519" {
		return "", "ed25519_signature_required" // this agent registered a key: shared-key HMAC is not enough
	}

	if env.Nonce == "" && env.Timestamp == "" && alg == "" {
		// v1 frames carry nothing that stops a replay (G6).
		key := a.hmacKey()
		if !a.cfg.NLIPAllowLegacySig {
			return "", "signature_replay_protection_required"
		}
		if key == nil {
			return "", "signing_disabled"
		}
		if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(legacySigV1(key, env.Format, env.Subformat, content, corrToken))) {
			return "", "signature_invalid"
		}
		return sigHMACv1, ""
	}

	if len(env.Nonce) < 8 || len(env.Nonce) > 128 {
		return "", "nonce_required"
	}
	ts, err := time.Parse(time.RFC3339Nano, env.Timestamp)
	if err != nil {
		return "", "timestamp_required"
	}
	if d := time.Since(ts); d > sigMaxSkew || d < -sigMaxSkew {
		return "", "timestamp_out_of_window"
	}
	msg := canonicalSigV2(env.Format, env.Subformat, content, corrToken, env.Nonce, env.Timestamp)
	status := ""
	switch alg {
	case "ed25519":
		if caller.PubKey == nil {
			return "", "no_public_key_registered"
		}
		raw, err := base64.StdEncoding.DecodeString(sig)
		if err != nil || !ed25519.Verify(caller.PubKey, msg, raw) {
			return "", "signature_invalid"
		}
		status = sigEd25519v2
	case "", "hmac-sha256":
		key := a.hmacKey()
		if key == nil {
			return "", "signing_disabled"
		}
		if !hmac.Equal([]byte(strings.ToLower(sig)), []byte(hmacHex(key, msg))) {
			return "", "signature_invalid"
		}
		status = sigHMACv2
	default:
		return "", "unsupported_signature_alg"
	}
	// Only a valid signature consumes its nonce, so forged frames cannot burn
	// nonces that belong to a real agent.
	if !a.replay.firstUse(caller.ID + "|" + env.Nonce) {
		return "", "replayed_message"
	}
	return status, ""
}

// signReply adds the server's signature fields to an outgoing message.
func (a *App) signReply(out map[string]any, format, subformat, content, token string) {
	nonce, _ := randomHex(12)
	ts := time.Now().UTC().Format(time.RFC3339Nano)
	msg := canonicalSigV2(format, subformat, content, token, nonce, ts)
	out["nonce"] = nonce
	out["timestamp"] = ts
	out["security_profile"] = "MCPTRACKER-NLIP-SIG-v2 (project-defined)"
	if key := a.hmacKey(); key != nil {
		out["signature"] = hmacHex(key, msg)
		out["signature_alg"] = "hmac-sha256"
	}
	if a.identity != nil {
		out["server_signature"] = a.identity.Sign(msg)
		out["server_signature_alg"] = "ed25519"
		out["server_public_key"] = a.identity.PublicKeyB64()
	}
}

// ---------- RFC 6455 helpers ----------

func computeWSAcceptKey(clientKey string) string {
	h := sha1.New()
	h.Write([]byte(strings.TrimSpace(clientKey) + "258EAFA5-E914-47DA-95CA-C5AB0DC85B11"))
	return base64.StdEncoding.EncodeToString(h.Sum(nil))
}

func readWSFrame(r *bufio.Reader) (byte, []byte, error) {
	var hdr [2]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, nil, err
	}
	opcode := hdr[0] & 0x0f
	masked := (hdr[1] & 0x80) != 0
	length := uint64(hdr[1] & 0x7f)

	switch length {
	case 126:
		var ext [2]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = uint64(binary.BigEndian.Uint16(ext[:]))
	case 127:
		var ext [8]byte
		if _, err := io.ReadFull(r, ext[:]); err != nil {
			return 0, nil, err
		}
		length = binary.BigEndian.Uint64(ext[:])
	}

	if length > (4 << 20) {
		return 0, nil, fmt.Errorf("frame exceeds 4MB limit")
	}

	var maskKey [4]byte
	if masked {
		if _, err := io.ReadFull(r, maskKey[:]); err != nil {
			return 0, nil, err
		}
	}

	payload := make([]byte, length)
	if length > 0 {
		if _, err := io.ReadFull(r, payload); err != nil {
			return 0, nil, err
		}
	}
	if masked {
		for i := range payload {
			payload[i] ^= maskKey[i%4]
		}
	}
	return opcode, payload, nil
}

func writeWSFrame(conn net.Conn, w *bufio.Writer, opcode byte, payload []byte) error {
	var hdr []byte
	hdr = append(hdr, 0x80|opcode)
	l := len(payload)
	switch {
	case l < 126:
		hdr = append(hdr, byte(l))
	case l <= 65535:
		hdr = append(hdr, 126, byte(l>>8), byte(l))
	default:
		var ext [8]byte
		binary.BigEndian.PutUint64(ext[:], uint64(l))
		hdr = append(hdr, 127)
		hdr = append(hdr, ext[:]...)
	}
	if _, err := w.Write(hdr); err != nil {
		return err
	}
	if l > 0 {
		if _, err := w.Write(payload); err != nil {
			return err
		}
	}
	return w.Flush()
}

func wsError(code, msg string, extra map[string]any) []byte {
	m := map[string]any{"error": code, "message": msg}
	for k, v := range extra {
		m[k] = v
	}
	b, _ := json.Marshal(m)
	return b
}

var wsErrorText = map[string]string{
	"signature_required":                   "this connection must sign every frame",
	"ed25519_signature_required":           "this agent registered an Ed25519 key: sign frames with signature_alg \"ed25519\"",
	"signature_replay_protection_required": "v1 signatures can be replayed: add nonce and timestamp (MCPTRACKER-NLIP-SIG-v2)",
	"signing_disabled":                     "HMAC signing is off on this server (no NLIP_SIGNING_KEY or MCPTRACKER_TOKEN); send unsigned frames or register an Ed25519 key",
	"signature_invalid":                    "signature does not match",
	"nonce_required":                       "nonce must be 8-128 characters",
	"timestamp_required":                   "timestamp must be RFC 3339",
	"timestamp_out_of_window":              "timestamp is more than 5 minutes away from the server clock",
	"no_public_key_registered":             "no Ed25519 public key is registered for this agent",
	"unsupported_signature_alg":            "signature_alg must be hmac-sha256 or ed25519",
	"replayed_message":                     "this nonce was already used",
}

// GET /nlip/ws — ECMA-432 WebSocket binding.
func (a *App) handleNLIPWebSocket(w http.ResponseWriter, r *http.Request) {
	if !isWebSocketUpgrade(r) {
		http.Error(w, "Upgrade: websocket required (ECMA-432 / ISO/IEC 26639)", http.StatusUpgradeRequired)
		return
	}
	wsKey := r.Header.Get("Sec-WebSocket-Key")
	if wsKey == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
	caller := callerFrom(r.Context()) // set by the middleware after the token and origin checks (G4, G14)
	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "WebSocket hijacking unsupported", http.StatusInternalServerError)
		return
	}
	conn, bufrw, err := hj.Hijack()
	if err != nil {
		return
	}
	defer conn.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	resp := "HTTP/1.1 101 Switching Protocols\r\n" +
		"Upgrade: websocket\r\n" +
		"Connection: Upgrade\r\n" +
		"Sec-WebSocket-Accept: " + computeWSAcceptKey(wsKey) + "\r\n\r\n"
	if _, err := bufrw.WriteString(resp); err != nil {
		return
	}
	if err := bufrw.Flush(); err != nil {
		return
	}
	remote, ua := r.RemoteAddr, r.Header.Get("User-Agent")

	for {
		_ = conn.SetReadDeadline(time.Now().Add(wsIdleWindow))
		opcode, payload, err := readWSFrame(bufrw.Reader)
		if err != nil {
			return
		}
		switch opcode {
		case 0x8:
			_ = writeWSFrame(conn, bufrw.Writer, 0x8, nil)
			return
		case 0x9:
			_ = writeWSFrame(conn, bufrw.Writer, 0xA, payload)
			continue
		case 0x1, 0x2:
		default:
			continue
		}
		if !a.limiter.allow(caller.ID + "|ws") {
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, wsError("rate_limited", "rate limit exceeded (RATE_LIMIT_PER_MINUTE)", nil))
			continue
		}

		var env wsEnvelope
		if err := json.Unmarshal(payload, &env); err != nil {
			a.audit.Append(wsBinding, caller.ID, "", "invalid", sigUnsigned, "schema_rejected", payload)
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, wsError("invalid_ecma430_json", err.Error(), nil))
			continue
		}
		corrToken := ""
		for _, sm := range env.Submessages {
			if strings.EqualFold(sm.Format, "token") {
				corrToken = valueString(sm.Content)
				break
			}
		}

		sigStatus, code := a.verifyInboundSignature(env, caller, corrToken)
		if code != "" {
			entry := a.audit.Append(wsBinding, caller.ID, corrToken, env.Format, "rejected:"+code, "signature_rejected", payload)
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, wsError(code, wsErrorText[code], map[string]any{"audit_hash": entry.EntryHash}))
			continue
		}

		if env.Control || strings.EqualFold(env.Format, "control") {
			replyContent := "MCPTRACKER v" + AppVersion + " WebSocket Binding Ready (ECMA-432 / ISO/IEC 26639)"
			entry := a.audit.Append(wsBinding, caller.ID, corrToken, "control", sigStatus, "ws_handshake_ok", payload)
			sub := []map[string]any{}
			if corrToken != "" {
				sub = append(sub, map[string]any{"format": "token", "subformat": "session", "content": corrToken})
			}
			out := map[string]any{
				"messagetype":      "Response",
				"format":           "structured",
				"subformat":        "json",
				"content":          replyContent,
				"bindings":         []string{"ECMA-431/ISO-26638-HTTP", wsBinding},
				"signature_scheme": signatureScheme,
				"caller":           caller.Name,
				"audit_hash":       entry.EntryHash,
				"submessages":      sub,
			}
			a.signReply(out, "structured", "json", replyContent, corrToken)
			b, _ := json.Marshal(out)
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, b)
			continue
		}

		var content any
		_ = json.Unmarshal(env.Content, &content)
		msg := NLIPMessage{MessageType: env.MessageType, Format: env.Format, Subformat: env.Subformat,
			Content: content, Label: env.Label, Submessages: env.Submessages}
		res := a.serveNLIP(ctx, nlipRequestInfo{caller: caller, remote: remote, userAgent: ua, binding: wsBinding, sigStatus: sigStatus, raw: payload}, msg)

		var out map[string]any
		rb, _ := json.Marshal(res.reply)
		_ = json.Unmarshal(rb, &out)
		out["binding"] = wsBinding
		out["http_status"] = res.status
		out["signature_scheme"] = signatureScheme
		out["audit_hash"] = res.auditHash
		a.signReply(out, res.reply.Format, res.reply.Subformat, valueString(res.reply.Content), corrToken)
		b, _ := json.Marshal(out)
		_ = writeWSFrame(conn, bufrw.Writer, 0x1, b)
	}
}
