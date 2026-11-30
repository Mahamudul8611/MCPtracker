package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"
)

// Virtual machines (KVM/virt-manager, VirtualBox, VMware), Docker containers and
// Kubernetes pods, driven through their CLIs. Every command is executed directly
// with an argument list — never through a shell — so names cannot inject commands.

type VMItem struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	Provider      string `json:"provider"`
	ProviderLabel string `json:"providerLabel"`
	State         string `json:"state"`
	RawState      string `json:"rawState"`
}

type VMList struct {
	Providers map[string]bool `json:"providers"`
	VMs       []VMItem        `json:"vms"`
}

type ContainerItem struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Image  string `json:"image"`
	State  string `json:"state"`
	Status string `json:"status"`
	Ports  string `json:"ports"`
}

type ContainerList struct {
	Installed  bool            `json:"installed"`
	Error      *string         `json:"error"`
	Containers []ContainerItem `json:"containers"`
}

type PodItem struct {
	Name      string `json:"name"`
	Namespace string `json:"namespace"`
	Phase     string `json:"phase"`
	Ready     string `json:"ready"`
	Restarts  int    `json:"restarts"`
	Node      string `json:"node"`
	Age       string `json:"age"`
}

type PodList struct {
	Installed bool      `json:"installed"`
	Error     *string   `json:"error"`
	Pods      []PodItem `json:"pods"`
}

