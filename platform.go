package main

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net"
	"os"
	"os/exec"
	"regexp"
	"runtime"
	"sort"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Telemetry is the live host snapshot shown in the dashboard and returned by
// the get_device_telemetry MCP tool.
type Telemetry struct {
	OS            string    `json:"os"`
	Platform      string    `json:"platform"`
	Arch          string    `json:"arch"`
	NodeName      string    `json:"nodeName"`
	DeviceModel   string    `json:"deviceModel,omitempty"`
	Temperature   string    `json:"temperature"`
	TemperatureC  float64   `json:"temperatureC"`
	Throttled     string    `json:"throttled"`
	SystemRAM     string    `json:"systemRam"`
	TotalMemoryMB int64     `json:"totalMemoryMb"`
	UsedMemoryMB  int64     `json:"usedMemoryMb"`
	FreeMemoryMB  int64     `json:"freeMemoryMb"`
	ProcessRSSMB  float64   `json:"processRssMb"`
	CPUCount      int       `json:"cpuCount"`
	CPUModel      string    `json:"cpuModel"`
	CPUPercent    float64   `json:"cpuPercent"`
	LoadAvg       []float64 `json:"loadAvg"`
	UptimeSeconds int64     `json:"uptimeSeconds"`
	Timestamp     string    `json:"timestamp"`
}

// Platform gathers telemetry. OS-specific readers live in platform_<os>.go.
type Platform struct {
	nodeName string

	mu         sync.Mutex
	cpuPercent float64
	lastIdle   uint64
	lastTotal  uint64

	staticOnce  sync.Once
	cpuModel    string
	deviceModel string

	throttleMu   sync.Mutex
	throttled    string
	throttleTime time.Time
}

func NewPlatform(nodeName string) *Platform {
	return &Platform{nodeName: nodeName, cpuPercent: -1}
}

// SampleCPU updates CPU usage from the delta of OS counters. Call it periodically.
func (p *Platform) SampleCPU() {
	idle, total, ok := cpuTimes()
	if !ok {
		return
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.lastTotal > 0 && total > p.lastTotal {
		dIdle := float64(idle - p.lastIdle)
		dTotal := float64(total - p.lastTotal)
		p.cpuPercent = math.Round((1-dIdle/dTotal)*1000) / 10
	}
	p.lastIdle, p.lastTotal = idle, total
}

func (p *Platform) throttleState() string {
	p.throttleMu.Lock()
	defer p.throttleMu.Unlock()
	if time.Since(p.throttleTime) < 30*time.Second && p.throttled != "" {
		return p.throttled
	}
	p.throttled = "N/A"
	if hasBinary("vcgencmd") { // Raspberry Pi firmware tool
		if out, ok := run(3*time.Second, "vcgencmd", "get_throttled"); ok {
			p.throttled = strings.TrimPrefix(strings.TrimSpace(out), "throttled=")
		}
	}
	p.throttleTime = time.Now()
	return p.throttled
}

func (p *Platform) Telemetry() Telemetry {
	p.staticOnce.Do(func() {
		p.cpuModel = cpuModelName()
		p.deviceModel = deviceModelName()
	})
	total, avail := memoryMB()
	used := total - avail
	rss := processRSSMB()

	t := Telemetry{
		OS:            osLabel(),
		Platform:      runtime.GOOS,
		Arch:          runtime.GOARCH,
		NodeName:      p.nodeName,
		DeviceModel:   p.deviceModel,
		Throttled:     p.throttleState(),
		TotalMemoryMB: total,
		UsedMemoryMB:  used,
		FreeMemoryMB:  avail,
		ProcessRSSMB:  math.Round(rss*10) / 10,
		CPUCount:      runtime.NumCPU(),
		CPUModel:      p.cpuModel,
		LoadAvg:       loadAverage(),
		UptimeSeconds: uptimeSeconds(),
		Timestamp:     nowISO(),
	}
	t.SystemRAM = fmt.Sprintf("%dMB / %dMB (mcptracker: %.1fMB)", used, total, t.ProcessRSSMB)
	if c, ok := temperatureC(); ok {
		t.TemperatureC = math.Round(c*10) / 10
		t.Temperature = fmt.Sprintf("%.1f°C", c)
	} else {
		t.Temperature = "N/A"
	}
	p.mu.Lock()
	t.CPUPercent = p.cpuPercent
	p.mu.Unlock()
	if t.LoadAvg == nil {
		t.LoadAvg = []float64{}
	}
	return t
}

// ---------- process helpers ----------

func hasBinary(name string) bool {
	_, err := exec.LookPath(name)
	return err == nil
}

// run executes a program directly (never through a shell) with a timeout.
// It returns combined stdout (or stderr if stdout is empty) and success.
func run(timeout time.Duration, name string, args ...string) (string, bool) {
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	defer cancel()
	return runCtx(ctx, name, args...)
}

func runCtx(ctx context.Context, name string, args ...string) (string, bool) {
	cmd := exec.CommandContext(ctx, name, args...)
	hideWindow(cmd)
	var stdout, stderr strings.Builder
	cmd.Stdout = &limitedWriter{b: &stdout, max: 256 * 1024}
	cmd.Stderr = &limitedWriter{b: &stderr, max: 64 * 1024}
	err := cmd.Run()
	out := strings.TrimSpace(stdout.String())
	if ctx.Err() == context.DeadlineExceeded {
		return "Command timed out", false
	}
	if err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = out
		}
		if msg == "" {
			msg = err.Error()
		}
		return msg, false
	}
	if out == "" {
		out = strings.TrimSpace(stderr.String())
	}
	return out, true
}

type limitedWriter struct {
	b   *strings.Builder
	max int
}

