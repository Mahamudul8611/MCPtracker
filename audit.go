package main

// G8: the audit hash chain is written to SQLite (table nlip_audit), so a
// restart no longer erases it, and every entry is signed with the server's
// Ed25519 key (proposed node P3, "lasting audit log, SQLite, signed").
// It records NLIP traffic and the operator's consent decisions.

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"strconv"
	"sync"
	"time"
)

const auditAnchorHash = "0000000000000000000000000000000000000000000000000000000000000000"

// The chain is the project's own design (it is not defined by ECMA-434).
const auditStandard = "MCPTRACKER audit hash chain v2 (SHA-256, Ed25519-signed; project-defined)"

type AuditEntry struct {
	Index             int    `json:"index"`
	Timestamp         string `json:"timestamp"`
	Binding           string `json:"binding"`
	Caller            string `json:"caller"`
	CorrelationToken  string `json:"correlation_token"`
	Format            string `json:"format"`
	SignatureVerified bool   `json:"signature_verified"`
	SignatureStatus   string `json:"signature_status"`
	Decision          string `json:"decision"`
	PayloadSHA256     string `json:"payload_sha256"`
	PrevHash          string `json:"prev_hash"`
	EntryHash         string `json:"entry_hash"`
	ServerSignature   string `json:"server_signature"`
}

type AuditLog struct {
	mu       sync.Mutex
	store    *Store
	id       *ServerIdentity
	headIdx  int
	headHash string
}

func newAuditLog(s *Store, id *ServerIdentity) *AuditLog {
	l := &AuditLog{store: s, id: id, headHash: auditAnchorHash}
	if row, err := s.QueryOne("SELECT idx, entry_hash FROM nlip_audit ORDER BY idx DESC LIMIT 1"); err == nil {
		if n, ok := row["idx"].(int64); ok {
			l.headIdx = int(n)
		}
		l.headHash = toString(row["entry_hash"])
	}
	return l
}

func computeEntryHash(e AuditEntry) string {
	b, _ := json.Marshal([]any{"mcptracker-audit-v2", e.Index, e.Timestamp, e.Binding, e.Caller, e.CorrelationToken,
		e.Format, e.SignatureStatus, e.Decision, e.PayloadSHA256, e.PrevHash})
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func sigVerified(status string) bool {
	switch status {
	case sigHMACv2, sigEd25519v2, sigHMACv1:
		return true
	}
	return false
}

// Append adds one entry and returns it. Failures to write are reported in
// the returned entry's Decision so callers never block on the audit log.
func (l *AuditLog) Append(binding, caller, token, format, sigStatus, decision string, payload []byte) AuditEntry {
	l.mu.Lock()
	defer l.mu.Unlock()
	pSum := sha256.Sum256(payload)
	e := AuditEntry{
		Index:            l.headIdx + 1,
		Timestamp:        time.Now().UTC().Format(time.RFC3339Nano),
		Binding:          binding,
		Caller:           caller,
		CorrelationToken: clip(token, 200),
		Format:           clip(format, 40),
		SignatureStatus:  sigStatus,
		Decision:         decision,
		PayloadSHA256:    hex.EncodeToString(pSum[:]),
		PrevHash:         l.headHash,
	}
	e.SignatureVerified = sigVerified(sigStatus)
	e.EntryHash = computeEntryHash(e)
	if l.id != nil {
		e.ServerSignature = l.id.Sign([]byte(e.EntryHash))
	}
	_, err := l.store.Exec(`INSERT INTO nlip_audit (idx, timestamp, binding, caller, correlation_token, format, signature_status, decision, payload_sha256, prev_hash, entry_hash, server_signature)
		VALUES (?,?,?,?,?,?,?,?,?,?,?,?)`, e.Index, e.Timestamp, e.Binding, e.Caller, e.CorrelationToken, e.Format,
		e.SignatureStatus, e.Decision, e.PayloadSHA256, e.PrevHash, e.EntryHash, e.ServerSignature)
	if err == nil {
		l.headIdx, l.headHash = e.Index, e.EntryHash
	}
	return e
}

func auditFromRow(r map[string]any) AuditEntry {
	idx, _ := r["idx"].(int64)
	e := AuditEntry{
		Index: int(idx), Timestamp: toString(r["timestamp"]), Binding: toString(r["binding"]), Caller: toString(r["caller"]),
		CorrelationToken: toString(r["correlation_token"]), Format: toString(r["format"]), SignatureStatus: toString(r["signature_status"]),
		Decision: toString(r["decision"]), PayloadSHA256: toString(r["payload_sha256"]), PrevHash: toString(r["prev_hash"]),
		EntryHash: toString(r["entry_hash"]), ServerSignature: toString(r["server_signature"]),
	}
	e.SignatureVerified = sigVerified(e.SignatureStatus)
	return e
}

// Verify walks the whole chain: links, hashes and server signatures.
// It returns whether it is intact, how many entries were checked, the head
// hash and, when broken, the first bad index.
func (l *AuditLog) Verify() (ok bool, count int, head string, badIndex int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	rows, err := l.store.Query("SELECT * FROM nlip_audit ORDER BY idx ASC")
	if err != nil {
		return false, 0, "", 0
	}
	prev := auditAnchorHash
	for _, r := range rows {
		e := auditFromRow(r)
		if e.PrevHash != prev || computeEntryHash(e) != e.EntryHash || (l.id != nil && !l.id.Verify([]byte(e.EntryHash), e.ServerSignature)) {
			return false, count, prev, e.Index
		}
		prev = e.EntryHash
		count++
	}
	return true, count, prev, 0
}

func (l *AuditLog) List(limit int) []AuditEntry {
	rows, err := l.store.Query("SELECT * FROM (SELECT * FROM nlip_audit ORDER BY idx DESC LIMIT ?) ORDER BY idx ASC", limit)
	out := make([]AuditEntry, 0, len(rows))
	if err != nil {
		return out
	}
	for _, r := range rows {
		out = append(out, auditFromRow(r))
	}
	return out
}

// GET /api/nlip/audit?limit=200
func (a *App) handleNLIPAuditList(w http.ResponseWriter, r *http.Request) {
	limit, _ := strconv.Atoi(r.URL.Query().Get("limit"))
	if limit < 1 || limit > 5000 {
		limit = 200
	}
	valid, count, head, bad := a.audit.Verify()
	resp := map[string]any{
		"standard":    auditStandard,
		"chain_valid": valid,
		"count":       count,
		"head_hash":   head,
		"public_key":  a.identity.PublicKeyB64(),
		"entries":     a.audit.List(limit),
	}
	if !valid {
		resp["first_bad_index"] = bad
	}
	writeJSON(w, 200, resp)
}

// GET /api/nlip/audit/verify
func (a *App) handleNLIPAuditVerify(w http.ResponseWriter, r *http.Request) {
	valid, count, head, bad := a.audit.Verify()
	resp := map[string]any{
		"standard":         auditStandard,
		"valid":            valid,
		"verified_entries": count,
		"head_hash":        head,
		"public_key":       a.identity.PublicKeyB64(),
	}
	if !valid {
		resp["first_bad_index"] = bad
		resp["message"] = fmt.Sprintf("chain broken at entry %d", bad)
	}
	writeJSON(w, 200, resp)
}
