package main

import (
	"bufio"
	"bytes"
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
	"os"
	"strings"
	"sync"
	"time"
)

// AuditEntry implements a tamper-evident SHA-256 hash chain for ECMA-434 / ISO/IEC 26641 accountability.
type AuditEntry struct {
	Index             int    `json:"index"`
	Timestamp         string `json:"timestamp"`
	Binding           string `json:"binding"`
	CorrelationToken  string `json:"correlation_token"`
	Format            string `json:"format"`
	SignatureVerified bool   `json:"signature_verified"`
	Decision          string `json:"decision"`
	PayloadSHA256     string `json:"payload_sha256"`
	PrevHash          string `json:"prev_hash"`
	EntryHash         string `json:"entry_hash"`
}

var (
	auditMu         sync.RWMutex
	auditChain      []AuditEntry
	auditAnchorHash = "0000000000000000000000000000000000000000000000000000000000000000"
	auditNextIndex  = 1
)

func ecma434SigningKey() []byte {
	tok := strings.TrimSpace(os.Getenv("MCPTRACKER_TOKEN"))
	if tok != "" {
		return []byte(tok)
	}
	return []byte("mcptracker-ecma434-iso26641-default-profile-key")
}

func computeECMA434Signature(format, subformat, content, token string) string {
	mac := hmac.New(sha256.New, ecma434SigningKey())
	mac.Write([]byte(format + "|" + subformat + "|" + content + "|" + token))
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyECMA434Signature(format, subformat, content, token, providedSig string) bool {
	if providedSig == "" {
		return true
	}
	expected := computeECMA434Signature(format, subformat, content, token)
	return hmac.Equal([]byte(strings.ToLower(strings.TrimSpace(providedSig))), []byte(expected))
}

func computeEntryHash(e AuditEntry) string {
	raw := fmt.Sprintf("%d|%s|%s|%s|%s|%t|%s|%s|%s",
		e.Index, e.Timestamp, e.Binding, e.CorrelationToken,
		e.Format, e.SignatureVerified, e.Decision, e.PayloadSHA256, e.PrevHash)
	sum := sha256.Sum256([]byte(raw))
	return hex.EncodeToString(sum[:])
}

func appendNLIPAudit(binding, token, format string, sigOK bool, decision string, payload []byte) AuditEntry {
	auditMu.Lock()
	defer auditMu.Unlock()

	prev := auditAnchorHash
	if len(auditChain) > 0 {
		prev = auditChain[len(auditChain)-1].EntryHash
	}
	pSum := sha256.Sum256(payload)
	entry := AuditEntry{
		Index:             auditNextIndex,
		Timestamp:         time.Now().UTC().Format(time.RFC3339Nano),
		Binding:           binding,
		CorrelationToken:  token,
		Format:            format,
		SignatureVerified: sigOK,
		Decision:          decision,
		PayloadSHA256:     hex.EncodeToString(pSum[:]),
		PrevHash:          prev,
	}
	entry.EntryHash = computeEntryHash(entry)
	auditNextIndex++

	if len(auditChain) >= 1000 {
		auditAnchorHash = auditChain[0].EntryHash
		auditChain = append(auditChain[1:], entry)
	} else {
		auditChain = append(auditChain, entry)
	}
	return entry
}

func verifyNLIPAuditChain() (bool, int, string) {
	auditMu.RLock()
	defer auditMu.RUnlock()

	prev := auditAnchorHash
	for _, e := range auditChain {
		if e.PrevHash != prev {
			return false, e.Index, e.EntryHash
		}
		if computeEntryHash(e) != e.EntryHash {
			return false, e.Index, e.EntryHash
		}
		prev = e.EntryHash
	}
	return true, len(auditChain), prev
}

// GET /api/nlip/audit
func handleNLIPAuditList(w http.ResponseWriter, r *http.Request) {
	valid, count, head := verifyNLIPAuditChain()
	auditMu.RLock()
	entries := make([]AuditEntry, len(auditChain))
	copy(entries, auditChain)
	auditMu.RUnlock()

	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"standard":    "ECMA-434 / ISO/IEC 26641",
		"chain_valid": valid,
		"count":       count,
		"head_hash":   head,
		"entries":     entries,
	})
}

// GET /api/nlip/audit/verify
func handleNLIPAuditVerify(w http.ResponseWriter, r *http.Request) {
	valid, count, head := verifyNLIPAuditChain()
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"standard":         "ECMA-434 / ISO/IEC 26641",
		"valid":            valid,
		"verified_entries": count,
		"head_hash":        head,
	})
}

// RFC 6455 WebSocket helpers for ECMA-432 / ISO/IEC 26639 WebSocket Binding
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

