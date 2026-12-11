// Package security confines a container's processes the way Docker's
// defaults do: a reduced capability bounding set, an optional
// no_new_privs bit and a seccomp-BPF filter that refuses the syscalls a
// container has no business making (kernel modules, kexec, keyrings, new
// mount or namespace operations without CAP_SYS_ADMIN, ...).
package security

import (
	"fmt"
	"sort"
	"strings"
)

// capNames are the Linux capabilities by number (linux/capability.h).
var capNames = [...]string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_DAC_READ_SEARCH", "CAP_FOWNER", "CAP_FSETID",
	"CAP_KILL", "CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_LINUX_IMMUTABLE",
	"CAP_NET_BIND_SERVICE", "CAP_NET_BROADCAST", "CAP_NET_ADMIN", "CAP_NET_RAW", "CAP_IPC_LOCK",
	"CAP_IPC_OWNER", "CAP_SYS_MODULE", "CAP_SYS_RAWIO", "CAP_SYS_CHROOT", "CAP_SYS_PTRACE",
	"CAP_SYS_PACCT", "CAP_SYS_ADMIN", "CAP_SYS_BOOT", "CAP_SYS_NICE", "CAP_SYS_RESOURCE",
	"CAP_SYS_TIME", "CAP_SYS_TTY_CONFIG", "CAP_MKNOD", "CAP_LEASE", "CAP_AUDIT_WRITE",
	"CAP_AUDIT_CONTROL", "CAP_SETFCAP", "CAP_MAC_OVERRIDE", "CAP_MAC_ADMIN", "CAP_SYSLOG",
	"CAP_WAKE_ALARM", "CAP_BLOCK_SUSPEND", "CAP_AUDIT_READ", "CAP_PERFMON", "CAP_BPF",
	"CAP_CHECKPOINT_RESTORE",
}

// DefaultCapabilities is Docker's default set: enough for a typical
// image's root user (chown files, bind low ports, switch user) without
// administering the host.
var DefaultCapabilities = []string{
	"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FSETID", "CAP_FOWNER", "CAP_MKNOD",
	"CAP_NET_RAW", "CAP_SETGID", "CAP_SETUID", "CAP_SETFCAP", "CAP_SETPCAP",
	"CAP_NET_BIND_SERVICE", "CAP_SYS_CHROOT", "CAP_KILL", "CAP_AUDIT_WRITE",
}

// AllCapabilities returns every capability this package knows.
func AllCapabilities() []string { return append([]string{}, capNames[:]...) }

// CapNumber returns a capability's number. It accepts "CAP_NET_ADMIN",
// "NET_ADMIN" and "net_admin".
func CapNumber(name string) (int, error) {
	n := strings.ToUpper(strings.TrimSpace(name))
	if !strings.HasPrefix(n, "CAP_") {
		n = "CAP_" + n
	}
	for i, c := range capNames {
		if c == n {
			return i, nil
		}
	}
	return 0, fmt.Errorf("unknown capability %q", name)
}

// CapMask turns capability names into a bit mask.
func CapMask(names []string) (uint64, error) {
	var m uint64
	for _, n := range names {
		i, err := CapNumber(n)
		if err != nil {
			return 0, err
		}
		m |= 1 << uint(i)
	}
	return m, nil
}

// ResolveCapabilities applies --cap-add and --cap-drop to the default set,
// with Docker's semantics: "ALL" in drop starts from nothing, "ALL" in add
// grants everything, and otherwise a drop wins over an add of the same
// capability. The result is canonical (CAP_ prefix) and sorted by number,
// and never nil, so "dropped everything" is distinguishable from "unset".
func ResolveCapabilities(add, drop []string) ([]string, error) {
	isAll := func(s string) bool { return strings.EqualFold(strings.TrimSpace(s), "ALL") }
	set := map[int]bool{}
	dropAll, addAll := false, false
	for _, d := range drop {
		dropAll = dropAll || isAll(d)
	}
	for _, a := range add {
		addAll = addAll || isAll(a)
	}
	switch {
	case addAll:
		for i := range capNames {
			set[i] = true
		}
	case !dropAll:
		for _, c := range DefaultCapabilities {
			i, _ := CapNumber(c)
			set[i] = true
		}
	}
	for _, a := range add {
		if isAll(a) {
			continue
		}
		i, err := CapNumber(a)
		if err != nil {
			return nil, err
		}
		set[i] = true
	}
	for _, d := range drop {
		if isAll(d) {
			if addAll {
				return nil, fmt.Errorf("--cap-add ALL and --cap-drop ALL contradict each other")
			}
			continue
		}
		i, err := CapNumber(d)
		if err != nil {
			return nil, err
		}
		delete(set, i)
	}
	nums := make([]int, 0, len(set))
	for i := range set {
		nums = append(nums, i)
	}
	sort.Ints(nums)
	out := make([]string, 0, len(nums))
	for _, i := range nums {
		out = append(out, capNames[i])
	}
	return out, nil
}

// Profile is how a container's processes are confined. The zero value is
// Docker's default: default capabilities, seccomp on, no_new_privs off.
type Profile struct {
	// Capabilities is the bounding set. nil means DefaultCapabilities (state
	// written before this field existed); an empty slice means none.
	Capabilities []string `json:"capabilities"`
	// NoNewPrivileges sets PR_SET_NO_NEW_PRIVS, so setuid binaries and file
	// capabilities cannot raise privileges after exec.
	NoNewPrivileges bool `json:"noNewPrivileges,omitempty"`
	// SeccompUnconfined disables the syscall filter.
	SeccompUnconfined bool `json:"seccompUnconfined,omitempty"`
}

// EffectiveCapabilities resolves the nil default.
func (p Profile) EffectiveCapabilities() []string {
	if p.Capabilities == nil {
		return append([]string{}, DefaultCapabilities...)
	}
	return p.Capabilities
}

// Mask is the bounding set as a bit mask.
func (p Profile) Mask() (uint64, error) { return CapMask(p.EffectiveCapabilities()) }

// Validate checks the capability names.
func (p Profile) Validate() error {
	_, err := p.Mask()
	return err
}
