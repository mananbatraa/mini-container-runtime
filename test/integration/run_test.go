package integration

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultCommandAndExitCode(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "--rm", probeRef)
	if r.code != 0 || strings.TrimSpace(r.stdout) != "default-cmd" {
		t.Fatalf("default cmd: %+v", r)
	}
	if r := runProbe(t, nil, "exit", "7"); r.code != 7 {
		t.Fatalf("exit code = %d, want 7 (%+v)", r.code, r)
	}
}

func TestPIDNamespace(t *testing.T) {
	requireRoot(t)
	if got := mustProbe(t, nil, "pid"); got != "1" {
		t.Fatalf("container init pid = %s, want 1", got)
	}
	// Only the probe itself is visible in the container's /proc.
	if got := mustProbe(t, nil, "procs"); got != "1" {
		t.Fatalf("visible processes = %s, want 1", got)
	}
}

func TestUTSNamespace(t *testing.T) {
	requireRoot(t)
	before, _ := os.Hostname()
	if got := mustProbe(t, []string{"--hostname", "boxy"}, "hostname"); got != "boxy" {
		t.Fatalf("hostname = %q", got)
	}
	if after, _ := os.Hostname(); after != before {
		t.Fatalf("host hostname changed from %q to %q", before, after)
	}
}

func TestRootfsAndMountNamespace(t *testing.T) {
	requireRoot(t)
	if got := mustProbe(t, nil, "cat", "/etc/os-release"); got != "ID=probe" {
		t.Fatalf("os-release = %q", got)
	}
	// A host-only path is not visible: we are inside the image.
	if r := runProbe(t, nil, "exists", mcrBin); r.code != 1 {
		t.Fatalf("host binary visible inside the container: %+v", r)
	}
	// Mounts made inside never show up on the host.
	mounts := mustProbe(t, nil, "mountpoints")
	for _, want := range []string{"/", "/proc", "/dev", "/dev/pts", "/sys"} {
		if !containsLine(mounts, want) {
			t.Errorf("container mount %s missing from:\n%s", want, mounts)
		}
	}
	host, _ := os.ReadFile("/proc/self/mountinfo")
	if strings.Contains(string(host), stateRoot) {
		t.Fatalf("container mounts leaked to the host:\n%s", host)
	}
}

func TestDevAndMaskedPaths(t *testing.T) {
	requireRoot(t)
	devs := mustProbe(t, nil, "ls", "/dev")
	for _, d := range []string{"null", "zero", "urandom", "tty", "pts", "shm", "ptmx", "fd"} {
		if !strings.Contains(" "+devs+" ", " "+d+" ") {
			t.Errorf("/dev/%s missing: %s", d, devs)
		}
	}
	if got := mustProbe(t, nil, "write", "/dev/null", "x"); got != "written" {
		t.Fatal(got)
	}
	checked := 0
	for _, p := range []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/proc/sched_debug"} {
		if _, err := os.Stat(p); err != nil {
			continue // this kernel doesn't have it
		}
		checked++
		if got := mustProbe(t, nil, "cat", p); got != "" {
			t.Errorf("%s not masked: %d bytes", p, len(got))
		}
	}
	if checked == 0 {
		t.Log("no maskable /proc files on this kernel")
	}
	if r := runProbe(t, nil, "write", "/proc/sys/kernel/hostname", "pwned"); r.code == 0 {
		t.Fatal("/proc/sys is writable")
	}
}

func TestNetworkNamespace(t *testing.T) {
	requireRoot(t)
	if got := mustProbe(t, nil, "netifs"); got != "lo up" {
		t.Fatalf("default network: interfaces = %q, want only loopback, up", got)
	}
	host := mustProbe(t, []string{"--net", "host"}, "netifs")
	if !strings.Contains(host, "lo up") || len(strings.Split(host, "\n")) < 2 {
		t.Fatalf("--net host should show the host's interfaces, got %q", host)
	}
	// /sys is the host's there; the container's own cgroup2 must still mount
	// over the host's cgroupfs (regression: EBUSY with a recursive bind).
	if got := mustProbe(t, []string{"--net", "host"}, "ls", "/sys/fs/cgroup"); !strings.Contains(got, "cgroup.procs") {
		t.Fatalf("/sys/fs/cgroup with --net host: %q", got)
	}
	if r := runProbe(t, []string{"--net", "host"}, "write", "/sys/kernel/uevent_helper", "x"); r.code == 0 {
		t.Fatal("host /sys is writable from a --net host container")
	}
}

func TestLayersAndWhiteouts(t *testing.T) {
	requireRoot(t)
	if got := mustProbe(t, nil, "cat", "/etc/layer2"); got != "two" {
		t.Fatalf("layer 2 missing: %q", got)
	}
	if r := runProbe(t, nil, "exists", "/doomed"); r.code != 1 {
		t.Fatal("file deleted by a whiteout in layer 3 is visible")
	}
	if got := mustProbe(t, nil, "ls", "/opaque"); got != "new" {
		t.Fatalf("opaque dir = %q, want only layer 3's entry", got)
	}
}

func TestOverlayIsolation(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "--name", "writer", probeRef, "/bin/probe", "write", "/etc/os-release", "ID=changed")
	if r.code != 0 {
		t.Fatalf("writer: %+v", r)
	}
	defer mcr(t, "rm", "writer")
	// A second container from the same image sees the pristine file.
	if got := mustProbe(t, nil, "cat", "/etc/os-release"); got != "ID=probe" {
		t.Fatalf("write leaked into the image: %q", got)
	}
	// The change lives in the first container's upper dir only.
	id := inspect(t, "writer").ID
	b, err := os.ReadFile(filepath.Join(stateRoot, "containers", id, "upper/etc/os-release"))
	if err != nil || string(b) != "ID=changed" {
		t.Fatalf("upper dir content = %q, %v", b, err)
	}
}

