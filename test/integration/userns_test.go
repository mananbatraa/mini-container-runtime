package integration

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
)

const autoBase = 1 << 30 // userns.AutoBase

// firstMapLine parses the first line of a uid_map or gid_map.
func firstMapLine(t *testing.T, s string) [3]int {
	t.Helper()
	f := strings.Fields(s)
	if len(f) < 3 {
		t.Fatalf("map %q", s)
	}
	var out [3]int
	for i := range out {
		n, err := strconv.Atoi(f[i])
		if err != nil {
			t.Fatalf("map %q: %v", s, err)
		}
		out[i] = n
	}
	return out
}

func hostIDs(t *testing.T, pid int) (uid, gid string) {
	t.Helper()
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok {
			switch k {
			case "Uid":
				uid = strings.Fields(v)[0]
			case "Gid":
				gid = strings.Fields(v)[0]
			}
		}
	}
	return uid, gid
}

func TestUserNamespaceAuto(t *testing.T) {
	requireRoot(t)
	flags := []string{"--userns", "auto"}
	// Inside: root, with the auto block mapped for uids and gids.
	if got := mustProbe(t, flags, "id"); got != "uid=0 gid=0 groups=[]" {
		t.Errorf("id = %q", got)
	}
	for _, f := range []string{"/proc/self/uid_map", "/proc/self/gid_map"} {
		m := firstMapLine(t, mustProbe(t, flags, "cat", f))
		if m[0] != 0 || m[1] < autoBase || m[2] != 65536 {
			t.Errorf("%s = %v", f, m)
		}
	}
	// Image files are owned by the container's root and users, not nobody:
	// the layers are idmapped.
	if got := mustProbe(t, flags, "stat", "/etc/passwd"); got != "0 0" {
		t.Errorf("/etc/passwd owner = %q", got)
	}
	// The default security profile still applies inside.
	st := statusFields(t, flags, "CapBnd", "CapEff", "Seccomp")
	if st["CapBnd"] != dockerDefaultCaps || st["CapEff"] != dockerDefaultCaps || st["Seccomp"] != "2" {
		t.Errorf("security inside a user namespace: %v", st)
	}
	if got := mustProbe(t, flags, "mount-tmpfs", "/mnt/x"); got != "EPERM" {
		t.Errorf("mount = %q, want EPERM from seccomp", got)
	}
	// Root inside may chown to any mapped id (CAP_CHOWN in its namespace).
	if got := mustProbe(t, flags, "chown", "/etc/os-release"); got != "ok" {
		t.Errorf("chown = %q", got)
	}
}

func TestUserNamespaceHostView(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "uns1", "--userns", "auto")
	c := inspect(t, "uns1")
	m := firstMapLine(t, mustExec(t, "uns1", nil, "cat", "/proc/self/uid_map"))
	base := strconv.Itoa(m[1])
	// On the host the container's root is the unprivileged base uid.
	if uid, gid := hostIDs(t, c.State.Pid); uid != base || gid != base {
		t.Errorf("host ids of init = %s:%s, want %s:%s", uid, gid, base, base)
	}
	// A file root writes inside lands in the upper dir owned by that uid,
	// and the image layers on disk keep their real owners.
	mustExec(t, "uns1", nil, "write", "/created", "x")
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(stateRoot, "containers", c.ID, "upper", "created"), &st); err != nil {
		t.Fatal(err)
	}
	if strconv.Itoa(int(st.Uid)) != base {
		t.Errorf("upper file uid = %d, want %s", st.Uid, base)
	}
	// A second container gets a disjoint block.
	startSleeper(t, "uns2", "--userns", "auto")
	m2 := firstMapLine(t, mustExec(t, "uns2", nil, "cat", "/proc/self/uid_map"))
	if m2[1] < m[1]+m[2] && m[1] < m2[1]+m2[2] {
		t.Errorf("blocks overlap: %v and %v", m, m2)
	}
}

