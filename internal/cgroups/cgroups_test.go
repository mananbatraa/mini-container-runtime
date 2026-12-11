package cgroups

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
)

func TestCPUsToQuota(t *testing.T) {
	for cpus, want := range map[float64]int64{0.5: 50_000, 1: 100_000, 2.25: 225_000, 0.01: 1000} {
		got, err := CPUsToQuota(cpus)
		if err != nil || got != want {
			t.Errorf("CPUsToQuota(%v) = %d, %v; want %d", cpus, got, err, want)
		}
	}
	for _, bad := range []float64{0, -1, 0.001} {
		if _, err := CPUsToQuota(bad); err == nil {
			t.Errorf("CPUsToQuota(%v) succeeded", bad)
		}
	}
}

func TestResourcesFiles(t *testing.T) {
	r := Resources{MemoryMax: 64 << 20, CPUQuota: 50_000, PidsMax: 32}
	want := map[string]string{
		"memory.max": "67108864", "memory.swap.max": "0",
		"cpu.max": "50000 100000", "pids.max": "32",
	}
	if got := r.Files(); !reflect.DeepEqual(got, want) {
		t.Fatalf("Files = %v", got)
	}
	if got := r.Controllers(); !reflect.DeepEqual(got, []string{"cpu", "memory", "pids"}) {
		t.Fatalf("Controllers = %v", got)
	}
	r = Resources{CPUQuota: 20_000, CPUPeriod: 50_000}
	if got := r.Files()["cpu.max"]; got != "20000 50000" {
		t.Fatalf("custom period: %q", got)
	}
	if len((Resources{}).Files()) != 0 || len((Resources{}).Controllers()) != 0 {
		t.Fatal("empty resources should write nothing")
	}
}

func TestResourcesValidate(t *testing.T) {
	for _, r := range []Resources{{MemoryMax: 1 << 20}, {PidsMax: -1}, {CPUPeriod: 10}} {
		if err := r.Validate(); err == nil {
			t.Errorf("Validate(%+v) succeeded", r)
		}
	}
	if err := (Resources{MemoryMax: 6 << 20, CPUPeriod: 100_000}).Validate(); err != nil {
		t.Fatal(err)
	}
}

func TestFindMount(t *testing.T) {
	hybrid := []procfs.Mount{{MountPoint: "/sys/fs/cgroup", FSType: "tmpfs"}, {MountPoint: "/sys/fs/cgroup/unified", FSType: "cgroup2"}}
	if got, err := FindMount(hybrid); err != nil || got != "/sys/fs/cgroup/unified" {
		t.Fatalf("hybrid: %q %v", got, err)
	}
	unified := []procfs.Mount{{MountPoint: "/mnt/cg", FSType: "cgroup2"}, {MountPoint: "/sys/fs/cgroup", FSType: "cgroup2"}}
	if got, _ := FindMount(unified); got != "/sys/fs/cgroup" {
		t.Fatalf("unified: %q", got)
	}
	if _, err := FindMount(nil); err == nil {
		t.Fatal("no cgroup2 accepted")
	}
}

// fakeMount builds a directory that looks enough like a cgroup2 root for
// the file-writing logic to be tested without privileges.
func fakeMount(t *testing.T, controllers string) *Manager {
	t.Helper()
	root := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "cgroup.controllers"), []byte(controllers+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	return &Manager{Mount: root, Parent: "mcr"}
}

func TestCreateWritesLimits(t *testing.T) {
	m := fakeMount(t, "cpuset cpu io memory pids")
	cg, err := m.Create("c1", Resources{MemoryMax: 64 << 20, CPUQuota: 50_000, PidsMax: 10})
	if err != nil {
		t.Fatal(err)
	}
	if cg.Path != filepath.Join(m.Mount, "mcr", "c1") {
		t.Fatalf("path %s", cg.Path)
	}
	for file, want := range map[string]string{"memory.max": "67108864", "cpu.max": "50000 100000", "pids.max": "10"} {
		b, _ := os.ReadFile(filepath.Join(cg.Path, file))
		if string(b) != want {
			t.Errorf("%s = %q, want %q", file, b, want)
		}
	}
	// Controllers are delegated from the parent; the fake file keeps only the
	// last write, which is enough to show each level was written.
	b, _ := os.ReadFile(filepath.Join(m.Mount, "mcr", "cgroup.subtree_control"))
	if !strings.HasPrefix(string(b), "+") {
		t.Fatalf("parent subtree_control = %q", b)
	}
	if _, err := m.Create("c1", Resources{}); err == nil {
		t.Fatal("duplicate cgroup accepted")
	}
}

func TestCreateRefusesMissingControllers(t *testing.T) {
	m := fakeMount(t, "cpu") // e.g. hybrid hierarchy with memory still on v1
	_, err := m.Create("c1", Resources{MemoryMax: 64 << 20, PidsMax: 5})
	if err == nil || !strings.Contains(err.Error(), "memory, pids") {
		t.Fatalf("want missing-controller error, got %v", err)
	}
	// No limits: a cgroup is still created for tracking and cleanup.
	if _, err := m.Create("c2", Resources{}); err != nil {
		t.Fatal(err)
	}
}

func TestStatsFromFiles(t *testing.T) {
	m := fakeMount(t, "cpu memory pids")
	cg, err := m.Create("c1", Resources{})
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"memory.current": "1048576\n", "memory.max": "max\n", "memory.peak": "2097152\n",
		"memory.events": "low 0\nhigh 0\nmax 3\noom 1\noom_kill 1\n",
		"pids.current":  "4\n", "pids.max": "16\n",
		"cpu.stat": "usage_usec 12345\nuser_usec 10000\nsystem_usec 2345\nnr_throttled 2\nthrottled_usec 777\n",
	}
	for f, v := range files {
		if err := os.WriteFile(filepath.Join(cg.Path, f), []byte(v), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	s, err := cg.Stats()
	if err != nil {
		t.Fatal(err)
	}
	want := Stats{MemoryCurrent: 1 << 20, MemoryMax: -1, MemoryPeak: 2 << 20, OOMKills: 1, PidsCurrent: 4, PidsMax: 16, CPUUsageUsec: 12345, CPUThrottled: 777}
	if s != want {
		t.Fatalf("Stats = %+v, want %+v", s, want)
	}
	if _, err := (&Cgroup{Path: filepath.Join(m.Mount, "gone")}).Stats(); err == nil {
		t.Fatal("stats of missing cgroup succeeded")
	}
}

func TestProcsAndDestroyMissing(t *testing.T) {
	m := fakeMount(t, "")
	cg, _ := m.Create("c1", Resources{})
	if err := os.WriteFile(filepath.Join(cg.Path, "cgroup.procs"), []byte("10\n20\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	pids, err := cg.Procs()
	if err != nil || !reflect.DeepEqual(pids, []int{10, 20}) {
		t.Fatalf("Procs = %v %v", pids, err)
	}
	if err := (&Cgroup{Path: filepath.Join(m.Mount, "nope")}).Destroy(0); err != nil {
		t.Fatalf("destroying a missing cgroup: %v", err)
	}
}