var (
	// No leading '-' anywhere: an id must never be parsed as a CLI flag.
	safeVMRe     = regexp.MustCompile(`^[A-Za-z0-9_.:/\\ ()\[\]{}-]{1,512}$`)
	safeDockerRe = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9_.-]{0,127}$`)
	safeK8sRe    = regexp.MustCompile(`^[a-z0-9]([-a-z0-9.]{0,251}[a-z0-9])?$`)
)

func strPtr(s string) *string { return &s }

func vboxBinary() string {
	for _, b := range []string{"VBoxManage", "vboxmanage"} {
		if hasBinary(b) {
			return b
		}
	}
	return ""
}

var virshLineRe = regexp.MustCompile(`(?i)^\s*(\S+)\s+(.+?)\s+(running|shut off|paused|idle|in shutdown|crashed|pmsuspended|blocked)\s*$`)
var vboxLineRe = regexp.MustCompile(`^"(.+)"\s+\{([^}]+)\}$`)

func ListVMs() VMList {
	vbox := vboxBinary()
	res := VMList{
		Providers: map[string]bool{"kvm": hasBinary("virsh"), "virtualbox": vbox != "", "vmware": hasBinary("vmrun")},
		VMs:       []VMItem{},
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	add := func(items ...VMItem) { mu.Lock(); res.VMs = append(res.VMs, items...); mu.Unlock() }

	if res.Providers["kvm"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, ok := run(8*time.Second, "virsh", "-c", "qemu:///system", "list", "--all")
			if !ok {
				out, ok = run(8*time.Second, "virsh", "list", "--all")
			}
			if !ok {
				return
			}
			lines := strings.Split(out, "\n")
			for i, line := range lines {
				if i < 2 {
					continue
				}
				m := virshLineRe.FindStringSubmatch(line)
				if m == nil {
					continue
				}
				raw := m[3]
				state := "stopped"
				switch strings.ToLower(raw) {
				case "running", "idle", "blocked":
					state = "running"
				case "paused", "pmsuspended":
					state = "paused"
				}
				name := strings.TrimSpace(m[2])
				add(VMItem{ID: name, Name: name, Provider: "kvm", ProviderLabel: "KVM / Virt-Manager", State: state, RawState: raw})
			}
		}()
	}

	if vbox != "" {
		wg.Add(1)
		go func() {
			defer wg.Done()
			all, ok := run(8*time.Second, vbox, "list", "vms")
			if !ok {
				return
			}
			running := map[string]bool{}
			if r, ok := run(8*time.Second, vbox, "list", "runningvms"); ok {
				for _, line := range strings.Split(r, "\n") {
					if m := vboxLineRe.FindStringSubmatch(strings.TrimSpace(line)); m != nil {
						running[m[2]] = true
					}
				}
			}
			for _, line := range strings.Split(all, "\n") {
				m := vboxLineRe.FindStringSubmatch(strings.TrimSpace(line))
				if m == nil {
					continue
				}
				st, raw := "stopped", "poweroff"
				if running[m[2]] {
					st, raw = "running", "running"
				}
				add(VMItem{ID: m[2], Name: m[1], Provider: "virtualbox", ProviderLabel: "Oracle VirtualBox", State: st, RawState: raw})
			}
		}()
	}

	if res.Providers["vmware"] {
		wg.Add(1)
		go func() {
			defer wg.Done()
			out, ok := run(8*time.Second, "vmrun", "list")
			if !ok {
				return
			}
			// vmrun only lists running VMs: "Total running VMs: N" then .vmx paths.
			for i, line := range strings.Split(out, "\n") {
				p := strings.TrimSpace(line)
				if i == 0 || p == "" {
					continue
				}
				name := strings.TrimSuffix(filepath.Base(strings.ReplaceAll(p, "\\", "/")), ".vmx")
				add(VMItem{ID: p, Name: name, Provider: "vmware", ProviderLabel: "VMware", State: "running", RawState: "running"})
			}
		}()
	}
	wg.Wait()
	return res
}

func ControlVM(provider, id, action string) (string, error) {
	if id == "" || strings.HasPrefix(id, "-") || !safeVMRe.MatchString(id) {
		return "", errors.New("invalid VM identifier")
	}
	if action != "start" && action != "stop" && action != "reboot" {
		return "", fmt.Errorf("unsupported VM action %q", action)
	}
	var name string
	var args []string
	switch provider {
	case "kvm":
		verb := map[string]string{"start": "start", "stop": "shutdown", "reboot": "reboot"}[action]
		name, args = "virsh", []string{"-c", "qemu:///system", verb, id}
	case "virtualbox":
		name = vboxBinary()
		if name == "" {
			return "", errors.New("VBoxManage not found")
		}
		switch action {
		case "start":
			args = []string{"startvm", id, "--type", "headless"}
		case "reboot":
			args = []string{"controlvm", id, "reset"}
		default:
			args = []string{"controlvm", id, "acpipowerbutton"}
		}
	case "vmware":
		name = "vmrun"
		switch action {
		case "start":
			args = []string{"start", id, "nogui"}
		case "reboot":
			args = []string{"reset", id, "soft"}
		default:
			args = []string{"stop", id, "soft"}
		}
	default:
		return "", fmt.Errorf("unsupported provider %q", provider)
	}
	out, ok := run(30*time.Second, name, args...)
	if !ok {
		return "", errors.New(out)
	}
	if out == "" {
		out = fmt.Sprintf("%s VM '%s' -> %s triggered.", strings.ToUpper(provider), id, action)
	}
	return out, nil
}

func ListContainers() ContainerList {
	if !hasBinary("docker") {
		return ContainerList{Error: strPtr("Docker CLI not found on this host."), Containers: []ContainerItem{}}
	}
	out, ok := run(10*time.Second, "docker", "ps", "-a", "--format", "{{json .}}")
	if !ok {
		if out == "" {
			out = "Cannot connect to the Docker daemon."
		}
		return ContainerList{Installed: true, Error: strPtr(out), Containers: []ContainerItem{}}
	}
	list := ContainerList{Installed: true, Containers: []ContainerItem{}}
	for _, line := range strings.Split(out, "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var o struct{ ID, Names, Image, State, Status, Ports string }
		if json.Unmarshal([]byte(line), &o) != nil {
			continue
		}
		list.Containers = append(list.Containers, ContainerItem{
			ID: o.ID, Name: o.Names, Image: o.Image, State: strings.ToLower(o.State), Status: o.Status, Ports: o.Ports,
		})
	}
	return list
}

func ControlContainer(id, action string) (string, error) {
	if !safeDockerRe.MatchString(id) {
		return "", errors.New("invalid container ID or name")
	}
	var args []string
	switch action {
	case "logs":
		args = []string{"logs", "--tail", "120", id}
	case "start", "stop", "restart":
		args = []string{action, id}
	default:
		return "", fmt.Errorf("unsupported container action %q", action)
	}
	out, ok := run(30*time.Second, "docker", args...)
	if !ok {
		return "", errors.New(out)
	}
	if action == "logs" {
		if out == "" {
			out = "(no logs)"
		}
		return out, nil
	}
	return fmt.Sprintf("Container '%s' -> %s OK", id, action), nil
}

func formatAge(iso string) string {
	t, err := time.Parse(time.RFC3339, iso)
	if err != nil {
		return "N/A"
	}
	s := int64(time.Since(t).Seconds())
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm", s/60)
	case s < 86400:
		return fmt.Sprintf("%dh", s/3600)
	}
	return fmt.Sprintf("%dd", s/86400)
}

func ListPods() PodList {
	if !hasBinary("kubectl") {
		return PodList{Error: strPtr("kubectl not found on this host."), Pods: []PodItem{}}
	}
	out, ok := run(15*time.Second, "kubectl", "get", "pods", "-A", "-o", "json")
	if !ok {
		return PodList{Installed: true, Error: strPtr(out), Pods: []PodItem{}}
	}
	var parsed struct {
		Items []struct {
			Metadata struct {
				Name, Namespace   string
				CreationTimestamp string `json:"creationTimestamp"`
			} `json:"metadata"`
			Spec struct {
				NodeName   string     `json:"nodeName"`
				Containers []struct{} `json:"containers"`
			} `json:"spec"`
			Status struct {
				Phase             string `json:"phase"`
				ContainerStatuses []struct {
					Ready        bool `json:"ready"`
					RestartCount int  `json:"restartCount"`
				} `json:"containerStatuses"`
			} `json:"status"`
		} `json:"items"`
	}
	if err := json.Unmarshal([]byte(out), &parsed); err != nil {
		return PodList{Installed: true, Error: strPtr("Failed to parse kubectl output: " + err.Error()), Pods: []PodItem{}}
	}
	list := PodList{Installed: true, Pods: []PodItem{}}
	for _, p := range parsed.Items {
		ready, restarts := 0, 0
		for _, s := range p.Status.ContainerStatuses {
			if s.Ready {
				ready++
			}
			restarts += s.RestartCount
		}
		total := len(p.Spec.Containers)
		if total == 0 {
			total = len(p.Status.ContainerStatuses)
		}
		node := p.Spec.NodeName
		if node == "" {
			node = "unscheduled"
		}
		phase := p.Status.Phase
		if phase == "" {
			phase = "Unknown"
		}
		list.Pods = append(list.Pods, PodItem{
			Name: p.Metadata.Name, Namespace: p.Metadata.Namespace, Phase: phase,
			Ready: fmt.Sprintf("%d/%d", ready, total), Restarts: restarts, Node: node,
			Age: formatAge(p.Metadata.CreationTimestamp),
		})
	}
	return list
}

func ControlPod(namespace, name, action string) (string, error) {
	if !safeK8sRe.MatchString(namespace) {
		return "", errors.New("invalid namespace")
	}
	if !safeK8sRe.MatchString(name) {
		return "", errors.New("invalid pod name")
	}
	var args []string
	switch action {
	case "logs":
		args = []string{"logs", "-n", namespace, name, "--tail=120", "--all-containers=true"}
	case "restart":
		// Deleting a pod managed by a Deployment/StatefulSet makes it restart.
		args = []string{"delete", "pod", "-n", namespace, name, "--wait=false"}
	default:
		return "", fmt.Errorf("unsupported pod action %q", action)
	}
	out, ok := run(30*time.Second, "kubectl", args...)
	if !ok {
		return "", errors.New(out)
	}
	if out == "" {
		out = fmt.Sprintf("Pod '%s/%s' -> %s OK", namespace, name, action)
	}
	return out, nil
}