func (w *limitedWriter) Write(p []byte) (int, error) {
	if room := w.max - w.b.Len(); room > 0 {
		if len(p) > room {
			w.b.Write(p[:room])
		} else {
			w.b.Write(p)
		}
	}
	return len(p), nil
}

// ---------- ping ----------

// Hostnames / IPv4 / IPv6. Must not start with '-' so it can never be read as a flag.
var hostRe = regexp.MustCompile(`^[A-Za-z0-9\[][A-Za-z0-9._:\-\]%]{0,252}$`)

func validHost(h string) bool { return hostRe.MatchString(h) }

// Ping checks reachability. It tries the system ping first, then falls back to
// TCP connects on common ports (works without ICMP permissions or a ping binary).
func Ping(host string) (bool, int64) {
	if !validHost(host) {
		return false, -1
	}
	start := time.Now()
	var args []string
	switch runtime.GOOS {
	case "windows":
		args = []string{"-n", "1", "-w", "1500", host}
	case "darwin", "freebsd":
		args = []string{"-c", "1", "-t", "2", host}
	default:
		args = []string{"-c", "1", "-W", "2", host}
	}
	if hasBinary("ping") {
		if out, ok := run(4*time.Second, "ping", args...); ok && !strings.Contains(strings.ToLower(out), "unreachable") {
			return true, time.Since(start).Milliseconds()
		}
	}
	h := strings.Trim(host, "[]")
	for _, port := range []string{"22", "80", "443", "3000"} {
		t0 := time.Now()
		c, err := net.DialTimeout("tcp", net.JoinHostPort(h, port), 700*time.Millisecond)
		if err == nil {
			c.Close()
			return true, time.Since(t0).Milliseconds()
		}
		// A refused connection is an answer from the host: it is up, just not
		// listening on that port.
		if errors.Is(err, syscall.ECONNREFUSED) {
			return true, time.Since(t0).Milliseconds()
		}
	}
	return false, -1
}

// ---------- safe intents (no shell, fixed commands only) ----------

func DetectSafeIntent(prompt string) string {
	p := strings.ToLower(strings.TrimSpace(prompt))
	switch {
	case p == "disk space" || p == "disk usage" || strings.Contains(p, "check disk"):
		return "disk"
	case p == "memory usage" || p == "ram usage" || p == "memory":
		return "memory"
	case p == "network info" || p == "ip address" || p == "network":
		return "network"
	case p == "list files" || p == "ls" || p == "dir":
		return "files"
	case p == "uptime":
		return "uptime"
	case p == "whoami":
		return "whoami"
	case p == "temperature" || p == "temp" || p == "cpu temp":
		return "temperature"
	case p == "status" || p == "system status" || p == "telemetry":
		return "status"
	}
	return ""
}

func (p *Platform) RunSafeIntent(intent string) string {
	t := p.Telemetry()
	switch intent {
	case "memory":
		return fmt.Sprintf("Host: %s (%s)\nRAM used: %d MB / %d MB\nAvailable: %d MB\nMCPTRACKER process: %.1f MB",
			t.NodeName, t.OS, t.UsedMemoryMB, t.TotalMemoryMB, t.FreeMemoryMB, t.ProcessRSSMB)
	case "uptime":
		s := t.UptimeSeconds
		return fmt.Sprintf("System uptime: %dd %dh %dm (%ds) on %s", s/86400, (s%86400)/3600, (s%3600)/60, s, t.NodeName)
	case "whoami":
		user := os.Getenv("USER")
		if user == "" {
			user = os.Getenv("USERNAME")
		}
		return fmt.Sprintf("User: %s @ %s", user, t.NodeName)
	case "temperature":
		return fmt.Sprintf("Temperature: %s\nThrottled: %s", t.Temperature, t.Throttled)
	case "status":
		return fmt.Sprintf("Node: %s (%s/%s)\nCPU: %d x %s — %.1f%% busy\nRAM: %s\nTemp: %s\nUptime: %ds",
			t.NodeName, t.OS, t.Arch, t.CPUCount, t.CPUModel, t.CPUPercent, t.SystemRAM, t.Temperature, t.UptimeSeconds)
	case "disk":
		if runtime.GOOS == "windows" {
			out, _ := run(10*time.Second, "powershell", "-NoProfile", "-Command",
				"Get-PSDrive -PSProvider FileSystem | Select-Object Name,@{N='Used(GB)';E={[math]::Round($_.Used/1GB,2)}},@{N='Free(GB)';E={[math]::Round($_.Free/1GB,2)}} | Format-Table -AutoSize | Out-String -Width 120")
			return out
		}
		out, _ := run(10*time.Second, "df", "-h")
		return out
	case "network":
		var lines []string
		ifaces, _ := net.Interfaces()
		for _, ifc := range ifaces {
			if ifc.Flags&net.FlagLoopback != 0 || ifc.Flags&net.FlagUp == 0 {
				continue
			}
			addrs, _ := ifc.Addrs()
			for _, a := range addrs {
				lines = append(lines, fmt.Sprintf("%s: %s", ifc.Name, a.String()))
			}
		}
		if len(lines) == 0 {
			return "No external network interfaces detected."
		}
		return strings.Join(lines, "\n")
	case "files":
		wd, _ := os.Getwd()
		entries, err := os.ReadDir(wd)
		if err != nil {
			return err.Error()
		}
		names := make([]string, 0, len(entries))
		for _, e := range entries {
			n := e.Name()
			if e.IsDir() {
				n += "/"
			}
			names = append(names, n)
		}
		sort.Strings(names)
		return wd + "\n" + strings.Join(names, "\n")
	}
	return "Unknown safe intent."
}
