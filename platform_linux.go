//go:build linux

package main

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
)

// Linux / Raspberry Pi readers. Everything comes from /proc and /sys, so no
// processes are spawned for telemetry (important on a Pi Zero).

func readFile(path string) string {
	b, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(strings.TrimRight(string(b), "\x00"))
}

func osLabel() string {
	if s := readFile("/etc/os-release"); s != "" {
		for _, line := range strings.Split(s, "\n") {
			if v, ok := strings.CutPrefix(line, "PRETTY_NAME="); ok {
				return "Linux (" + strings.Trim(v, `"`) + ")"
			}
		}
	}
	return "Linux"
}

func memoryMB() (total, avail int64) {
	var free, buffers, cached int64
	availSeen := false
	for _, line := range strings.Split(readFile("/proc/meminfo"), "\n") {
		f := strings.Fields(line)
		if len(f) < 2 {
			continue
		}
		kb, _ := strconv.ParseInt(f[1], 10, 64)
		switch f[0] {
		case "MemTotal:":
			total = kb / 1024
		case "MemAvailable:":
			avail, availSeen = kb/1024, true
		case "MemFree:":
			free = kb / 1024
		case "Buffers:":
			buffers = kb / 1024
		case "Cached:":
			cached = kb / 1024
		}
	}
	if !availSeen { // very old kernels
		avail = free + buffers + cached
	}
	return
}

func processRSSMB() float64 {
	for _, line := range strings.Split(readFile("/proc/self/status"), "\n") {
		if v, ok := strings.CutPrefix(line, "VmRSS:"); ok {
			f := strings.Fields(v)
			if len(f) > 0 {
				kb, _ := strconv.ParseFloat(f[0], 64)
				return kb / 1024
			}
		}
	}
	return 0
}

func cpuModelName() string {
	var hardware, model string
	for _, line := range strings.Split(readFile("/proc/cpuinfo"), "\n") {
		k, v, ok := strings.Cut(line, ":")
		if !ok {
			continue
		}
		k, v = strings.TrimSpace(k), strings.TrimSpace(v)
		switch k {
		case "model name":
			if model == "" {
				model = v
			}
		case "Hardware":
			hardware = v
		case "Model":
			if hardware == "" {
				hardware = v
			}
		}
	}
	if model != "" {
		return model
	}
	if hardware != "" {
		return hardware
	}
	return "Unknown CPU"
}

func deviceModelName() string {
	// e.g. "Raspberry Pi Zero 2 W Rev 1.0"
	if m := readFile("/proc/device-tree/model"); m != "" {
		return m
	}
	return readFile("/sys/devices/virtual/dmi/id/product_name")
}

func loadAverage() []float64 {
	f := strings.Fields(readFile("/proc/loadavg"))
	out := make([]float64, 0, 3)
	for i := 0; i < 3 && i < len(f); i++ {
		v, _ := strconv.ParseFloat(f[i], 64)
		out = append(out, v)
	}
	return out
}

func uptimeSeconds() int64 {
	f := strings.Fields(readFile("/proc/uptime"))
	if len(f) == 0 {
		return 0
	}
	v, _ := strconv.ParseFloat(f[0], 64)
	return int64(v)
}

// temperatureC prefers the CPU/SoC thermal zone (Pi: "cpu-thermal").
func temperatureC() (float64, bool) {
	zones, _ := filepath.Glob("/sys/class/thermal/thermal_zone*")
	best, found := 0.0, false
	for _, z := range zones {
		raw := readFile(z + "/temp")
		if raw == "" {
			continue
		}
		milli, err := strconv.ParseFloat(raw, 64)
		if err != nil || milli <= 0 {
			continue
		}
		c := milli / 1000
		typ := strings.ToLower(readFile(z + "/type"))
		if strings.Contains(typ, "cpu") || strings.Contains(typ, "soc") || strings.Contains(typ, "x86_pkg") {
			return c, true
		}
		if !found {
			best, found = c, true
		}
	}
	return best, found
}

func cpuTimes() (idle, total uint64, ok bool) {
	line, _, _ := strings.Cut(readFile("/proc/stat"), "\n")
	f := strings.Fields(line)
	if len(f) < 5 || f[0] != "cpu" {
		return 0, 0, false
	}
	for i, s := range f[1:] {
		v, _ := strconv.ParseUint(s, 10, 64)
		total += v
		if i == 3 || i == 4 { // idle + iowait
			idle += v
		}
	}
	return idle, total, true
}

func hideWindow(*exec.Cmd) {}
