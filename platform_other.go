//go:build !linux && !windows

package main

import (
	"os/exec"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// macOS / BSD readers via sysctl and vm_stat.

func sysctl(name string) string {
	out, ok := run(2*time.Second, "sysctl", "-n", name)
	if !ok {
		return ""
	}
	return strings.TrimSpace(out)
}

func osLabel() string {
	if runtime.GOOS == "darwin" {
		if v, ok := run(2*time.Second, "sw_vers", "-productVersion"); ok {
			return "macOS " + strings.TrimSpace(v)
		}
		return "macOS"
	}
	return runtime.GOOS
}

var vmStatRe = regexp.MustCompile(`Pages (free|inactive|speculative):\s+(\d+)`)

func memoryMB() (total, avail int64) {
	b, _ := strconv.ParseInt(sysctl("hw.memsize"), 10, 64)
	if b == 0 {
		b, _ = strconv.ParseInt(sysctl("hw.physmem"), 10, 64)
	}
	total = b / 1024 / 1024
	if out, ok := run(2*time.Second, "vm_stat"); ok {
		page := int64(4096)
		if m := regexp.MustCompile(`page size of (\d+)`).FindStringSubmatch(out); m != nil {
			page, _ = strconv.ParseInt(m[1], 10, 64)
		}
		var pages int64
		for _, m := range vmStatRe.FindAllStringSubmatch(out, -1) {
			n, _ := strconv.ParseInt(m[2], 10, 64)
			pages += n
		}
		avail = pages * page / 1024 / 1024
	}
	return
}

func processRSSMB() float64 {
	var ms runtime.MemStats
	runtime.ReadMemStats(&ms)
	return float64(ms.Sys) / 1024 / 1024
}

func cpuModelName() string {
	if s := sysctl("machdep.cpu.brand_string"); s != "" {
		return s
	}
	if s := sysctl("hw.model"); s != "" {
		return s
	}
	return "Unknown CPU"
}

func deviceModelName() string { return sysctl("hw.model") }

func loadAverage() []float64 {
	// "{ 1.23 1.45 1.67 }"
	f := strings.Fields(strings.Trim(sysctl("vm.loadavg"), "{} "))
	out := []float64{}
	for i := 0; i < 3 && i < len(f); i++ {
		v, _ := strconv.ParseFloat(f[i], 64)
		out = append(out, v)
	}
	return out
}

var bootRe = regexp.MustCompile(`sec = (\d+)`)

func uptimeSeconds() int64 {
	if m := bootRe.FindStringSubmatch(sysctl("kern.boottime")); m != nil {
		boot, _ := strconv.ParseInt(m[1], 10, 64)
		return time.Now().Unix() - boot
	}
	return 0
}

func temperatureC() (float64, bool)               { return 0, false }
func cpuTimes() (idle, total uint64, ok bool)     { return 0, 0, false }
func hideWindow(*exec.Cmd)                        {}