func TestUserNamespaceExec(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "unsx", "--userns", "auto", "--hostname", "unshost")
	initMap := mustExec(t, "unsx", nil, "cat", "/proc/1/uid_map")
	if got := mustExec(t, "unsx", nil, "cat", "/proc/self/uid_map"); got != initMap {
		t.Errorf("exec uid_map %q, init's %q", got, initMap)
	}
	// Same user namespace as init, not just the same mapping: the links
	// name the namespace by inode.
	if got := mustExec(t, "unsx", nil, "readlink", "/proc/self/ns/user"); got != mustExec(t, "unsx", nil, "readlink", "/proc/1/ns/user") {
		t.Errorf("exec user namespace %s differs from init's", got)
	}
	if got := mustExec(t, "unsx", nil, "hostname"); got != "unshost" {
		t.Errorf("hostname = %q", got)
	}
	if got := mustExec(t, "unsx", nil, "pid"); got == "1" {
		t.Errorf("exec runs as pid %s", got)
	}
	if got := mustExec(t, "unsx", nil, "id"); got != "uid=0 gid=0 groups=[]" {
		t.Errorf("exec id = %q", got)
	}
	if got := mustExec(t, "unsx", []string{"-u", "app"}, "id"); got != "uid=1000 gid=1000 groups=[2000]" {
		t.Errorf("exec -u app id = %q", got)
	}
	st := map[string]string{}
	for _, line := range strings.Split(mustExec(t, "unsx", nil, "status", "CapBnd", "Seccomp"), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			st[k] = v
		}
	}
	if st["CapBnd"] != dockerDefaultCaps || st["Seccomp"] != "2" {
		t.Errorf("exec security: %v", st)
	}
	if r := execProbe(t, "unsx", nil, "exit", "9"); r.code != 9 {
		t.Errorf("exit code %d", r.code)
	}
	// The exec'd process sees the container's own files.
	mustExec(t, "unsx", nil, "write", "/tmp/from-exec", "hi")
	if got := mustExec(t, "unsx", nil, "stat", "/tmp/from-exec"); got != "0 0" {
		t.Errorf("owner of a file exec created = %q", got)
	}
}

func TestUserNamespaceRootIsNotHostRoot(t *testing.T) {
	requireRoot(t)
	// A host directory only host root may write to.
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// Ancestors of a t.TempDir() are 0700: let the container reach it.
	if err := os.Chmod(filepath.Dir(dir), 0o711); err != nil {
		t.Fatal(err)
	}
	vol := []string{"-v", dir + ":/host"}
	// Without a user namespace, container root is host root.
	if got := mustProbe(t, vol, "write", "/host/a", "x"); got != "written" {
		t.Fatalf("plain container: %q", got)
	}
	// With one, it is nobody to the host's files.
	r := runProbe(t, append([]string{"--userns", "auto"}, vol...), "write", "/host/b", "x")
	if r.code == 0 || !strings.Contains(r.stderr, "permission denied") {
		t.Errorf("remapped root wrote to a root-only host dir: %+v", r)
	}
	if got := mustProbe(t, append([]string{"--userns", "auto"}, vol...), "stat", "/host"); got != "65534 65534" {
		t.Errorf("unmapped owner shows as %q, want the overflow id", got)
	}
}

func TestUserNamespaceExplicitMapsAndReadOnly(t *testing.T) {
	requireRoot(t)
	flags := []string{"--uidmap", "0:2100000000:2000", "--gidmap", "0:2110000000:3000", "--read-only", "-w", "/"}
	if got := mustProbe(t, flags, "cat", "/proc/self/gid_map"); firstMapLine(t, got) != [3]int{0, 2110000000, 3000} {
		t.Errorf("gid_map = %q", got)
	}
	if got := mustProbe(t, append(flags, "-u", "app"), "stat", "/etc/passwd"); got != "0 0" {
		t.Errorf("owner = %q", got)
	}
	r := runProbe(t, flags, "write", "/newfile", "x")
	if r.code == 0 || !strings.Contains(r.stderr, "read-only file system") {
		t.Errorf("--read-only with a user namespace: %+v", r)
	}
	// Devices are the host's nodes, bound in.
	if got := mustProbe(t, flags, "write", "/dev/null", "x"); got != "written" {
		t.Errorf("/dev/null: %q", got)
	}
}

func TestUserNamespaceErrors(t *testing.T) {
	requireRoot(t)
	cases := map[string][]string{
		"host network": {"--userns", "auto", "--net", "host"},
		"no root":      {"--uidmap", "1:100000:10"},
		"both":         {"--userns", "auto", "--uidmap", "0:100000:10"},
		"bad mode":     {"--userns", "sometimes"},
	}
	for name, flags := range cases {
		if r := runProbe(t, flags, "echo"); r.code == 0 {
			t.Errorf("%s: run succeeded: %+v", name, r)
		}
	}
}

