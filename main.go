// MCPTRACKER — real-time tracker for what AI models (via MCP) are doing on a device.
//
// One static binary: HTTP API + live SSE stream + MCP server + scheduler + embedded UI.
//
//	mcptracker            start the server (same as "mcptracker serve")
//	mcptracker bridge     stdio <-> HTTP MCP bridge for Gemini CLI / any stdio MCP client
//	mcptracker version    print version
package main

import (
	"bufio"
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"runtime/debug"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	AppName    = "mcptracker"
	AppVersion = "4.7.0"
)

// Config holds every runtime setting. All values come from the environment
// (or a .env file next to the working directory).
type Config struct {
	Host            string
	Port            int
	Token           string
	NodeName        string
	DBPath          string
	AIProvider      string
	OllamaURL       string
	OllamaModel     string
	AITimeout       time.Duration
	MetaAPIKey      string
	MetaModel       string
	MetaAPIBase     string
	OpenAIBaseURL   string
	OpenAIKey       string
	OpenAIModel     string
	AllowShell      bool
	DevicePollEvery time.Duration
	TelemetryEvery  time.Duration
	RetainEvents    int

	// --- security settings (v4.3, see CHANGELOG-SECURITY.md) ---
	TokenSource          string            // env | file | generated | none
	InsecureNoAuth       bool              // G1: explicit opt-out of authentication on a network address
	AllowQueryToken      bool              // G2: legacy ?token= support (off by default)
	TLSCertFile          string            // G3: PEM certificate (chain)
	TLSKeyFile           string            // G3: PEM private key
	TLSSelfSigned        bool              // G3: generate and keep a self-signed certificate
	TLSHostnames         []string          // extra names/IPs this server answers to; also put in the self-signed certificate
	TLSEnabled           bool              // set at start-up once a certificate is loaded
	TLSLeaf              *x509.Certificate // the served certificate; its names are accepted in the Host header
	TLSFingerprint       string            // SHA-256 of the served leaf certificate (hex)
	NLIPSigningKey       string            // G5: HMAC key for NLIP signatures (defaults to the token; never a fixed string)
	NLIPAllowLegacySig   bool              // G6: accept replayable v1 signatures (off by default)
	NLIPRequireSignature bool              // G6: reject unsigned WebSocket frames
	NLIPConsentMode      string            // G9: approve_host_actions | strict_all | auto_approve
	NLIPPolicy           map[string]string // G9: per-action override: allow | consent | deny
	NLIPOutputFilter     bool              // G10/P5: redact secrets and private addresses in replies to agents
	AIHostContext        string            // G10: none | minimal | full
	MCPDisabledTools     map[string]bool   // G13: MCP tools that are switched off
	RateLimitPerMinute   int               // ECMA-434 7.2.5 throttling for NLIP/MCP callers
	AllowShellPrivileged bool              // G12: allow shell: schedules even in docker/libvirt/root

	// --- Claude in AI dispatch (v4.4, see claude.go) ---
	ClaudeCLIPath         string        // CLAUDE_CLI_PATH: the Claude Code binary (default "claude" on PATH)
	ClaudeWorkdir         string        // CLAUDE_WORKDIR: folder Claude works in (default: home folder)
	ClaudeModel           string        // CLAUDE_MODEL: model for both Claude providers (CLI default: its own)
	ClaudeTimeout         time.Duration // CLAUDE_TIMEOUT_MINUTES: longest run of one task
	ClaudeApprovalTimeout time.Duration // CLAUDE_APPROVAL_TIMEOUT_SECONDS: how long a command waits for you
	ClaudeCommandTimeout  time.Duration // CLAUDE_COMMAND_TIMEOUT_SECONDS: longest single command (Claude API provider)
	ClaudeMaxTurns        int           // CLAUDE_MAX_TURNS: model turns per task (Claude API provider)

	// --- Local model agent (v4.5, see local_agent.go) ---
	LocalURL    string // LOCAL_URL: Ollama server for the local agent (default OLLAMA_URL)
	LocalModel  string // LOCAL_MODEL: tool-calling model (default qwen3.5:9b)
	LocalNumCtx int    // LOCAL_NUM_CTX: context window in tokens
	LocalThink  bool   // LOCAL_THINK: let the model reason before it acts
}

