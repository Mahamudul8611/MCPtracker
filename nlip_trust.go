package main

// Trust for other devices' self-signed certificates (v4.5.3). Certificate
// checks are never skipped: a certificate the system can't verify is refused
// until the operator has compared its SHA-256 fingerprint with the one shown
// on the other device. After that, only that exact certificate is accepted
// for that host and port. No request (and so no token) is sent before then.

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const tlsPinPrefix = "nlip_tls_pin:"

// certPinError says which certificate a pinned server presented instead.
type certPinError struct{ Presented string }

func (e *certPinError) Error() string {
	return "server certificate does not match the pinned fingerprint"
}

// tlsPinHost is the "host:port" a pin belongs to, or "" if rawURL isn't https.
func tlsPinHost(rawURL string) string {
	u, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || u.Scheme != "https" || u.Hostname() == "" {
		return ""
	}
	return net.JoinHostPort(strings.ToLower(u.Hostname()), firstNonEmpty(u.Port(), "443"))
}

// tlsPin returns the fingerprint the operator trusted for rawURL's host, or "".
// A database error is reported, so a pin is never silently ignored.
func (a *App) tlsPin(rawURL string) (string, error) {
	host := tlsPinHost(rawURL)
	if host == "" {
		return "", nil
	}
	row, err := a.store.QueryOne("SELECT value FROM server_settings WHERE key = ?", tlsPinPrefix+host)
	if errors.Is(err, ErrNotFound) || (err == nil && row == nil) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("read the trusted certificate for %s: %w", host, err)
	}
	fp, _ := row["value"].(string)
	return fp, nil
}

// nlipHTTPClient trusts this server's own certificate for calls to itself, the
// certificate the operator confirmed for other devices, and otherwise the
// system roots.
func (a *App) nlipHTTPClient(target string, timeout time.Duration) (*http.Client, error) {
	c := &http.Client{Timeout: timeout}
	fp := ""
	if a.cfg.TLSEnabled && tlsPinHost(target) == tlsPinHost(a.selfNLIPURL()) {
		fp = a.cfg.TLSFingerprint
	} else {
		var err error
		if fp, err = a.tlsPin(target); err != nil {
			return nil, err
		}
	}
	if fp == "" {
		return c, nil
	}
	tc, err := clientTLSConfig(fp, "")
	if err != nil {
		return nil, err
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.TLSClientConfig = tc
	tr.DisableKeepAlives = true // the client is used for one request
	c.Transport = tr
	return c, nil
}

// untrustedCert reports the fingerprint behind a failed certificate check.
// changed is true when a certificate was pinned and a different one came back.
func untrustedCert(err error) (fingerprint string, changed, ok bool) {
	var pin *certPinError
	if errors.As(err, &pin) && pin.Presented != "" {
		return pin.Presented, true, true
	}
	var cv *tls.CertificateVerificationError
	if errors.As(err, &cv) && len(cv.UnverifiedCertificates) > 0 {
		return certFingerprint(cv.UnverifiedCertificates[0].Raw), false, true
	}
	return "", false, false
}

// writeUntrustedCert answers a failed outbound call whose cause was the other
// device's certificate, so the dashboard can ask the operator. It returns
// false when err has another cause.
func writeUntrustedCert(w http.ResponseWriter, targetURL string, err error) bool {
	fp, changed, ok := untrustedCert(err)
	if !ok {
		return false
	}
	msg := "The certificate of " + tlsPinHost(targetURL) + " is not trusted yet. Compare its fingerprint with the one on that device, then trust it."
	if changed {
		msg = "The certificate of " + tlsPinHost(targetURL) + " is not the one you trusted before."
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusBadGateway)
	json.NewEncoder(w).Encode(map[string]any{
		"success": false, "http_status": 502, "code": "tls_untrusted", "error": msg,
		"url": targetURL, "host": tlsPinHost(targetURL), "fingerprint": fp, "changed": changed,
	})
	return true
}

// handleNLIPTrust serves POST /api/nlip/trust: the operator confirmed the
// fingerprint of another device's certificate.
func (a *App) handleNLIPTrust(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	fail := func(code int, msg string) {
		w.WriteHeader(code)
		json.NewEncoder(w).Encode(map[string]any{"error": msg})
	}
	var req struct {
		URL         string `json:"url"`
		Fingerprint string `json:"fingerprint"`
	}
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		fail(http.StatusBadRequest, "Invalid JSON")
		return
	}
	host := tlsPinHost(req.URL)
	if host == "" {
		fail(http.StatusBadRequest, "url must be an https:// address")
		return
	}
	fp, err := normalizeFingerprint(req.Fingerprint)
	if err != nil {
		fail(http.StatusBadRequest, err.Error())
		return
	}
	if _, err := a.store.Exec("INSERT INTO server_settings (key, value) VALUES (?, ?) ON CONFLICT(key) DO UPDATE SET value = excluded.value", tlsPinPrefix+host, fp); err != nil {
		fail(http.StatusInternalServerError, "Could not save the trusted certificate: "+err.Error())
		return
	}
	a.store.Log("SECURITY", fmt.Sprintf("Trusted the certificate of %s (SHA-256 %s)", host, fp))
	a.hub.Publish("change", map[string]any{"topic": "nlip_peers"})
	json.NewEncoder(w).Encode(map[string]any{"success": true, "host": host, "fingerprint": fp})
}

// forgetTLSPin drops the trusted certificate of a removed agent's host.
func (a *App) forgetTLSPin(rawURL string) {
	if host := tlsPinHost(rawURL); host != "" {
		_, _ = a.store.Exec("DELETE FROM server_settings WHERE key = ?", tlsPinPrefix+host)
	}
}
