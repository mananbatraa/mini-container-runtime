package integration

import (
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
)

func cgroupPath(id string) string {
	mgr, err := cgroups.NewManager(os.Getenv("MCR_CGROUP_ROOT"), "mcr")
	if err != nil {
		return ""
	}
	return mgr.Path(id)
}

func TestCgroupNamespace(t *testing.T) {
	requireRoot(t)
	// With a cgroup namespace the container sees itself at the root.
	if got := mustProbe(t, nil, "cat", "/proc/self/cgroup"); !containsLine(got, "0::/") {
		t.Fatalf("/proc/self/cgroup = %q", got)
	}
}

func TestCgroupLimitsApplied(t *testing.T) {
	requireCgroups(t)
	flags := []string{"-m", "64m", "--cpus", "0.5", "--pids-limit", "20"}
	for file, want := range map[string]string{
		"memory.max": "67108864", "cpu.max": "50000 100000", "pids.max": "20",
	} {
		if got := mustProbe(t, flags, "cat", "/sys/fs/cgroup/"+file); got != want {
			t.Errorf("%s inside the container = %q, want %q", file, got, want)
		}
	}
	// And from the host, while it runs.
	r := mcr(t, append(append([]string{"run", "-d", "--name", "limited"}, flags...), probeRef, "/bin/probe", "sleep", "30")...)
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	defer mcr(t, "rm", "-f", "limited")
	id := strings.TrimSpace(r.stdout)
	b, err := os.ReadFile(filepath.Join(cgroupPath(id), "memory.max"))
	if err != nil || strings.TrimSpace(string(b)) != "67108864" {
		t.Fatalf("host memory.max = %q, %v", b, err)
	}
	procs, _ := os.ReadFile(filepath.Join(cgroupPath(id), "cgroup.procs"))
	if want := inspect(t, "limited").State.Pid; !containsLine(string(procs), itoa(want)) {
		t.Fatalf("init pid %d not in cgroup.procs %q", want, procs)
	}
	if in := inspect(t, "limited"); in.Cgroup == nil || in.Cgroup.MemoryMax != 64<<20 {
		t.Fatalf("inspect cgroup stats: %+v", in.Cgroup)
	}
}

func TestPidsLimitEnforced(t *testing.T) {
	requireCgroups(t)
	// The probe is a Go program, and each runtime thread is a pid: with
	// one P it starts with few enough threads to stay under the limit
	// itself (on a 4-CPU runner it once needed 6 just to start).
	got := mustProbe(t, []string{"--pids-limit", "5", "-e", "GOMAXPROCS=1"}, "spawn", "20")
	if !strings.HasPrefix(got, "spawned=") || strings.HasSuffix(got, "failed=0") {
		t.Fatalf("spawn under pids.max=5: %q (want some failures)", got)
	}
	if got := mustProbe(t, nil, "spawn", "20"); got != "spawned=20 failed=0" {
		t.Fatalf("spawn without limit: %q", got)
	}
}

func TestMemoryLimitOOMKill(t *testing.T) {
	requireCgroups(t)
	r := mcr(t, "run", "--name", "hog", "-m", "32m", probeRef, "/bin/probe", "alloc", "256")
	defer mcr(t, "rm", "-f", "hog")
	if r.code != 137 {
		t.Fatalf("allocating 256 MiB under a 32 MiB limit: exit %d, want 137 (%+v)", r.code, r)
	}
	if in := inspect(t, "hog"); !in.State.OOMKilled {
		t.Fatalf("oomKilled not recorded: %+v", in.State)
	}
	if ps := mcr(t, "ps", "-a").stdout; !strings.Contains(ps, "OOM killed") {
		t.Fatalf("ps -a does not show the OOM kill:\n%s", ps)
	}
	if got := mustProbe(t, []string{"-m", "128m"}, "alloc", "32"); got != "allocated 32 MiB" {
		t.Fatalf("allocation within the limit: %q", got)
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestExecRunsInTheContainersCgroup(t *testing.T) {
	requireCgroups(t)
	startSleeper(t, "excg", "--pids-limit", "64", "-m", "64m")
	// Inside the cgroup namespace the container's cgroup is the root.
	if got := mustExec(t, "excg", nil, "cgroup"); got != "0::/" {
		t.Errorf("/proc/self/cgroup = %q", got)
	}
	// The command is limited like the container: helper + command are
	// counted in its pids.current while it runs.
	id := inspect(t, "excg").ID
	cmd := exec.Command(mcrBin, "exec", "excg", "/bin/probe", "sleep", "30")
	cmd.Env = mcrEnv()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = cmd.Process.Kill(); _ = cmd.Wait() }()
	waitFor(t, "3 processes in the container's cgroup", func() bool {
		b, _ := os.ReadFile(filepath.Join(cgroupPath(id), "cgroup.procs"))
		return len(strings.Fields(string(b))) == 3 // init, helper, command
	})
	if got := mustExec(t, "excg", nil, "spawn", "80"); strings.HasSuffix(got, "failed=0") {
		t.Errorf("exec escaped the pids limit: %q", got)
	}
}