func env(key, def string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return def
}

func envInt(key string, def int) int {
	if n, err := strconv.Atoi(env(key, "")); err == nil {
		return n
	}
	return def
}

func envBool(key string) bool {
	switch strings.ToLower(env(key, "")) {
	case "1", "true", "yes", "on":
		return true
	}
	return false
}

func loadConfig() Config {
	host, _ := os.Hostname()
	return Config{
		Host:            env("HOST", "127.0.0.1"),
		Port:            envInt("PORT", 3000),
		Token:           env("MCPTRACKER_TOKEN", env("MUSETRACK_TOKEN", "")),
		NodeName:        env("NODE_NAME", host),
		DBPath:          env("MCPTRACKER_DB", "mcptracker.sqlite"),
		AIProvider:      strings.ToLower(env("AI_PROVIDER", "ollama")),
		OllamaURL:       strings.TrimRight(env("OLLAMA_URL", "http://127.0.0.1:11434"), "/"),
		OllamaModel:     env("OLLAMA_MODEL", env("LOCAL_MODEL", localDefaultModel)),
		AITimeout:       time.Duration(envInt("AI_TIMEOUT_MS", 60000)) * time.Millisecond,
		MetaAPIKey:      env("MODEL_API_KEY", ""),
		MetaModel:       env("META_MODEL", ""),
		MetaAPIBase:     strings.TrimRight(env("META_API_BASE", ""), "/"),
		OpenAIBaseURL:   strings.TrimRight(env("OPENAI_BASE_URL", "https://api.openai.com/v1"), "/"),
		OpenAIKey:       env("OPENAI_API_KEY", ""),
		OpenAIModel:     env("OPENAI_MODEL", "gpt-4o-mini"),
		AllowShell:      envBool("ALLOW_ARBITRARY_SHELL"),
		DevicePollEvery: time.Duration(envInt("DEVICE_POLL_SECONDS", 60)) * time.Second,
		TelemetryEvery:  time.Duration(envInt("TELEMETRY_PUSH_SECONDS", 3)) * time.Second,
		RetainEvents:    envInt("RETAIN_EVENTS", 5000),

		InsecureNoAuth:       envBool("MCPTRACKER_INSECURE_NO_AUTH"),
		AllowQueryToken:      envBool("MCPTRACKER_ALLOW_QUERY_TOKEN"),
		TLSCertFile:          env("TLS_CERT_FILE", ""),
		TLSKeyFile:           env("TLS_KEY_FILE", ""),
		TLSSelfSigned:        envBool("TLS_SELF_SIGNED"),
		TLSHostnames:         splitList(env("TLS_HOSTNAMES", "")),
		NLIPSigningKey:       env("NLIP_SIGNING_KEY", ""),
		NLIPAllowLegacySig:   envBool("NLIP_ALLOW_LEGACY_SIGNATURES"),
		NLIPRequireSignature: envBool("NLIP_REQUIRE_SIGNATURE"),
		NLIPConsentMode:      strings.ToLower(env("NLIP_CONSENT_MODE", "approve_host_actions")),
		NLIPPolicy:           parsePolicy(env("NLIP_POLICY", "")),
		NLIPOutputFilter:     !envFalse("NLIP_OUTPUT_FILTER"),
		AIHostContext:        strings.ToLower(env("AI_HOST_CONTEXT", "minimal")),
		MCPDisabledTools:     toSet(splitList(env("MCP_DISABLED_TOOLS", ""))),
		RateLimitPerMinute:   envInt("RATE_LIMIT_PER_MINUTE", 120),
		AllowShellPrivileged: envBool("ALLOW_SHELL_WITH_PRIVILEGED_GROUPS"),

		ClaudeCLIPath:         env("CLAUDE_CLI_PATH", "claude"),
		ClaudeWorkdir:         env("CLAUDE_WORKDIR", ""),
		ClaudeModel:           env("CLAUDE_MODEL", ""),
		ClaudeTimeout:         time.Duration(envInt("CLAUDE_TIMEOUT_MINUTES", 15)) * time.Minute,
		ClaudeApprovalTimeout: time.Duration(envInt("CLAUDE_APPROVAL_TIMEOUT_SECONDS", 120)) * time.Second,
		ClaudeCommandTimeout:  time.Duration(envInt("CLAUDE_COMMAND_TIMEOUT_SECONDS", 120)) * time.Second,
		ClaudeMaxTurns:        envInt("CLAUDE_MAX_TURNS", 20),

		LocalURL:    strings.TrimRight(env("LOCAL_URL", env("OLLAMA_URL", "http://127.0.0.1:11434")), "/"),
		LocalModel:  env("LOCAL_MODEL", localDefaultModel),
		LocalNumCtx: envInt("LOCAL_NUM_CTX", 16384),
		LocalThink:  !envFalse("LOCAL_THINK"),
	}
}

