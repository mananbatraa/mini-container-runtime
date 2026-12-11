package integration

import (
	"errors"
	"os/exec"
	"strings"
	"syscall"
	"testing"
	"time"
)

// startSleeper runs a detached container that lives for a minute.
func startSleeper(t *testing.T, name string, flags ...string) {
	t.Helper()
	args := append([]string{"run", "-d", "--name", name}, flags...)
	args = append(args, probeRef, "/bin/probe", "sleep", "60")
	if r := mcr(t, args...); r.code != 0 {
		t.Fatalf("run -d: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", name) })
}

func execProbe(t *testing.T, name string, flags []string, probeArgs ...string) result {
	t.Helper()
	args := append([]string{"exec"}, flags...)
	args = append(args, name, "/bin/probe")
	return mcr(t, append(args, probeArgs...)...)
}

func mustExec(t *testing.T, name string, flags []string, probeArgs ...string) string {
	t.Helper()
	r := execProbe(t, name, flags, probeArgs...)
	if r.code != 0 {
		t.Fatalf("exec %v exited %d: stdout=%q stderr=%q", probeArgs, r.code, r.stdout, r.stderr)
	}
	return strings.TrimSpace(r.stdout)
}

func TestExecJoinsTheContainer(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "ex1", "--hostname", "exhost", "-e", "FROM_RUN=1")

	// UTS and mount namespaces: the container's hostname and files.
	if got := mustExec(t, "ex1", nil, "hostname"); got != "exhost" {
		t.Errorf("hostname = %q", got)
	}
	if got := mustExec(t, "ex1", nil, "cat", "/etc/layer2"); got != "two" {
		t.Errorf("rootfs file = %q", got)
	}
	// A file written by exec is seen by the container's own processes.
	mustExec(t, "ex1", nil, "write", "/tmp/from-exec", "hello")
	if got := mustExec(t, "ex1", nil, "cat", "/tmp/from-exec"); got != "hello" {
		t.Errorf("shared upper dir: %q", got)
	}
	// PID namespace: init is pid 1, the exec'd process is another pid in
	// the same namespace, and its parent (the helper) is outside it.
	if got := mustExec(t, "ex1", nil, "pid"); got == "1" || got == "" {
		t.Errorf("exec pid = %q, want a pid other than 1", got)
	}
	if got := mustExec(t, "ex1", nil, "ppid"); got != "0" {
		t.Errorf("exec ppid = %q, want 0 (parent outside the namespace)", got)
	}
	if got := mustExec(t, "ex1", nil, "procs"); got != "2" {
		t.Errorf("visible processes = %q, want init + exec", got)
	}
	// Net namespace: loopback only.
	if got := mustExec(t, "ex1", nil, "netifs"); got != "lo up" {
		t.Errorf("netifs = %q", got)
	}
	// Environment, working directory and user follow the container,
	// with per-exec overrides.
	env := mustExec(t, "ex1", []string{"-e", "EXTRA=2", "-e", "IMAGE_VAR=over"}, "env")
	for _, want := range []string{"FROM_RUN=1", "EXTRA=2", "IMAGE_VAR=over", "HOSTNAME=exhost", "HOME=/root"} {
		if !containsLine(env, want) {
			t.Errorf("env missing %s:\n%s", want, env)
		}
	}
	if got := mustExec(t, "ex1", nil, "pwd"); got != "/work" {
		t.Errorf("default cwd = %q", got)
	}
	if got := mustExec(t, "ex1", []string{"-w", "/etc"}, "pwd"); got != "/etc" {
		t.Errorf("-w cwd = %q", got)
	}
	if got := mustExec(t, "ex1", []string{"-u", "app"}, "id"); got != "uid=1000 gid=1000 groups=[2000]" {
		t.Errorf("-u app: %q", got)
	}
	if got := mustExec(t, "ex1", nil, "id"); got != "uid=0 gid=0 groups=[]" {
		t.Errorf("default user: %q", got)
	}
	// Same security profile as the container's init.
	st := mustExec(t, "ex1", nil, "status", "CapBnd", "Seccomp")
	if !strings.Contains(st, "CapBnd="+dockerDefaultCaps) || !strings.Contains(st, "Seccomp=2") {
		t.Errorf("exec security: %q", st)
	}
	if got := mustExec(t, "ex1", nil, "mount-tmpfs", "/mnt"); got != "EPERM" {
		t.Errorf("mount from exec = %q", got)
	}
}