func TestImageConfigAndOverrides(t *testing.T) {
	requireRoot(t)
	env := mustProbe(t, []string{"-e", "USER_VAR=set", "-e", "IMAGE_VAR=overridden"}, "env")
	for _, want := range []string{"IMAGE_VAR=overridden", "USER_VAR=set", "PATH=/bin", "HOME=/root"} {
		if !containsLine(env, want) {
			t.Errorf("env missing %s:\n%s", want, env)
		}
	}
	if got := mustProbe(t, nil, "pwd"); got != "/work" {
		t.Fatalf("WorkingDir from image: %q", got)
	}
	if got := mustProbe(t, []string{"-w", "/tmp/elsewhere"}, "pwd"); got != "/tmp/elsewhere" {
		t.Fatalf("-w override: %q", got)
	}
	if got := mustProbe(t, nil, "id"); got != "uid=0 gid=0 groups=[]" {
		t.Fatalf("default user: %q", got)
	}
	if got := mustProbe(t, []string{"-u", "app"}, "id"); got != "uid=1000 gid=1000 groups=[2000]" {
		t.Fatalf("-u app: %q", got)
	}
	if got := mustProbe(t, []string{"-u", "4242:4243"}, "id"); got != "uid=4242 gid=4243 groups=[]" {
		t.Fatalf("-u numeric: %q", got)
	}
	if got := mustProbe(t, []string{"-u", "app"}, "env"); !containsLine(got, "HOME=/home/app") {
		t.Fatalf("HOME for app: %s", got)
	}
	r := mcr(t, "run", "--rm", "--entrypoint", "/bin/probe", probeRef, "echo", "via-entrypoint")
	if strings.TrimSpace(r.stdout) != "via-entrypoint" {
		t.Fatalf("--entrypoint: %+v", r)
	}
}

func TestReadOnlyRootfsAndBindMounts(t *testing.T) {
	requireRoot(t)
	if r := runProbe(t, []string{"--read-only"}, "write", "/etc/x", "y"); r.code == 0 {
		t.Fatal("--read-only rootfs was writable")
	}
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "in.txt"), []byte("from host"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := mustProbe(t, []string{"-v", dir + ":/data"}, "cat", "/data/in.txt"); got != "from host" {
		t.Fatalf("bind mount read: %q", got)
	}
	mustProbe(t, []string{"-v", dir + ":/data"}, "write", "/data/out.txt", "from container")
	if b, _ := os.ReadFile(filepath.Join(dir, "out.txt")); string(b) != "from container" {
		t.Fatalf("bind mount write: %q", b)
	}
	if r := runProbe(t, []string{"-v", dir + ":/data:ro"}, "write", "/data/ro.txt", "x"); r.code == 0 {
		t.Fatal(":ro bind mount was writable")
	}
}

func TestInitErrorsAreReported(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "--rm", probeRef, "/bin/does-not-exist")
	if r.code != 127 || !strings.Contains(r.stderr, "exec") {
		t.Fatalf("missing binary: %+v", r)
	}
	r = mcr(t, "run", "--rm", "-u", "nobody-such", probeRef)
	if r.code != 127 || !strings.Contains(r.stderr, "unable to find user") {
		t.Fatalf("missing user: %+v", r)
	}
	// The failed containers were cleaned up by --rm.
	if out := mcr(t, "ps", "-a", "-q").stdout; strings.TrimSpace(out) != "" {
		t.Fatalf("containers left after failed --rm runs: %q", out)
	}
	r = mcr(t, "run", "--rm", reg.Host()+"/test/missing:latest")
	if r.code != 125 || !strings.Contains(r.stderr, "not found") {
		t.Fatalf("missing image: %+v", r)
	}
}

type inspected struct {
	ID            string `json:"id"`
	Name          string `json:"name"`
	DisplayStatus string `json:"displayStatus"`
	Init          bool   `json:"init"`
	State         struct {
		Status     string `json:"status"`
		Pid        int    `json:"pid"`
		MonitorPid int    `json:"monitorPid"`
		ExitCode   int    `json:"exitCode"`
		OOMKilled  bool   `json:"oomKilled"`
		Network    *struct {
			IP       string `json:"ip"`
			Gateway  string `json:"gateway"`
			MAC      string `json:"mac"`
			HostVeth string `json:"hostVeth"`
			Ports    []struct {
				HostIP        string `json:"hostIP"`
				HostPort      int    `json:"hostPort"`
				ContainerPort int    `json:"containerPort"`
				Proto         string `json:"proto"`
			} `json:"ports"`
		} `json:"network"`
	} `json:"state"`
	Cgroup *struct {
		MemoryMax   int64 `json:"memoryMax"`
		PidsCurrent int64 `json:"pidsCurrent"`
	} `json:"cgroup"`
}

func inspect(t *testing.T, name string) inspected {
	t.Helper()
	r := mcr(t, "inspect", name)
	if r.code != 0 {
		t.Fatalf("inspect %s: %+v", name, r)
	}
	var out inspected
	if err := json.Unmarshal([]byte(r.stdout), &out); err != nil {
		t.Fatalf("inspect JSON: %v\n%s", err, r.stdout)
	}
	return out
}

func containsLine(s, line string) bool {
	for _, l := range strings.Split(s, "\n") {
		if strings.TrimSpace(l) == line {
			return true
		}
	}
	return false
}