// envFalse is true only when the variable is explicitly set to a false value.
func envFalse(key string) bool {
	switch strings.ToLower(env(key, "")) {
	case "0", "false", "no", "off":
		return true
	}
	return false
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

func toSet(list []string) map[string]bool {
	m := map[string]bool{}
	for _, v := range list {
		m[strings.ToLower(v)] = true
	}
	return m
}

// parsePolicy reads "telemetry=allow,ai=consent,containers=deny".
func parsePolicy(s string) map[string]string {
	m := map[string]string{}
	for _, p := range splitList(s) {
		k, v, ok := strings.Cut(p, "=")
		k, v = strings.ToLower(strings.TrimSpace(k)), strings.ToLower(strings.TrimSpace(v))
		if ok && validVerdict[v] {
			m[k] = v
		}
	}
	return m
}

// loadDotEnv reads KEY=VALUE lines from path. Existing environment variables win.
func loadDotEnv(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		if _, exists := os.LookupEnv(k); !exists {
			os.Setenv(k, v)
		}
	}
}

func main() {
	loadDotEnv(env("MCPTRACKER_ENV_FILE", ".env"))

	cmd := "serve"
	if len(os.Args) > 1 {
		cmd = os.Args[1]
	}
	switch cmd {
	case "serve":
		if err := runServer(loadConfig()); err != nil {
			log.Fatal(err)
		}
	case "bridge":
		os.Exit(runBridge())
	case "claude-approve":
		// Called by Claude Code as a PermissionRequest hook; see claude.go.
		os.Exit(runClaudeApproveHook(os.Stdin, os.Stdout))
	case "version", "-v", "--version":
		fmt.Printf("%s %s (%s)\n", AppName, AppVersion, buildStamp())
	case "help", "-h", "--help":
		fmt.Print(`MCPTRACKER ` + AppVersion + `

Usage:
  mcptracker [serve]   Start the HTTP server, live stream, MCP endpoint and UI
  mcptracker bridge    stdio MCP bridge (for Gemini CLI and other stdio-only clients)
  mcptracker version   Print the version
  mcptracker claude-approve  (internal) approval hook used by the Claude Code dispatch provider

Configuration is read from environment variables or a .env file (see .env.example).
`)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (try: mcptracker help)\n", cmd)
		os.Exit(2)
	}
}

