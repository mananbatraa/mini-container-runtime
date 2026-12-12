package initproc

import (
	"os"
	"os/exec"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func TestForwardable(t *testing.T) {
	for _, s := range []os.Signal{syscall.SIGTERM, syscall.SIGINT, syscall.SIGHUP, syscall.SIGUSR1, syscall.SIGWINCH} {
		if sig, ok := forwardable(s); !ok || sig != s {
			t.Errorf("%v: forwardable = %v, %v", s, sig, ok)
		}
	}
	for _, s := range []os.Signal{syscall.SIGCHLD, syscall.SIGURG} {
		if _, ok := forwardable(s); ok {
			t.Errorf("%v forwarded", s)
		}
	}
}

func TestExitStatusAndReapAll(t *testing.T) {
	// A child that exits with 3, one killed by SIGTERM and one that is
	// not the command: reapAll collects them all and reports the command's.
	start := func(args ...string) int {
		c := exec.Command(args[0], args[1:]...)
		if err := c.Start(); err != nil {
			t.Fatal(err)
		}
		return c.Process.Pid
	}
	other := start("true")
	cmd := start("sh", "-c", "exit 3")
	waitZombie(t, other)
	waitZombie(t, cmd)
	status, done := reapAll(cmd)
	if !done || status != 3 {
		t.Fatalf("reapAll = %d, %v; want 3, true", status, done)
	}
	if err := unix.Kill(other, 0); err == nil {
		t.Error("the other child was not reaped")
	}
	killed := start("sleep", "30")
	_ = unix.Kill(killed, unix.SIGTERM)
	waitZombie(t, killed)
	if status, done := reapAll(killed); !done || status != 128+15 {
		t.Fatalf("killed: reapAll = %d, %v; want 143, true", status, done)
	}
	// Nothing left to wait for.
	if _, done := reapAll(killed); done {
		t.Error("reapAll reported a command that was already reaped")
	}
}

// waitZombie waits until pid has exited (and is waiting to be reaped).
func waitZombie(t *testing.T, pid int) {
	t.Helper()
	var info unix.Siginfo
	if err := unix.Waitid(unix.P_PID, pid, &info, unix.WEXITED|unix.WNOWAIT, nil); err != nil {
		t.Fatalf("waitid %d: %v", pid, err)
	}
}
