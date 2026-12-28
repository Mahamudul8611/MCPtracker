package main

// What must survive a restart on the NLIP page: the approval setting, the
// saved agents and the sessions. Memory holds the working copy; every change is
// written to the database at once.

import (
	"encoding/json"
	"fmt"
	"log"
	"strings"
)

const (
	consentModeKey = "nlip_consent_mode"

	nlipKeepSessions = 200       // older sessions are dropped from the database
	nlipKeepContent  = 256 << 10 // a longer text or attachment in a session is not kept after a restart
)

// savedConsentMode is the choice made on the dashboard. Configured is what
// NLIP_CONSENT_MODE said at that time: if the owner changes the setting file
// later, that newer decision wins.
type savedConsentMode struct {
	Mode       string `json:"mode"`
	Configured string `json:"configured"`
}

// loadNLIPState fills memory from the database at start-up.
func (a *App) loadNLIPState(configured string) {
	mode := configured
	if raw, err := a.store.Setting(consentModeKey); err != nil {
		// Never fall back to something less strict without the owner knowing.
		mode = "strict_all"
		log.Printf("[mcptracker] WARNING: the saved approval setting could not be read (%v); asking for every request", err)
	} else if raw != "" {
		var saved savedConsentMode
		if json.Unmarshal([]byte(raw), &saved) == nil && validConsentModes[saved.Mode] && saved.Configured == configured {
			mode = saved.Mode
		} else if _, err := a.store.Exec("DELETE FROM server_settings WHERE key = ?", consentModeKey); err == nil {
			log.Printf("[mcptracker] NLIP_CONSENT_MODE was changed, so it replaces the approval setting chosen on the dashboard (now: %s)", mode)
		}
	}
	nlipConsentMu.Lock()
	nlipConsentMode = mode
	nlipConsentMu.Unlock()

	self := selfPeer()
	self.URL = a.selfNLIPURL() // v4.2 had http://127.0.0.1:3000 written in (G7)
	peers := []NLIPAgentPeer{self}
	rows, err := a.store.Query("SELECT data, token FROM nlip_peers ORDER BY rowid")
	if err != nil {
		log.Printf("[mcptracker] WARNING: saved agents could not be read: %v", err)
	}
	for _, row := range rows {
		var p NLIPAgentPeer
		if err := json.Unmarshal([]byte(toString(row["data"])), &p); err != nil || p.ID == "" || p.ID == "self" {
			continue
		}
		p.Builtin = false
		if p.LastStatus == "online" {
			p.LastStatus = "saved" // not checked yet since the restart
		}
		if p.bearerToken, err = openSecret(toString(row["token"])); err != nil {
			log.Printf("[mcptracker] WARNING: the token of saved agent %q can't be read by this user account; enter it again: %v", p.Name, err)
		}
		p.HasToken = p.bearerToken != ""
		peers = append(peers, p)
	}
	nlipPeersMu.Lock()
	nlipPeers = peers
	nlipPeersMu.Unlock()

	sessions := map[string]*NLIPSession{}
	if rows, err = a.store.Query("SELECT data FROM nlip_sessions"); err != nil {
		log.Printf("[mcptracker] WARNING: saved sessions could not be read: %v", err)
	}
	for _, row := range rows {
		var s NLIPSession
		if json.Unmarshal([]byte(toString(row["data"])), &s) == nil && s.ID != "" {
			sessions[s.ID] = &s
		}
	}
	if rows, err = a.store.Query("SELECT session_id, data FROM nlip_session_turns ORDER BY session_id, turn_number"); err != nil {
		log.Printf("[mcptracker] WARNING: saved sessions could not be read: %v", err)
	}
	for _, row := range rows {
		var t NLIPSessionTurn
		if s := sessions[toString(row["session_id"])]; s != nil && json.Unmarshal([]byte(toString(row["data"])), &t) == nil {
			s.Turns = append(s.Turns, t)
			s.TurnCount = len(s.Turns)
		}
	}
	nlipSessionsMu.Lock()
	nlipSessions = sessions
	nlipSessionsMu.Unlock()
}

