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
	"errors"
	"fmt"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	AppName    = "mcptracker"
	AppVersion = "4.0.0"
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
		Host:            env("HOST", "0.0.0.0"),
		Port:            envInt("PORT", 3000),
		Token:           env("MCPTRACKER_TOKEN", env("MUSETRACK_TOKEN", "")),
		NodeName:        env("NODE_NAME", host),
		DBPath:          env("MCPTRACKER_DB", "mcptracker.sqlite"),
		AIProvider:      strings.ToLower(env("AI_PROVIDER", "ollama")),
		OllamaURL:       strings.TrimRight(env("OLLAMA_URL", "http://127.0.0.1:11434"), "/"),
		OllamaModel:     env("OLLAMA_MODEL", "llama3.2:3b"),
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
	}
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
	case "version", "-v", "--version":
		fmt.Printf("%s %s\n", AppName, AppVersion)
	case "help", "-h", "--help":
		fmt.Print(`MCPTRACKER ` + AppVersion + `

Usage:
  mcptracker [serve]   Start the HTTP server, live stream, MCP endpoint and UI
  mcptracker bridge    stdio MCP bridge (for Gemini CLI and other stdio-only clients)
  mcptracker version   Print the version

Configuration is read from environment variables or a .env file (see .env.example).
`)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q (try: mcptracker help)\n", cmd)
		os.Exit(2)
	}
}

func runServer(cfg Config) error {
	store, err := OpenStore(cfg.DBPath)
	if err != nil {
		return fmt.Errorf("open database: %w", err)
	}
	defer store.Close()

	app := NewApp(cfg, store)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	app.Start(ctx)

	addr := fmt.Sprintf("%s:%d", cfg.Host, cfg.Port)
	srv := &http.Server{
		Addr:              addr,
		Handler:           app.Routes(),
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       120 * time.Second,
		// Long-lived SSE requests see ctx cancel on shutdown and exit cleanly.
		BaseContext: func(net.Listener) context.Context { return ctx },
	}

	store.Log("BOOT", fmt.Sprintf("MCPTRACKER v%s listening on %s (db: %s)", AppVersion, addr, cfg.DBPath))
	log.Printf("[mcptracker] v%s running on http://%s  (node: %s, db: %s)", AppVersion, addr, cfg.NodeName, cfg.DBPath)
	if cfg.Token == "" && cfg.Host != "127.0.0.1" && cfg.Host != "localhost" {
		log.Printf("[mcptracker] WARNING: no MCPTRACKER_TOKEN set — anyone on your network can control this device's VMs/containers. Set a token in .env.")
	}
	if cfg.AllowShell {
		log.Printf("[mcptracker] WARNING: ALLOW_ARBITRARY_SHELL=1 — 'shell:' schedules can run any command.")
	}

	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()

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