func TestExecExitCodesAndErrors(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "ex2")
	if r := execProbe(t, "ex2", nil, "exit", "42"); r.code != 42 {
		t.Errorf("exit code = %d (%+v)", r.code, r)
	}
	if r := mcr(t, "exec", "ex2", "/bin/nope"); r.code != 127 || !strings.Contains(r.stderr, "no such file") {
		t.Errorf("missing binary: %+v", r)
	}
	if r := mcr(t, "exec", "ex2", "nope"); r.code != 127 || !strings.Contains(r.stderr, "not found in $PATH") {
		t.Errorf("missing command: %+v", r)
	}
	if r := execProbe(t, "ex2", []string{"-w", "/does/not/exist"}, "pwd"); r.code != 127 {
		t.Errorf("missing cwd: %+v", r)
	}
	if r := execProbe(t, "ex2", []string{"-u", "ghost"}, "id"); r.code != 127 || !strings.Contains(r.stderr, "ghost") {
		t.Errorf("unknown user: %+v", r)
	}
	// Plain `probe` resolves through the image's PATH (/bin).
	if r := mcr(t, "exec", "ex2", "probe", "echo", "via-path"); r.code != 0 || strings.TrimSpace(r.stdout) != "via-path" {
		t.Errorf("PATH lookup: %+v", r)
	}
	if r := mcr(t, "exec", "no-such-container", "/bin/probe", "echo"); r.code == 0 {
		t.Error("exec into a missing container succeeded")
	}
	mcr(t, "stop", "-t", "1", "ex2")
	if r := execProbe(t, "ex2", nil, "echo", "x"); r.code == 0 || !strings.Contains(r.stderr, "not running") {
		t.Errorf("exec into a stopped container: %+v", r)
	}
}

func TestExecStdinAndSignals(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "ex3")

	// -i attaches stdin; without it the command reads /dev/null.
	cmd := exec.Command(mcrBin, "exec", "-i", "ex3", "/bin/probe", "cat", "/dev/stdin")
	cmd.Env = mcrEnv()
	cmd.Stdin = strings.NewReader("piped input\n")
	out, err := cmd.Output()
	if err != nil || strings.TrimSpace(string(out)) != "piped input" {
		t.Errorf("exec -i: %q %v", out, err)
	}
	if got := mustExec(t, "ex3", nil, "cat", "/dev/stdin"); got != "" {
		t.Errorf("stdin without -i = %q", got)
	}

	// SIGTERM to the CLI reaches the command inside.
	cmd = exec.Command(mcrBin, "exec", "ex3", "/bin/probe", "trap")
	cmd.Env = mcrEnv()
	stdout := &lockedBuffer{}
	cmd.Stdout = stdout
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "trap to be ready", func() bool { return strings.Contains(stdout.String(), "ready") })
	_ = cmd.Process.Signal(syscall.SIGTERM)
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		if err != nil || !strings.Contains(stdout.String(), "got TERM") {
			t.Errorf("signal forwarding: %v %q", err, stdout.String())
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("exec did not exit after SIGTERM")
	}
}

func TestExecDiesWithTheContainer(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "ex4")
	cmd := exec.Command(mcrBin, "exec", "ex4", "/bin/probe", "sleep", "60")
	cmd.Env = mcrEnv()
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	waitFor(t, "exec to start", func() bool {
		return strings.TrimSpace(mustExec(t, "ex4", nil, "procs")) == "3"
	})
	start := time.Now()
	if r := mcr(t, "rm", "-f", "ex4"); r.code != 0 {
		t.Fatalf("rm -f: %+v", r)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		// Killed with the container (SIGKILL: 137).
		var ee *exec.ExitError
		if !errors.As(err, &ee) || ee.ExitCode() != 137 {
			t.Errorf("exec exit = %v", err)
		}
	case <-time.After(15 * time.Second):
		_ = cmd.Process.Kill()
		t.Fatal("exec survived its container")
	}
	if d := time.Since(start); d > 10*time.Second {
		t.Errorf("took %s", d)
	}
}

func TestExecHostNetwork(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "ex5", "--net", "host")
	ifs := mustExec(t, "ex5", nil, "netifs")
	if strings.Count(ifs, "\n") < 1 { // the host has more than loopback
		t.Errorf("--net host exec sees only %q", ifs)
	}
}