// setConsentMode changes the approval setting. It is saved first, so the
// dashboard never shows a setting that would be gone after a restart.
func (a *App) setConsentMode(mode string) error {
	configured := a.cfg.NLIPConsentMode
	if !validConsentModes[configured] {
		configured = "approve_host_actions"
	}
	b, _ := json.Marshal(savedConsentMode{Mode: mode, Configured: configured})
	if err := a.store.SetSetting(consentModeKey, string(b)); err != nil {
		return err
	}
	nlipConsentMu.Lock()
	nlipConsentMode = mode
	nlipConsentMu.Unlock()
	return nil
}

// savePeer writes one saved agent. The built-in entry is never stored.
func (a *App) savePeer(p NLIPAgentPeer) {
	if p.Builtin {
		return
	}
	token, err := sealSecret(p.bearerToken)
	if err != nil {
		log.Printf("[mcptracker] WARNING: the token of saved agent %q can't be stored; enter it again after a restart: %v", p.Name, err)
	}
	b, _ := json.Marshal(p) // bearerToken is unexported, so it is not in here
	if _, err := a.store.Exec("INSERT INTO nlip_peers (id, data, token) VALUES (?, ?, ?) ON CONFLICT(id) DO UPDATE SET data = excluded.data, token = excluded.token",
		p.ID, string(b), token); err != nil {
		log.Printf("[mcptracker] WARNING: saved agent %q could not be stored: %v", p.Name, err)
	}
}

func (a *App) deletePeer(id string) error {
	_, err := a.store.Exec("DELETE FROM nlip_peers WHERE id = ?", id)
	return err
}

// saveSessionTurn writes a session's details and its newest turn.
func (a *App) saveSessionTurn(s NLIPSession, t NLIPSessionTurn) {
	s.Turns = nil
	head, _ := json.Marshal(s)
	turn, _ := json.Marshal(turnForStorage(t))
	_, err := a.store.Exec("INSERT INTO nlip_sessions (id, data, updated_at) VALUES (?, ?, ?) ON CONFLICT(id) DO UPDATE SET data = excluded.data, updated_at = excluded.updated_at",
		s.ID, string(head), nowISO())
	if err == nil {
		_, err = a.store.Exec("INSERT OR REPLACE INTO nlip_session_turns (session_id, turn_number, data) VALUES (?, ?, ?)", s.ID, t.TurnNumber, string(turn))
	}
	if err == nil {
		_, err = a.store.Exec("DELETE FROM nlip_sessions WHERE id NOT IN (SELECT id FROM nlip_sessions ORDER BY updated_at DESC, rowid DESC LIMIT ?)", nlipKeepSessions)
	}
	if err != nil {
		log.Printf("[mcptracker] WARNING: NLIP session %s could not be stored: %v", s.ID, err)
	}
}

func (a *App) deleteSessions(id string) error {
	if id == "" {
		_, err := a.store.Exec("DELETE FROM nlip_sessions")
		return err
	}
	_, err := a.store.Exec("DELETE FROM nlip_sessions WHERE id = ?", id)
	return err
}

// turnForStorage leaves out very large content, such as attachments, so an SD
// card does not fill up. The page shows it in full until the next restart.
func turnForStorage(t NLIPSessionTurn) NLIPSessionTurn {
	short := func(s string) string {
		if len(s) <= nlipKeepContent {
			return s
		}
		return clip(strings.ToValidUTF8(s[:1000], ""), 1000) + fmt.Sprintf("… [%d KB in total, not kept after a restart]", len(s)>>10)
	}
	content := func(v any) any {
		if s := valueString(v); len(s) > nlipKeepContent {
			return short(s)
		}
		return v
	}
	message := func(m NLIPMessage) NLIPMessage {
		m.Content = content(m.Content)
		subs := make([]NLIPSubmessage, len(m.Submessages))
		for i, sm := range m.Submessages {
			sm.Content = content(sm.Content)
			subs[i] = sm
		}
		m.Submessages = subs
		return m
	}
	t.RequestSummary, t.ResponseSummary = short(t.RequestSummary), short(t.ResponseSummary)
	t.SentEnvelope, t.ReceivedMessage = message(t.SentEnvelope), message(t.ReceivedMessage)
	return t
}