func runServer(cfg Config) error {
	// G1: never serve a network address without authentication unless the
	// operator explicitly opts out.
	if err := ensureToken(&cfg); err != nil {
		return err
	}
	// G3: HTTPS when a certificate is configured (or self-signed is requested).
	tlsCfg, err := setupTLS(&cfg)
	if err != nil {
		return fmt.Errorf("tls: %w", err)
	}

	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer store.Close()

	app := NewApp(cfg, store)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.Start(ctx)

	addr := net.JoinHostPort(cfg.Host, strconv.Itoa(cfg.Port))
	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Routes(),
		TLSConfig:         tlsCfg,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Long-lived SSE requests see ctx cancel on shutdown and exit cleanly.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	scheme := "http"
	if cfg.TLSEnabled {
		scheme = "https"
	}
	store.Log("BOOT", fmt.Sprintf("MCPTRACKER v%s listening on %s://%s (db: %s, auth: %s)", AppVersion, scheme, addr, cfg.DBPath, cfg.TokenSource))
	log.Printf("[mcptracker] v%s running on %s://%s  (node: %s, db: %s)", AppVersion, scheme, addr, cfg.NodeName, cfg.DBPath)
	if isLoopbackHost(cfg.Host) {
		log.Printf("[mcptracker] Only this computer can connect. To open it to your network, set HOST=0.0.0.0 and TLS_SELF_SIGNED=1 in .env and restart.")
	}
	for _, w := range startupWarnings(cfg) {
		log.Printf("[mcptracker] WARNING: %s", w)
	}
	if cfg.TLSEnabled {
		log.Printf("[mcptracker] TLS certificate SHA-256 fingerprint: %s", cfg.TLSFingerprint)
	}

	errCh := make(chan error, 1)
	go func() {
		if cfg.TLSEnabled {
			errCh <- srv.ListenAndServeTLS("", "") // certificates come from TLSConfig
		} else {
			errCh <- srv.ListenAndServe()
		}
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
	case <-ctx.Done():
		log.Printf("[mcptracker] shutting down...")
		app.hub.Close()
		shCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(shCtx)
	}
	return nil
}

// buildStamp says which source this program was built from, so a download can
// be matched to its release. Go records this when it builds inside the
// repository.
func buildStamp() string {
	info, ok := debug.ReadBuildInfo()
	if !ok {
		return "source unknown"
	}
	rev, dirty := "", false
	for _, s := range info.Settings {
		switch s.Key {
		case "vcs.revision":
			rev = s.Value
		case "vcs.modified":
			dirty = s.Value == "true"
		}
	}
	switch {
	case rev == "":
		return "source unknown"
	case dirty:
		return "commit " + rev + " with uncommitted changes"
	}
	return "commit " + rev
}

// startupWarnings lists the risky settings an operator should know about.
func startupWarnings(cfg Config) []string {
	var w []string
	if cfg.Token == "" && !isLoopbackHost(cfg.Host) {
		w = append(w, "MCPTRACKER_INSECURE_NO_AUTH=1: no token on a network address. Anyone who can reach this port can control this device's VMs and containers.")
	}
	if !cfg.TLSEnabled && !isLoopbackHost(cfg.Host) {
		w = append(w, "serving plain HTTP on a network address: tokens cross the network readable. Set TLS_CERT_FILE/TLS_KEY_FILE or TLS_SELF_SIGNED=1 (ECMA-434 Profile 1, 7.1.1).")
	}
	if cfg.AllowQueryToken {
		w = append(w, "MCPTRACKER_ALLOW_QUERY_TOKEN=1: tokens in URLs end up in logs and browser history.")
	}
	if cfg.AllowShell {
		w = append(w, "ALLOW_ARBITRARY_SHELL=1: 'shell:' schedules can run any command.")
		if g := privilegedMembership(); len(g) > 0 && !cfg.AllowShellPrivileged {
			w = append(w, fmt.Sprintf("shell: schedules stay blocked because this process has root-equivalent access (%s). See G12 in CHANGELOG-SECURITY.md.", strings.Join(g, ", ")))
		}
	}
	switch cfg.AIProvider {
	case "openai", "meta":
		w = append(w, fmt.Sprintf("AI_PROVIDER=%s: prompts leave this machine. AI_HOST_CONTEXT=%s controls how much host state goes with them.", cfg.AIProvider, cfg.AIHostContext))
	}
	if cfg.NLIPConsentMode == "auto_approve" {
		w = append(w, "NLIP_CONSENT_MODE=auto_approve: agent requests run without asking you.")
	}
	return w
}
