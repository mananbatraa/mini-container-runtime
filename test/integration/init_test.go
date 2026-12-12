package integration

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

func TestInitReapsOrphans(t *testing.T) {
	requireRoot(t)
	// Without --init the command is PID 1 and never waits for the
	// orphan it inherits: a zombie stays.
	if got := mustProbe(t, nil, "orphan"); got != "zombies=1" {
		t.Errorf("without --init: %q, want zombies=1", got)
	}
	if got := mustProbe(t, []string{"--init"}, "orphan"); got != "zombies=0" {
		t.Errorf("with --init: %q, want zombies=0", got)
	}
	// The command is PID 1's child. (Its own pid is not 2: init's Go
	// runtime threads take pids in the namespace too.)
	if got := mustProbe(t, []string{"--init"}, "pid"); got == "1" {
		t.Errorf("command is PID 1 with --init")
	}
	if got := mustProbe(t, []string{"--init"}, "ppid"); got != "1" {
		t.Errorf("ppid with --init = %q, want 1", got)
	}
}

func TestInitPassesExitStatusAndUser(t *testing.T) {
	requireRoot(t)
	if r := runProbe(t, []string{"--init"}, "exit", "7"); r.code != 7 {
		t.Errorf("exit code = %d, want 7: %+v", r.code, r)
	}
	// init runs confined and as the container's user, like the command.
	flags := []string{"--init", "-u", "app", "--userns", "auto"}
	if got := mustProbe(t, flags, "id"); !strings.HasPrefix(got, "uid=1000 gid=1000") {
		t.Errorf("id = %q", got)
	}
	st := statusFields(t, []string{"--init"}, "CapBnd", "Seccomp")
	if st["CapBnd"] != dockerDefaultCaps || st["Seccomp"] != "2" {
		t.Errorf("command under --init: %v", st)
	}
	// A command that can't start is reported like without --init.
	r := mcr(t, "run", "--rm", "--init", probeRef, "/no/such/binary")
	if r.code != 127 || !strings.Contains(r.stderr, "/no/such/binary") {
		t.Errorf("missing binary: %+v", r)
	}
}

func TestInitForwardsStopSignal(t *testing.T) {
	requireRoot(t)
	// (The kernel drops a signal PID 1 has no handler for. The Go probe
	// always has handlers, so smoke.sh shows that with busybox sleep.)
	// With --init the supervisor forwards SIGTERM and the default action
	// ends the command at once: 128+15.
	startSleeper(t, "withinit", "--init")
	begin := time.Now()
	if r := mcr(t, "stop", "-t", "10", "withinit"); r.code != 0 {
		t.Fatalf("stop: %+v", r)
	}
	if in := inspect(t, "withinit"); in.State.ExitCode != 143 || time.Since(begin) > 5*time.Second {
		t.Errorf("with --init: exit %d after %v, want 143 well before the timeout", in.State.ExitCode, time.Since(begin))
	}
	if c := inspect(t, "withinit"); !c.Init {
		t.Errorf("inspect does not record --init: %+v", c)
	}
}

func TestInitStaysSmall(t *testing.T) {
	requireRoot(t)
	// init's Go runtime runs with one P, so it stays at a handful of
	// threads, each of them a pid counted against --pids-limit, for the
	// container's lifetime (8 with the default GOMAXPROCS on a 4-CPU host).
	out := mustProbe(t, []string{"--init"}, "cat", "/proc/1/status")
	for _, line := range strings.Split(out, "\n") {
		if v, ok := strings.CutPrefix(line, "Threads:"); ok {
			n, err := strconv.Atoi(strings.TrimSpace(v))
			if err != nil || n > 6 {
				t.Errorf("init has %q threads, want at most 6", v)
			}
			return
		}
	}
	t.Fatalf("no Threads line in %q", out)
}
