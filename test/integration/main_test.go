// Package integration runs the real mcr binary as root against an
// in-process registry serving an image built around a static probe binary.
// It needs root (namespaces, mounts); cgroup limit tests also need cgroup v2
// controllers. Set MCR_REQUIRE_INTEGRATION=1 (and MCR_REQUIRE_CGROUPS=1) in
// CI so missing privileges fail instead of skipping.
package integration

import (
	"bytes"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	rt "github.com/mananbatraa/mini-container-runtime/internal/registry/registrytest"
)

var (
	mcrBin    string
	stateRoot string
	runDir    string
	reg       *rt.Registry
	probeRef  string
	skipAll   string
)

const passwd = "root:x:0:0:root:/root:/bin/sh\napp:x:1000:1000:app:/home/app:/bin/sh\n"
const group = "root:x:0:\napp:x:1000:\nextra:x:2000:app\n"

func TestMain(m *testing.M) {
	os.Exit(run(m))
}

func run(m *testing.M) int {
	if os.Geteuid() != 0 {
		skipAll = "integration tests need root"
		if os.Getenv("MCR_REQUIRE_INTEGRATION") == "1" {
			fmt.Fprintln(os.Stderr, "MCR_REQUIRE_INTEGRATION=1 but not running as root")
			return 1
		}
		return m.Run()
	}
	tmp, err := os.MkdirTemp("", "mcr-it-")
	if err != nil {
		panic(err)
	}
	defer func() { _ = os.RemoveAll(tmp) }()
	// Containers with a user namespace run as an unprivileged host uid
	// that must be able to traverse down to their rootfs.
	if err := os.Chmod(tmp, 0o711); err != nil {
		panic(err)
	}
	mcrBin = filepath.Join(tmp, "mcr")
	probe := filepath.Join(tmp, "probe")
	for out, pkg := range map[string]string{mcrBin: "../../cmd/mcr", probe: "../probe"} {
		cmd := exec.Command("go", "build", "-o", out, pkg)
		cmd.Env = append(os.Environ(), "CGO_ENABLED=0")
		if b, err := cmd.CombinedOutput(); err != nil {
			fmt.Fprintf(os.Stderr, "build %s: %v\n%s", pkg, err, b)
			return 1
		}
	}
	probeBytes, err := os.ReadFile(probe)
	if err != nil {
		panic(err)
	}
	stateRoot = filepath.Join(tmp, "state")
	runDir = filepath.Join(tmp, "run")

	reg = rt.New()
	defer reg.Close()
	img := rt.NewImage(oci.ContainerConfig{
		Env:        []string{"PATH=/bin", "IMAGE_VAR=from-image"},
		Cmd:        []string{"/bin/probe", "echo", "default-cmd"},
		WorkingDir: "/work",
		// For run -P (TestPublishedPortsPickedAtStart).
		ExposedPorts: map[string]struct{}{"7005/tcp": {}, "7006/udp": {}},
	},
		rt.Layer(
			rt.Dir("bin/", 0o755),
			rt.File("bin/probe", 0o755, string(probeBytes)),
			rt.Dir("etc/", 0o755),
			rt.File("etc/passwd", 0o644, passwd),
			rt.File("etc/group", 0o644, group),
			rt.File("etc/os-release", 0o644, "ID=probe\n"),
			rt.File("doomed", 0o644, "delete me in layer 3\n"),
			rt.Dir("opaque/", 0o755),
			rt.File("opaque/old", 0o644, "hidden by layer 3\n"),
			rt.Dir("tmp/", 0o1777),
		),
		rt.Layer(rt.File("etc/layer2", 0o644, "two\n")),
		rt.Layer(rt.Whiteout("doomed"), rt.Opaque("opaque/"), rt.File("opaque/new", 0o644, "new\n")),
	)
	reg.Push("test/probe", "latest", img)
	probeRef = reg.Host() + "/test/probe:latest"

	if out, code := mcrRaw("pull", probeRef); code != 0 {
		fmt.Fprintf(os.Stderr, "pull failed (%d): %s\n", code, out)
		return 1
	}
	code := m.Run()
	// Leave nothing running behind.
	out, _ := mcrRaw("ps", "-a", "-q")
	for _, id := range strings.Fields(out) {
		mcrRaw("rm", "-f", id)
	}
	if out, code := mcrRaw("network", "prune"); code != 0 {
		fmt.Fprintf(os.Stderr, "network prune: %s\n", out)
	}
	return code
}

