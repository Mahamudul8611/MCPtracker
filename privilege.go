package main

// G12: membership of these groups (or running as root) is root-equivalent on
// the host. When the process has it, "shell:" schedules stay blocked unless
// ALLOW_SHELL_WITH_PRIVILEGED_GROUPS=1 says the operator accepts that.

import (
	"os"
	"os/user"
	"strconv"
)

var privilegedGroupNames = map[string]bool{"docker": true, "libvirt": true, "root": true, "wheel": true, "sudo": true, "admin": true}

// privilegedMembership lists why this process is root-equivalent, if it is.
// It is a variable so tests can replace it.
var privilegedMembership = func() []string {
	var out []string
	if os.Geteuid() == 0 {
		out = append(out, "running as root")
	}
	gids, err := os.Getgroups()
	if err != nil {
		return out
	}
	for _, gid := range gids {
		if g, err := user.LookupGroupId(strconv.Itoa(gid)); err == nil && privilegedGroupNames[g.Name] {
			out = append(out, "group "+g.Name)
		}
	}
	return out
}
