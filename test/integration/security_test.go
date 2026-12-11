package integration

import (
	"strings"
	"testing"
)

// Docker's default bounding set (CHOWN, DAC_OVERRIDE, FOWNER, FSETID, KILL,
// SETGID, SETUID, SETPCAP, NET_BIND_SERVICE, NET_RAW, SYS_CHROOT, MKNOD,
// AUDIT_WRITE, SETFCAP).
const dockerDefaultCaps = "00000000a80425fb"

func statusFields(t *testing.T, flags []string, keys ...string) map[string]string {
	t.Helper()
	out := mustProbe(t, flags, append([]string{"status"}, keys...)...)
	m := map[string]string{}
	for _, line := range strings.Split(out, "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			m[k] = v
		}
	}
	return m
}

func TestDefaultCapabilitiesAndSeccomp(t *testing.T) {
	requireRoot(t)
	st := statusFields(t, nil, "CapBnd", "CapEff", "CapInh", "CapAmb", "Seccomp", "NoNewPrivs")
	want := map[string]string{
		"CapBnd": dockerDefaultCaps, "CapEff": dockerDefaultCaps, "CapInh": "0000000000000000",
		"CapAmb": "0000000000000000", "Seccomp": "2", "NoNewPrivs": "0",
	}
	for k, v := range want {
		if st[k] != v {
			t.Errorf("%s = %q, want %q", k, st[k], v)
		}
	}
	// A non-root user keeps the bounding set but has no effective capabilities.
	st = statusFields(t, []string{"-u", "app"}, "CapBnd", "CapEff")
	if st["CapBnd"] != dockerDefaultCaps || st["CapEff"] != "0000000000000000" {
		t.Errorf("as app: %v", st)
	}
	// Root inside can still chown (CAP_CHOWN is in the default set).
	if got := mustProbe(t, nil, "chown", "/tmp"); got != "ok" {
		t.Errorf("chown as root = %s", got)
	}
}

func TestSeccompBlocksMountsAndNamespaces(t *testing.T) {
	requireRoot(t)
	for _, probe := range [][]string{{"mount-tmpfs", "/mnt"}, {"unshare-uts"}} {
		if got := mustProbe(t, nil, probe...); got != "EPERM" {
			t.Errorf("%v = %s, want EPERM", probe, got)
		}
		// CAP_SYS_ADMIN lifts the filter rule (as in Docker's profile), and
		// the kernel then allows it inside the container's own namespaces.
		if got := mustProbe(t, []string{"--cap-add", "SYS_ADMIN"}, probe...); got != "ok" {
			t.Errorf("%v with SYS_ADMIN = %s, want ok", probe, got)
		}
	}
	// Without the capability, unconfined seccomp leaves the kernel's own
	// check: still EPERM, but now from the missing capability.
	if got := mustProbe(t, []string{"--security-opt", "seccomp=unconfined"}, "mount-tmpfs", "/mnt"); got != "EPERM" {
		t.Errorf("unconfined mount without SYS_ADMIN = %s", got)
	}
	st := statusFields(t, []string{"--security-opt", "seccomp=unconfined"}, "Seccomp")
	if st["Seccomp"] != "0" {
		t.Errorf("unconfined Seccomp = %q", st["Seccomp"])
	}
}

func TestCapabilityFlags(t *testing.T) {
	requireRoot(t)
	st := statusFields(t, []string{"--cap-drop", "ALL"}, "CapBnd", "CapEff")
	if st["CapBnd"] != "0000000000000000" || st["CapEff"] != "0000000000000000" {
		t.Errorf("--cap-drop ALL: %v", st)
	}
	if got := mustProbe(t, []string{"--cap-drop", "CHOWN"}, "chown", "/tmp"); got != "EPERM" {
		t.Errorf("chown without CAP_CHOWN = %s", got)
	}
	st = statusFields(t, []string{"--cap-drop", "ALL", "--cap-add", "NET_BIND_SERVICE,KILL"}, "CapBnd")
	if st["CapBnd"] != "0000000000000420" {
		t.Errorf("drop ALL add NET_BIND_SERVICE,KILL: CapBnd = %s", st["CapBnd"])
	}
	st = statusFields(t, []string{"--security-opt", "no-new-privileges"}, "NoNewPrivs")
	if st["NoNewPrivs"] != "1" {
		t.Errorf("no-new-privileges: %v", st)
	}
	if r := runProbe(t, []string{"--cap-add", "CAP_TELEPORT"}, "echo"); r.code != 2 || !strings.Contains(r.stderr, "unknown capability") {
		t.Errorf("unknown capability: %+v", r)
	}
}

func TestPrivileged(t *testing.T) {
	requireRoot(t)
	host := hostStatus(t, "CapBnd")
	st := statusFields(t, []string{"--privileged"}, "CapBnd", "Seccomp")
	if st["CapBnd"] != host || st["Seccomp"] != "0" {
		t.Errorf("--privileged: %v (host CapBnd %s)", st, host)
	}
	if got := mustProbe(t, []string{"--privileged"}, "mount-tmpfs", "/mnt"); got != "ok" {
		t.Errorf("privileged mount = %s", got)
	}
}
