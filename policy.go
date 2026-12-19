package main

// G9: what an NLIP request may do is decided by an explicit policy per action
// (and per agent), not by whether its wording happens to contain a keyword.
// G10/P5: replies to agents pass through an output filter.

import (
	"fmt"
	"net"
	"regexp"
	"sort"
	"strings"
)

const (
	verdictAllow   = "allow"
	verdictConsent = "consent"
	verdictDeny    = "deny"
)

var validVerdict = map[string]bool{verdictAllow: true, verdictConsent: true, verdictDeny: true}

// The actions an NLIP request can resolve to. "ai" sends the text to the
// model provider, so it is gated like the host actions by default (G10).
var validNLIPAction = map[string]bool{"telemetry": true, "containers": true, "pods": true, "vms": true, "ai": true}

var validConsentModes = map[string]bool{"approve_host_actions": true, "strict_all": true, "auto_approve": true}

// modeDefault is the verdict for an action under a consent mode.
func modeDefault(mode, action string) string {
	switch mode {
	case "auto_approve":
		return verdictAllow
	case "strict_all":
		return verdictConsent
	}
	// approve_host_actions (default): only the plain status read runs unasked.
	if action == "telemetry" {
		return verdictAllow
	}
	return verdictConsent
}

// nlipVerdict combines, most specific first: the agent's own policy, the
// NLIP_POLICY setting, then the consent mode. "deny" anywhere wins, and
// strict_all can only make a verdict stricter.
func (a *App) nlipVerdict(action string, caller *Caller) string {
	nlipConsentMu.RLock()
	mode := nlipConsentMode
	nlipConsentMu.RUnlock()

	v := modeDefault(mode, action)
	if p, ok := a.cfg.NLIPPolicy[action]; ok {
		v = p
	}
	if caller != nil {
		if p, ok := caller.Policy[action]; ok {
			v = p
		}
	}
	if a.cfg.NLIPPolicy[action] == verdictDeny || (caller != nil && caller.Policy[action] == verdictDeny) {
		return verdictDeny
	}
	if mode == "strict_all" && v == verdictAllow {
		v = verdictConsent
	}
	if mode == "auto_approve" && v == verdictConsent {
		v = verdictAllow
	}
	return v
}

var (
	reContainers = regexp.MustCompile(`\b(containers?|docker)\b`)
	rePods       = regexp.MustCompile(`\b(pods?|kubernetes|k8s|kubectl)\b`)
	reVMs        = regexp.MustCompile(`\b(vms?|virtual machines?|hypervisors?|infrastructure|virsh|virtualbox)\b`)
	reTelemetry  = regexp.MustCompile(`\b(telemetry|status|health|memory|disk|uptime|cpu)\b`)
)

// classifyNLIPAction is a fallback for free text with no explicit intent. It
// matches whole words only. Whatever it returns, the policy decides what
// happens, and unknown text resolves to "ai", which is gated by default.
func classifyNLIPAction(textInput string) string {
	lower := strings.ToLower(textInput)
	switch {
	case reContainers.MatchString(lower):
		return "containers"
	case rePods.MatchString(lower):
		return "pods"
	case reVMs.MatchString(lower):
		return "vms"
	case reTelemetry.MatchString(lower):
		return "telemetry"
	}
	return "ai"
}

// explicitIntent finds a structured intent: a submessage labelled "intent"
// whose content is {"action": "..."} or the action name itself. Returns "" if
// the message carries none.
func explicitIntent(msg NLIPMessage) (string, error) {
	for _, sm := range msg.Submessages {
		if !strings.EqualFold(strings.TrimSpace(sm.Label), "intent") {
			continue
		}
		var act string
		switch c := sm.Content.(type) {
		case string:
			act = c
		case map[string]any:
			act = fmt.Sprint(firstNonNil(c["action"], ""))
		}
		act = strings.ToLower(strings.TrimSpace(act))
		if !validNLIPAction[act] {
			keys := make([]string, 0, len(validNLIPAction))
			for k := range validNLIPAction {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			return "", fmt.Errorf("unknown intent action %q (allowed: %s)", act, strings.Join(keys, ", "))
		}
		return act, nil
	}
	return "", nil
}

// ---------- output filter (G10 / P5) ----------

var ipCandidate = regexp.MustCompile(`(?:\d{1,3}\.){3}\d{1,3}|[0-9A-Fa-f]{0,4}(?::[0-9A-Fa-f]{0,4}){2,7}`)

// redactor removes secrets and internal addresses from text that leaves the
// device towards another agent.
type redactor struct {
	secrets []string
	names   []string
}

func (a *App) newRedactor() *redactor {
	r := &redactor{}
	for _, s := range []string{a.cfg.Token, a.cfg.OpenAIKey, a.cfg.MetaAPIKey, a.cfg.NLIPSigningKey} {
		if len(strings.TrimSpace(s)) >= 6 {
			r.secrets = append(r.secrets, s)
		}
	}
	if a.store != nil {
		if rows, err := a.store.Query("SELECT ip_address FROM devices"); err == nil {
			for _, d := range rows {
				if ip := toString(d["ip_address"]); ip != "" && net.ParseIP(ip) == nil {
					r.names = append(r.names, ip) // fleet entries given as hostnames
				}
			}
		}
	}
	return r
}

func (r *redactor) text(s string) string {
	for _, sec := range r.secrets {
		s = strings.ReplaceAll(s, sec, "[redacted-secret]")
	}
	for _, n := range r.names {
		s = strings.ReplaceAll(s, n, "[redacted-host]")
	}
	return ipCandidate.ReplaceAllStringFunc(s, func(m string) string {
		ip := net.ParseIP(m)
		if ip == nil || ip.IsUnspecified() {
			return m
		}
		if ip.IsPrivate() || ip.IsLoopback() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() {
			return "[redacted-ip]"
		}
		return m
	})
}

func (r *redactor) any(v any) any {
	switch x := v.(type) {
	case string:
		return r.text(x)
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			out[k] = r.any(val)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = r.any(val)
		}
		return out
	case []map[string]any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = r.any(val)
		}
		return out
	}
	return v
}