func requireRoot(t *testing.T) {
	t.Helper()
	if skipAll != "" {
		t.Skip(skipAll)
	}
}

// requireCgroups skips unless cpu, memory and pids controllers are usable.
func requireCgroups(t *testing.T) {
	t.Helper()
	requireRoot(t)
	mgr, err := cgroups.NewManager(os.Getenv("MCR_CGROUP_ROOT"), "mcr")
	var avail map[string]bool
	if err == nil {
		avail, err = mgr.Available()
	}
	if err == nil && avail["memory"] && avail["cpu"] && avail["pids"] {
		return
	}
	msg := fmt.Sprintf("cgroup v2 cpu/memory/pids controllers unavailable (%v %v)", avail, err)
	if os.Getenv("MCR_REQUIRE_CGROUPS") == "1" {
		t.Fatal(msg)
	}
	t.Skip(msg)
}

type result struct {
	stdout, stderr string
	code           int
}

// Test bridge: its own name, subnet and lease directory, so the suite
// neither depends on nor disturbs a real mcr0.
const (
	testBridge  = "mcrt0"
	testSubnet  = "10.213.7.0/24"
	testGateway = "10.213.7.1"
)

func mcrEnv() []string {
	return append(os.Environ(), "MCR_ROOT="+stateRoot,
		"MCR_BRIDGE="+testBridge, "MCR_BRIDGE_SUBNET="+testSubnet, "MCR_RUN_DIR="+runDir)
}

func mcrRaw(args ...string) (string, int) {
	cmd := exec.Command(mcrBin, args...)
	cmd.Env = mcrEnv()
	out, err := cmd.CombinedOutput()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return string(out), ee.ExitCode()
		}
		return string(out) + err.Error(), -1
	}
	return string(out), 0
}

// mcr runs the CLI with a timeout and returns stdout, stderr and exit code.
func mcr(t *testing.T, args ...string) result {
	t.Helper()
	cmd := exec.Command(mcrBin, args...)
	cmd.Env = mcrEnv()
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // the exit code is read from ProcessState
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(60 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("mcr %v timed out; stdout=%q stderr=%q", args, stdout.String(), stderr.String())
	}
	return result{stdout.String(), stderr.String(), cmd.ProcessState.ExitCode()}
}

// runProbe runs `mcr run --rm [flags] IMAGE /bin/probe probeArgs...`.
func runProbe(t *testing.T, flags []string, probeArgs ...string) result {
	t.Helper()
	args := append([]string{"run", "--rm"}, flags...)
	args = append(args, probeRef, "/bin/probe")
	return mcr(t, append(args, probeArgs...)...)
}

func mustProbe(t *testing.T, flags []string, probeArgs ...string) string {
	t.Helper()
	r := runProbe(t, flags, probeArgs...)
	if r.code != 0 {
		t.Fatalf("probe %v exited %d: stdout=%q stderr=%q", probeArgs, r.code, r.stdout, r.stderr)
	}
	return strings.TrimSpace(r.stdout)
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(15 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// hostStatus reads a field of the test process's own /proc/self/status.
func hostStatus(t *testing.T, key string) string {
	t.Helper()
	b, err := os.ReadFile("/proc/self/status")
	if err != nil {
		t.Fatal(err)
	}
	for _, line := range strings.Split(string(b), "\n") {
		if k, v, ok := strings.Cut(line, ":"); ok && k == key {
			return strings.TrimSpace(v)
		}
	}
	t.Fatalf("%s not in /proc/self/status", key)
	return ""
}

// lockedBuffer is a bytes.Buffer safe to read while a process writes it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
