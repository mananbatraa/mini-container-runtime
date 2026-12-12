//go:build linux

package rawproc

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

func openExe(t *testing.T, path string) int {
	t.Helper()
	fd, err := unix.Open(path, unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Skipf("%s: %v", path, err)
	}
	fd, err = HighFD(fd)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = unix.Close(fd) })
	return fd
}

func wait(t *testing.T, pid int) syscall.WaitStatus {
	t.Helper()
	p, err := os.FindProcess(pid)
	if err != nil {
		t.Fatal(err)
	}
	st, err := p.Wait()
	if err != nil {
		t.Fatal(err)
	}
	return st.Sys().(syscall.WaitStatus)
}

func TestExecWithDupedDescriptors(t *testing.T) {
	sh := openExe(t, "/bin/sh")
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = r.Close() }()
	out, err := HighFD(int(w.Fd()))
	if err != nil {
		t.Fatal(err)
	}
	// The child gets the pipe as fd 3 (it was close-on-exec here) and a
	// clean environment; the script proves both.
	pid, err := Start(&Program{
		Ops: []Op{Dup(out, 3)},
		Exec: &Exec{FD: sh, Argv: []string{"sh", "-c", `echo "args=$0 env=${FOO:-unset}" >&3`, "zero"},
			Env: []string{"FOO=bar"}},
	})
	_ = unix.Close(out)
	if err != nil {
		t.Fatal(err)
	}
	if ws := wait(t, pid); ws.ExitStatus() != 0 {
		t.Fatalf("child exited %v", ws)
	}
	b := make([]byte, 100)
	n, _ := r.Read(b)
	if got := strings.TrimSpace(string(b[:n])); got != "args=zero env=bar" {
		t.Errorf("child wrote %q", got)
	}
}

func TestFailedStepIsReported(t *testing.T) {
	sh := openExe(t, "/bin/sh")
	// fd 9999 is not open: joining it fails before the exec.
	_, err := Start(&Program{
		Ops:  []Op{Setns(9999, unix.CLONE_NEWNET, "net")},
		Exec: &Exec{FD: sh, Argv: []string{"sh"}},
	})
	var se *StepError
	if !errors.As(err, &se) || se.Step != "join net namespace" || !errors.Is(err, unix.EBADF) {
		t.Fatalf("err = %v", err)
	}
	// An exec failure names the exec step.
	dir, err := unix.Open("/", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(dir) }()
	_, err = Start(&Program{Exec: &Exec{FD: dir, Argv: []string{"x"}}})
	if !errors.As(err, &se) || se.Step != "exec" || !errors.Is(err, unix.EACCES) {
		t.Fatalf("exec of a directory: %v", err)
	}
}

func TestTooManyOps(t *testing.T) {
	ops := make([]Op, maxOps+1)
	if _, err := Start(&Program{Ops: ops}); err == nil {
		t.Fatal("accepted too many ops")
	}
}

func TestHolderWaitsForSIGKILL(t *testing.T) {
	pid, err := Start(&Program{})
	if err != nil {
		t.Fatal(err)
	}
	// Signals other than SIGKILL are blocked in the holder.
	_ = unix.Kill(pid, unix.SIGTERM)
	time.Sleep(50 * time.Millisecond)
	var ws unix.WaitStatus
	if got, _ := unix.Wait4(pid, &ws, unix.WNOHANG, nil); got != 0 {
		t.Fatalf("holder exited on SIGTERM: %v", ws)
	}
	if err := unix.Kill(pid, unix.SIGKILL); err != nil {
		t.Fatal(err)
	}
	if st := wait(t, pid); !st.Signaled() || st.Signal() != unix.SIGKILL {
		t.Fatalf("holder status %v", st)
	}
}

func TestJoinUserNamespaceFromAGoProgram(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	// A holder in a new user namespace mapping its root to host uid 4000000.
	holder, err := Start(&Program{CloneFlags: unix.CLONE_NEWUSER})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Kill(holder, unix.SIGKILL); wait(t, holder) }()
	for name, content := range map[string]string{"uid_map": "0 4000000 1\n", "gid_map": "0 4000000 1\n"} {
		if err := os.WriteFile("/proc/"+itoa(holder)+"/"+name, []byte(content), 0); err != nil {
			t.Fatal(err)
		}
	}
	nsFD, err := unix.Open("/proc/"+itoa(holder)+"/ns/user", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	nsFD, _ = HighFD(nsFD)
	defer func() { _ = unix.Close(nsFD) }()

	// setns(CLONE_NEWUSER) is refused to this (multithreaded) process...
	if err := unix.Setns(nsFD, unix.CLONE_NEWUSER); !errors.Is(err, unix.EINVAL) {
		t.Fatalf("setns from a Go program: %v, want EINVAL", err)
	}
	// ...but the raw child joins, becomes the namespace's root and execs.
	sh := openExe(t, "/bin/sh")
	r, w, _ := os.Pipe()
	defer func() { _ = r.Close() }()
	out, _ := HighFD(int(w.Fd()))
	pid, err := Start(&Program{
		Ops:  []Op{Setns(nsFD, unix.CLONE_NEWUSER, "user"), BecomeRoot(), Dup(out, 1)},
		Exec: &Exec{FD: sh, Argv: []string{"sh", "-c", "id -u; cat /proc/self/uid_map"}, Env: []string{"PATH=/usr/bin:/bin"}},
	})
	_ = unix.Close(out)
	if err != nil {
		t.Fatal(err)
	}
	if ws := wait(t, pid); ws.ExitStatus() != 0 {
		t.Fatalf("child status %v", ws)
	}
	b := make([]byte, 200)
	n, _ := r.Read(b)
	fields := strings.Fields(string(b[:n]))
	if len(fields) != 4 || fields[0] != "0" || fields[2] != "4000000" {
		t.Fatalf("child saw %q", string(b[:n]))
	}
}

func itoa(n int) string { return strconv.Itoa(n) }

func TestHighFD(t *testing.T) {
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(p[1]) }()
	low := p[0]
	if low >= MinHighFD {
		t.Skipf("pipe fd %d is already high", low)
	}
	high, err := HighFD(low)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(high) }()
	if high < MinHighFD || high >= 64 {
		t.Errorf("HighFD = %d, want [%d, 64)", high, MinHighFD)
	}
	if _, err := unix.FcntlInt(uintptr(low), unix.F_GETFD, 0); !errors.Is(err, unix.EBADF) {
		t.Errorf("original fd %d still open", low)
	}
	if flags, _ := unix.FcntlInt(uintptr(high), unix.F_GETFD, 0); flags&unix.FD_CLOEXEC == 0 {
		t.Error("moved fd is not close-on-exec")
	}
	if again, err := HighFD(high); err != nil || again != high {
		t.Errorf("HighFD of a high fd = %d, %v", again, err)
	}
}
