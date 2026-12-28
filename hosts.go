package main

// Which names this server answers to. A web page can point its own domain at
// 127.0.0.1 or at an address on your network (DNS rebinding). The browser then
// treats this server as part of that page, and Origin and Host agree with each
// other, so the origin check alone can't tell. The Host header still carries
// the page's own domain, so every request with a name that isn't this
// computer's is refused before anything else happens.

import (
	"net"
	"net/http"
	"os"
	"strings"
)

// localSuffixes are endings that home routers and mDNS give to a machine name.
// Nobody can register them on the internet.
var localSuffixes = []string{".local", ".lan", ".home", ".home.arpa", ".internal", ".localdomain"}

// hostOnly takes the name out of a Host header: no port, brackets or final dot.
func hostOnly(hostport string) string {
	h := strings.TrimSpace(hostport)
	if name, _, err := net.SplitHostPort(h); err == nil {
		h = name
	}
	h = strings.TrimSuffix(strings.TrimPrefix(h, "["), "]")
	return strings.ToLower(strings.TrimSuffix(h, "."))
}

// hostAllowed reports whether a request may use this Host header. Allowed are:
//   - localhost and loopback addresses, always;
//   - any IP address when the server listens on the network. A page's own
//     domain is never an IP address, so these can't be used for rebinding;
//   - this machine's name, NODE_NAME, HOST and the names in TLS_HOSTNAMES;
//   - the names in the owner's own TLS certificate.
func (a *App) hostAllowed(hostport string) bool {
	h := hostOnly(hostport)
	if h == "" {
		return false
	}
	if isLoopbackHost(h) {
		return true
	}
	names := append([]string{a.cfg.Host, a.cfg.NodeName}, a.cfg.TLSHostnames...)
	if ip := net.ParseIP(h); ip != nil {
		if !isLoopbackHost(a.cfg.Host) {
			return true
		}
		for _, n := range names {
			if ip.Equal(net.ParseIP(hostOnly(n))) {
				return true
			}
		}
		return false
	}
	for _, n := range names {
		if hostOnly(n) == h {
			return true
		}
	}
	for _, n := range []string{osHostname, a.cfg.NodeName} {
		if n = hostOnly(n); n == "" {
			continue
		}
		if h == n {
			return true
		}
		for _, s := range localSuffixes {
			if h == n+s {
				return true
			}
		}
	}
	return a.cfg.TLSLeaf != nil && a.cfg.TLSLeaf.VerifyHostname(h) == nil
}

var osHostname, _ = os.Hostname()

func writeHostRefused(w http.ResponseWriter, r *http.Request) {
	writeErr(w, http.StatusForbidden, "MCPTracker does not answer to the name \""+clip(hostOnly(r.Host), 200)+
		"\". Open it by IP address or as localhost, or add this name to TLS_HOSTNAMES in .env and restart.")
}