// GET /nlip/ws — ECMA-432 / ISO/IEC 26639 WebSocket Binding
func handleNLIPWebSocket(w http.ResponseWriter, r *http.Request) {
	if !strings.EqualFold(r.Header.Get("Upgrade"), "websocket") {
		http.Error(w, "Upgrade: websocket required (ECMA-432 / ISO/IEC 26639)", http.StatusUpgradeRequired)
		return
	}
	wsKey := r.Header.Get("Sec-WebSocket-Key")
	if wsKey == "" {
		http.Error(w, "Missing Sec-WebSocket-Key", http.StatusBadRequest)
		return
	}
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

	httpClient := &http.Client{Timeout: 50 * time.Second}

	for {
		opcode, payload, err := readWSFrame(bufrw.Reader)
		if err != nil {
			return
		}
		if opcode == 0x8 {
			_ = writeWSFrame(conn, bufrw.Writer, 0x8, nil)
			return
		}
		if opcode == 0x9 {
			_ = writeWSFrame(conn, bufrw.Writer, 0xA, payload)
			continue
		}
		if opcode != 0x1 && opcode != 0x2 {
			continue
		}

		var env struct {
			MessageType string `json:"messagetype"`
			Format      string `json:"format"`
			Subformat   string `json:"subformat"`
			Content     string `json:"content"`
			Control     bool   `json:"control"`
			Signature   string `json:"signature"`
			Submessages []struct {
				Format    string `json:"format"`
				Subformat string `json:"subformat"`
				Content   string `json:"content"`
			} `json:"submessages"`
		}

		if err := json.Unmarshal(payload, &env); err != nil {
			appendNLIPAudit("ECMA-432/ISO-26639-WebSocket", "", "invalid", false, "schema_rejected", payload)
			errOut, _ := json.Marshal(map[string]any{"error": "invalid_ecma430_json"})
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, errOut)
			continue
		}

		corrToken := ""
		for _, sm := range env.Submessages {
			if sm.Format == "token" {
				corrToken = sm.Content
				break
			}
		}

		if !verifyECMA434Signature(env.Format, env.Subformat, env.Content, corrToken, env.Signature) {
			entry := appendNLIPAudit("ECMA-432/ISO-26639-WebSocket", corrToken, env.Format, false, "ecma434_signature_rejected", payload)
			errOut, _ := json.Marshal(map[string]any{
				"error":      "ecma434_signature_invalid",
				"audit_hash": entry.EntryHash,
			})
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, errOut)
			continue
		}

		// Handle ECMA-432 control discovery handshake directly over WebSocket
		if env.Control || strings.EqualFold(env.Format, "control") {
			replyContent := "MCPTRACKER v4.2 WebSocket Binding Ready (ECMA-432 / ISO/IEC 26639)"
			sig := computeECMA434Signature("structured", "json", replyContent, corrToken)
			entry := appendNLIPAudit("ECMA-432/ISO-26639-WebSocket", corrToken, "control", true, "ws_handshake_ok", payload)
			sub := []map[string]string{}
			if corrToken != "" {
				sub = append(sub, map[string]string{"format": "token", "subformat": "session", "content": corrToken})
			}
			out, _ := json.Marshal(map[string]any{
				"messagetype":      "Response",
				"format":           "structured",
				"subformat":        "json",
				"content":          replyContent,
				"bindings":         []string{"ECMA-431/ISO-26638-HTTP", "ECMA-432/ISO-26639-WebSocket"},
				"security_profile": "ECMA-434/ISO-26641-HMAC-SHA256",
				"signature":        sig,
				"audit_hash":       entry.EntryHash,
				"submessages":      sub,
			})
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, out)
			continue
		}

		// Delegate standard NLIP messages through HTTP /nlip so SafeOSE Consent Gate applies identically
		req, _ := http.NewRequest("POST", "http://127.0.0.1:3000/nlip", bytes.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		if tok := strings.TrimSpace(os.Getenv("MCPTRACKER_TOKEN")); tok != "" {
			req.Header.Set("Authorization", "Bearer "+tok)
		}
		httpResp, err := httpClient.Do(req)
		if err != nil {
			errOut, _ := json.Marshal(map[string]any{"error": err.Error()})
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, errOut)
			continue
		}
		respBytes, _ := io.ReadAll(httpResp.Body)
		httpResp.Body.Close()

		decision := "allowed"
		if httpResp.StatusCode == http.StatusForbidden {
			decision = "consent_denied"
		} else if httpResp.StatusCode >= 400 {
			decision = "rejected"
		}
		entry := appendNLIPAudit("ECMA-432/ISO-26639-WebSocket", corrToken, env.Format, true, decision, payload)

		var respMap map[string]any
		if json.Unmarshal(respBytes, &respMap) == nil {
			respMap["binding"] = "ECMA-432/ISO-26639-WebSocket"
			respMap["security_profile"] = "ECMA-434/ISO-26641-HMAC-SHA256"
			respMap["signature"] = computeECMA434Signature("text", "english", fmt.Sprintf("%v", respMap["content"]), corrToken)
			respMap["audit_hash"] = entry.EntryHash
			signedBytes, _ := json.Marshal(respMap)
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, signedBytes)
		} else {
			_ = writeWSFrame(conn, bufrw.Writer, 0x1, respBytes)
		}
	}
}