func TestUserNamespaceIDMappedVolume(t *testing.T) {
	requireRoot(t)
	dir := t.TempDir()
	writeOwned := func(name string, uid int) {
		t.Helper()
		p := filepath.Join(dir, name)
		if err := os.WriteFile(p, []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chown(p, uid, uid); err != nil {
			t.Fatal(err)
		}
	}
	writeOwned("rootfile", 0)
	writeOwned("userfile", 1000)
	userns := []string{"--userns", "auto"}
	vol := append(append([]string{}, userns...), "-v", dir+":/data:idmap")

	// Host owners show unchanged inside, though the container's ids are
	// remapped: host uid 0 is the container's root, host 1000 its 1000.
	if got := mustProbe(t, vol, "stat", "/data/rootfile"); got != "0 0" {
		t.Errorf("rootfile owner = %q, want 0 0", got)
	}
	if got := mustProbe(t, vol, "stat", "/data/userfile"); got != "1000 1000" {
		t.Errorf("userfile owner = %q, want 1000 1000", got)
	}
	if got := mustProbe(t, vol, "stat", "/data"); got != "0 0" {
		t.Errorf("/data owner = %q", got)
	}
	// What the container's root writes is stored as host root, so the
	// directory never needs chowning to the container's range.
	if got := mustProbe(t, vol, "write", "/data/created", "x"); got != "written" {
		t.Fatalf("write = %q", got)
	}
	var st syscall.Stat_t
	if err := syscall.Stat(filepath.Join(dir, "created"), &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 0 || st.Gid != 0 {
		t.Errorf("created on host as %d:%d, want 0:0", st.Uid, st.Gid)
	}
	// The host's tree fd is closed before the command runs: no fd but
	// the standard streams (pipes from the test) and what the Go runtime
	// keeps open itself (since Go 1.25 it reads cgroup cpu.max to size
	// GOMAXPROCS). A leaked tree shows as its mount point, /data.
	for _, line := range strings.Split(mustProbe(t, vol, "fds"), "\n") {
		fd, target, _ := strings.Cut(line, " ")
		runtimeFile := strings.HasPrefix(target, "/sys/fs/cgroup/") || strings.HasPrefix(target, "/dev/")
		if n, _ := strconv.Atoi(fd); n > 2 && (strings.HasPrefix(target, "/") && !runtimeFile || strings.Contains(target, dir)) {
			t.Errorf("fd %s open in the container: %q", fd, target)
		}
	}

	// So far the directory's ancestors were 0700 (t.TempDir): the host
	// clones the tree, so the remapped root never walks the host path.
	// A plain bind is resolved by init, which needs search permission.
	if err := os.Chmod(filepath.Dir(dir), 0o711); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	// The same directory without idmap: host root is unmapped (nobody)
	// and the remapped root may not write to it.
	plain := append(append([]string{}, userns...), "-v", dir+":/data")
	if got := mustProbe(t, plain, "stat", "/data/rootfile"); got != "65534 65534" {
		t.Errorf("plain rootfile owner = %q", got)
	}
	if r := runProbe(t, plain, "write", "/data/denied", "x"); r.code == 0 || !strings.Contains(r.stderr, "permission denied") {
		t.Errorf("plain write: %+v", r)
	}

	// ro,idmap: shifted and read-only.
	ro := append(append([]string{}, userns...), "-v", dir+":/data:ro,idmap")
	if got := mustProbe(t, ro, "stat", "/data/rootfile"); got != "0 0" {
		t.Errorf("ro rootfile owner = %q", got)
	}
	if r := runProbe(t, ro, "write", "/data/x", "x"); r.code == 0 || !strings.Contains(r.stderr, "read-only file system") {
		t.Errorf("ro write: %+v", r)
	}

	// A single file, onto a path the image doesn't have, next to a plain
	// mount and with explicit mappings.
	explicit := []string{"--uidmap", "0:2120000000:2000", "--gidmap", "0:2120000000:2000",
		"-v", dir + ":/plain:ro", "-v", filepath.Join(dir, "userfile") + ":/etc/app.conf:idmap"}
	if got := mustProbe(t, explicit, "stat", "/etc/app.conf"); got != "1000 1000" {
		t.Errorf("file mount owner = %q", got)
	}
	if got := mustProbe(t, explicit, "cat", "/etc/app.conf"); got != "userfile" {
		t.Errorf("file mount content = %q", got)
	}

	// idmap needs a user namespace.
	r := runProbe(t, []string{"-v", dir + ":/data:idmap"}, "echo")
	if r.code == 0 || !strings.Contains(r.stderr, "idmap needs a user namespace") {
		t.Errorf("idmap without userns: %+v", r)
	}
}
