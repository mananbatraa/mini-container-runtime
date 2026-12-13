package initproc

import (
	"fmt"
	"os"
	"os/signal"
	"syscall"

	"golang.org/x/sys/unix"
)

// superviseChild is --init: instead of exec'ing the command, init forks
// it and stays as PID 1, which a shell or an application seldom does
// well. PID 1 of a pid namespace inherits every orphan in it, and a PID 1
// that never waits for them leaves zombies that keep holding pids (and
// count against pids.max); the kernel also delivers no signal to PID 1
// that it has no handler for, so `mcr stop` on a program that doesn't
// handle SIGTERM waits for the SIGKILL. The supervisor reaps every child
// and forwards every signal to the command, and when the command exits it
// exits with the same status, which takes the rest of the namespace down
// with it.
//
// It runs confined and as the container's user, like the command would
// have: everything was applied to init already. On success it never
// returns.
//
// With tty the command gets a new session with fd 0 (the terminal init
// set up) as its controlling terminal, so it, not init, is the terminal's
// foreground process group.
func superviseChild(path string, args, env []string, tty bool) error {
	// Subscribe before the fork so no signal or child exit is missed.
	// SIGCHLD gets its own one-slot channel: a wake-up that finds the slot
	// full is redundant, because each wake drains every exited child.
	chld := make(chan os.Signal, 1)
	signal.Notify(chld, syscall.SIGCHLD)
	sigs := make(chan os.Signal, 64)
	signal.Notify(sigs)
	pid, err := syscall.ForkExec(path, args, &syscall.ProcAttr{
		Env:   env,
		Files: []uintptr{0, 1, 2},
		Sys:   &syscall.SysProcAttr{Setsid: tty, Setctty: tty, Ctty: 0},
	})
	if err != nil {
		return step("exec", fmt.Errorf("%s: %w", args[0], err))
	}
	// The command is running: closing the error pipe tells the host so.
	_ = unix.Close(ErrorFD)

	for {
		select {
		case s := <-sigs:
			if sig, ok := forwardable(s); ok {
				_ = unix.Kill(pid, sig)
			}
		case <-chld:
		}
		if status, done := reapAll(pid); done {
			os.Exit(status)
		}
	}
}

// forwardable reports whether a signal init received goes on to the
// command. SIGCHLD is init's own business, and SIGURG is how the Go
// runtime preempts goroutines, so it arrives at init all the time.
func forwardable(s os.Signal) (unix.Signal, bool) {
	sig, ok := s.(syscall.Signal)
	if !ok || sig == syscall.SIGCHLD || sig == syscall.SIGURG {
		return 0, false
	}
	return sig, true
}

// reapAll waits for every child that has exited. When the command is one
// of them it returns the exit status to pass on.
func reapAll(command int) (status int, done bool) {
	for {
		var ws unix.WaitStatus
		pid, err := unix.Wait4(-1, &ws, unix.WNOHANG, nil)
		if err == unix.EINTR {
			continue
		}
		if err != nil || pid <= 0 {
			return 0, false
		}
		if pid == command {
			return ExitStatus(ws), true
		}
	}
}

// ExitStatus is the shell's view of a wait status: the exit code, or 128
// plus the signal that killed the process.
func ExitStatus(ws unix.WaitStatus) int {
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ws.ExitStatus()
}
