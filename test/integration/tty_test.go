package integration

import (
	"io"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// ttyFacts runs `probe tty` and returns its key=value lines. Output through
// a terminal ends lines with \r\n (ONLCR); that is stripped.
func ttyFacts(t *testing.T, out string) map[string]string {
	t.Helper()
	facts := map[string]string{}
	for _, line := range strings.Split(strings.ReplaceAll(out, "\r", ""), "\n") {
		if k, v, ok := strings.Cut(line, "="); ok {
			facts[k] = v
		}
	}
	return facts
}

func wantFacts(t *testing.T, what string, got map[string]string, want map[string]string) {
	t.Helper()
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %s = %q, want %q (all: %v)", what, k, got[k], v, got)
		}
	}
}

// terminal is what a command should see on a terminal it leads.
var terminal = map[string]string{
	"isatty": "true", "name": "/dev/pts/0", "exists": "true", "stdio-same": "true",
	"ctty": "true", "leader": "true", "foreground": "true",
}

func with(base map[string]string, kv ...string) map[string]string {
	out := map[string]string{}
	for k, v := range base {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	return out
}

func TestRunTerminal(t *testing.T) {
	requireRoot(t)
	// Without -t the command has no terminal.
	wantFacts(t, "no -t", ttyFacts(t, mustProbe(t, nil, "tty")), map[string]string{"isatty": "false", "ctty": "false"})

	for _, tc := range []struct {
		name  string
		flags []string
		want  map[string]string
	}{
		// The terminal comes from the container's own devpts, so it is
		// pts 0 and exists there; it is the session's controlling
		// terminal and the command is in its foreground group.
		{"root", []string{"-t"}, with(terminal, "owner", "0")},
		{"grouped -it", []string{"-it"}, with(terminal, "owner", "0")},
		// It belongs to the user the command runs as.
		{"user", []string{"-t", "-u", "app"}, with(terminal, "owner", "1000")},
		// With --init the command, not init, leads the terminal's session.
		{"init", []string{"-t", "--init"}, with(terminal, "owner", "0")},
		// In a user namespace the container's root owns it.
		{"userns", []string{"-t", "--userns", "auto"}, with(terminal, "owner", "0")},
		{"userns user", []string{"-t", "--userns", "auto", "-u", "app"}, with(terminal, "owner", "1000")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := runProbe(t, tc.flags, "tty")
			if r.code != 0 {
				t.Fatalf("exit %d: %+v", r.code, r)
			}
			if r.stderr != "" {
				t.Errorf("stderr = %q, want everything on the terminal", r.stderr)
			}
			if !strings.Contains(r.stdout, "\r\n") {
				t.Errorf("output %q was not written through a terminal (no \\r\\n)", r.stdout)
			}
			wantFacts(t, tc.name, ttyFacts(t, r.stdout), tc.want)
		})
	}
}

func TestRunTerminalExitCodeAndErrors(t *testing.T) {
	requireRoot(t)
	r := runProbe(t, []string{"-t"}, "exit", "7")
	if r.code != 7 {
		t.Errorf("exit code = %d, want 7: %+v", r.code, r)
	}
	r = runProbe(t, []string{"-t"}, "missing-mode")
	if r.code == 0 {
		t.Errorf("failing command exited 0: %+v", r)
	}
	r = mcr(t, "run", "-dt", probeRef, "/bin/probe", "sleep", "1")
	if r.code == 0 || !strings.Contains(r.stderr, "-t needs a foreground run") {
		t.Errorf("run -dt: %+v", r)
	}
	// A command that is not found fails at init, before any terminal is
	// handed over, with init's error.
	r = mcr(t, "run", "--rm", "-t", probeRef, "/no/such/binary")
	if r.code != 127 || !strings.Contains(r.stderr, "/no/such/binary") {
		t.Errorf("missing binary: %+v", r)
	}
}

// interact starts mcr with args, waits for "ready" on its terminal, sends
// input and returns the whole output and exit code.
func interact(t *testing.T, input string, args ...string) (string, int) {
	t.Helper()
	cmd := exec.Command(mcrBin, args...)
	cmd.Env = mcrEnv()
	stdin, err := cmd.StdinPipe()
	if err != nil {
		t.Fatal(err)
	}
	var out lockedBuffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait() // the exit code is read from ProcessState
		close(done)
	}()
	waitFor(t, "ready", func() bool { return strings.Contains(out.String(), "ready") })
	if _, err := io.WriteString(stdin, input); err != nil {
		t.Fatal(err)
	}
	select {
	case <-done:
	case <-time.After(30 * time.Second):
		_ = cmd.Process.Kill()
		<-done
		t.Fatalf("mcr %v did not exit; output %q", args, out.String())
	}
	_ = stdin.Close()
	return strings.ReplaceAll(out.String(), "\r", ""), cmd.ProcessState.ExitCode()
}

func TestRunTerminalInput(t *testing.T) {
	requireRoot(t)
	// Ctrl-C typed on the terminal is a SIGINT for the command (it is the
	// terminal's foreground process group), not a byte and not mcr's.
	for _, flags := range [][]string{{"-t"}, {"-t", "--init"}} {
		args := append(append([]string{"run", "--rm"}, flags...), probeRef, "/bin/probe", "tty-int")
		out, code := interact(t, "\x03", args...)
		if code != 0 || !strings.Contains(out, "got INT") {
			t.Errorf("%v: Ctrl-C: exit %d, output %q", flags, code, out)
		}
	}
	// A line typed on the terminal is echoed and read.
	cmd := exec.Command(mcrBin, "run", "--rm", "-t", probeRef, "/bin/probe", "readline")
	cmd.Env = mcrEnv()
	cmd.Stdin = strings.NewReader("hello\n")
	b, err := cmd.CombinedOutput()
	out := strings.ReplaceAll(string(b), "\r", "")
	if err != nil || !strings.Contains(out, "hello\ngot hello") {
		t.Errorf("readline: err %v, output %q", err, out)
	}
}

func TestExecTerminal(t *testing.T) {
	requireRoot(t)
	startSleeper(t, "tty1")
	startSleeper(t, "tty2", "--userns", "auto")

	for _, tc := range []struct {
		name, container string
		flags           []string
		want            map[string]string
	}{
		// Allocated from the container's devpts: the container's own
		// process holds none, so it is pts 0 in there too.
		{"root", "tty1", []string{"-t"}, with(terminal, "owner", "0")},
		{"user", "tty1", []string{"-t", "-u", "app"}, with(terminal, "owner", "1000")},
		{"userns", "tty2", []string{"-t"}, with(terminal, "owner", "0")},
		{"userns user", "tty2", []string{"-it", "-u", "app"}, with(terminal, "owner", "1000")},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := execProbe(t, tc.container, tc.flags, "tty")
			if r.code != 0 {
				t.Fatalf("exit %d: %+v", r.code, r)
			}
			wantFacts(t, tc.name, ttyFacts(t, r.stdout), tc.want)
		})
	}
	if r := execProbe(t, "tty1", nil, "tty"); !strings.Contains(r.stdout, "isatty=false") {
		t.Errorf("exec without -t: %+v", r)
	}
	if r := execProbe(t, "tty1", []string{"-t"}, "exit", "3"); r.code != 3 {
		t.Errorf("exec -t exit code = %d, want 3", r.code)
	}
	for _, name := range []string{"tty1", "tty2"} {
		out, code := interact(t, "\x03", "exec", "-it", name, "/bin/probe", "tty-int")
		if code != 0 || !strings.Contains(out, "got INT") {
			t.Errorf("%s: exec Ctrl-C: exit %d, output %q", name, code, out)
		}
	}
}
