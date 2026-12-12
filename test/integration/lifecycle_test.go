package integration

import (
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
)

func TestDetachedLifecycle(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--name", "bg", probeRef, "/bin/probe", "trap")
	if r.code != 0 || len(strings.TrimSpace(r.stdout)) != 64 {
		t.Fatalf("run -d: %+v", r)
	}
	id := strings.TrimSpace(r.stdout)
	defer mcr(t, "rm", "-f", "bg")

	waitFor(t, "probe to print ready", func() bool {
		return strings.Contains(mcr(t, "logs", "bg").stdout, "ready")
	})
	ps := mcr(t, "ps").stdout
	if !strings.Contains(ps, id[:12]) || !strings.Contains(ps, "Up ") || !strings.Contains(ps, "bg") {
		t.Fatalf("ps:\n%s", ps)
	}
	in := inspect(t, id[:8]) // unique ID prefix works
	if in.DisplayStatus != "running" || in.State.Pid <= 1 {
		t.Fatalf("inspect: %+v", in)
	}
	if err := syscall.Kill(in.State.Pid, 0); err != nil {
		t.Fatalf("container init pid %d not alive on host: %v", in.State.Pid, err)
	}
	if r := mcr(t, "rm", "bg"); r.code == 0 {
		t.Fatal("rm of a running container without -f succeeded")
	}

	// SIGTERM reaches the probe's handler: a graceful exit with code 0.
	if r := mcr(t, "stop", "-t", "5", "bg"); r.code != 0 {
		t.Fatalf("stop: %+v", r)
	}
	in = inspect(t, "bg")
	if in.DisplayStatus != "stopped" || in.State.ExitCode != 0 {
		t.Fatalf("after stop: %+v", in)
	}
	if logs := mcr(t, "logs", "bg").stdout; !strings.Contains(logs, "got TERM") {
		t.Fatalf("logs: %q", logs)
	}
	if ps := mcr(t, "ps").stdout; strings.Contains(ps, id[:12]) {
		t.Fatalf("stopped container in ps without -a:\n%s", ps)
	}
	if ps := mcr(t, "ps", "-a").stdout; !strings.Contains(ps, "Exited (0)") {
		t.Fatalf("ps -a:\n%s", ps)
	}
	if r := mcr(t, "rm", "bg"); r.code != 0 {
		t.Fatalf("rm: %+v", r)
	}
	if _, err := os.Stat(filepath.Join(stateRoot, "containers", id)); !os.IsNotExist(err) {
		t.Fatalf("container dir still exists: %v", err)
	}
}

func TestStopEscalatesToKill(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--name", "stubborn", probeRef, "/bin/probe", "stubborn", "60")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	defer mcr(t, "rm", "-f", "stubborn")
	waitFor(t, "probe to ignore SIGTERM", func() bool {
		return strings.Contains(mcr(t, "logs", "stubborn").stdout, "ready")
	})
	if r := mcr(t, "stop", "-t", "1", "stubborn"); r.code != 0 {
		t.Fatalf("stop: %+v", r)
	}
	if in := inspect(t, "stubborn"); in.State.ExitCode != 137 {
		t.Fatalf("exit code after SIGKILL = %d, want 137", in.State.ExitCode)
	}
}

func TestForceRemoveCleansUp(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--name", "doomed", probeRef, "/bin/probe", "sleep", "60")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	id := strings.TrimSpace(r.stdout)
	pid := inspect(t, "doomed").State.Pid
	if r := mcr(t, "rm", "-f", "doomed"); r.code != 0 {
		t.Fatalf("rm -f: %+v", r)
	}
	if err := syscall.Kill(pid, 0); err == nil {
		t.Fatalf("container process %d survived rm -f", pid)
	}
	if _, err := os.Stat(filepath.Join(stateRoot, "containers", id)); !os.IsNotExist(err) {
		t.Fatal("container dir left behind")
	}
	if p := cgroupPath(id); p != "" {
		if _, err := os.Stat(p); !os.IsNotExist(err) {
			t.Fatalf("cgroup %s left behind", p)
		}
	}
}

func TestNamesAreUnique(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--name", "same", probeRef, "/bin/probe", "sleep", "30")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	defer mcr(t, "rm", "-f", "same")
	r = mcr(t, "run", "-d", "--name", "same", probeRef, "/bin/probe", "sleep", "30")
	if r.code == 0 || !strings.Contains(r.stderr, "already in use") {
		t.Fatalf("duplicate name: %+v", r)
	}
}

func TestDetachedAutoRemove(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--rm", probeRef, "/bin/probe", "exit", "0")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	id := strings.TrimSpace(r.stdout)
	waitFor(t, "auto-removal", func() bool {
		_, err := os.Stat(filepath.Join(stateRoot, "containers", id))
		return os.IsNotExist(err)
	})
}

func TestStopDetachedAutoRemove(t *testing.T) {
	requireRoot(t)
	r := mcr(t, "run", "-d", "--rm", "--name", "stoprm", probeRef, "/bin/probe", "sleep", "60")
	if r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", "stoprm") })
	// The monitor removes the container as soon as it exits, possibly
	// while stop is still waiting for the exit to be recorded.
	if r := mcr(t, "stop", "stoprm"); r.code != 0 || strings.TrimSpace(r.stdout) != "stoprm" {
		t.Fatalf("stop: %+v", r)
	}
	waitFor(t, "auto-removal", func() bool { return mcr(t, "inspect", "stoprm").code != 0 })
}

func TestImagesAndRmi(t *testing.T) {
	requireRoot(t)
	out := mcr(t, "images").stdout
	if !strings.Contains(out, reg.Host()+"/test/probe") || !strings.Contains(out, "latest") {
		t.Fatalf("images:\n%s", out)
	}
	// A second tag of the same image, then remove just that tag.
	reg.PutManifest("test/probe", "v2", "application/vnd.oci.image.manifest.v1+json", manifestOf(t, "latest"))
	if r := mcr(t, "pull", reg.Host()+"/test/probe:v2"); r.code != 0 {
		t.Fatalf("pull v2: %+v", r)
	}
	if r := mcr(t, "rmi", reg.Host()+"/test/probe:v2"); r.code != 0 || strings.Contains(r.stdout, "Deleted layer") {
		t.Fatalf("rmi of one tag must keep layers: %+v", r)
	}
	if r := mcr(t, "run", "--rm", probeRef); r.code != 0 {
		t.Fatalf("image unusable after untag: %+v", r)
	}
}

func manifestOf(t *testing.T, tag string) []byte {
	t.Helper()
	resp, err := reg.Server.Client().Get(reg.Server.URL + "/v2/test/probe/manifests/" + tag)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	var b strings.Builder
	buf := make([]byte, 4096)
	for {
		n, err := resp.Body.Read(buf)
		b.Write(buf[:n])
		if err != nil {
			break
		}
	}
	return []byte(b.String())
}
