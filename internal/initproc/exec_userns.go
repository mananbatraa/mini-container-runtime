package initproc

import (
	"encoding/json"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/rawproc"
)

// joinWithFork starts a second helper inside the container's user
// namespace (and its ipc, uts, net and cgroup ones) and returns it.
//
// The kernel lets only a single-threaded process join a user namespace,
// and a Go program never is one. So this helper forks a raw child (one
// thread, no Go runtime activity) that joins the user namespace first,
// becomes its root, joins the others, and execs this binary again as
// "__exec" with Joined set. That second helper joins the remaining pid and
// mount namespaces like the plain path does and carries on the same way:
// resolve the user, confine, fork the command, wait. This helper only
// relays signals to it and passes its exit status on.
func joinWithFork(cfg *ExecConfig) (*os.Process, error) {
	userNS := []nsType{{"user", unix.CLONE_NEWUSER}}
	fds, err := openNamespaces(cfg.Pid, cfg.PidStart, append(userNS, execNamespaces...))
	if err != nil {
		return nil, err
	}
	defer closeNamespaces(fds)
	if len(fds) == 0 || fds[0].name != "user" {
		return nil, step("join container", fmt.Errorf("process %d shares our user namespace", cfg.Pid))
	}
	for i := range fds {
		if fds[i].fd, err = rawproc.HighFD(fds[i].fd); err != nil {
			return nil, step("open namespace "+fds[i].name, err)
		}
	}
	// The binary is opened now: after joining the mount namespace no host
	// path is reachable, and execveat needs none.
	exe, err := unix.Open("/proc/self/exe", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, step("open self", err)
	}
	if exe, err = rawproc.HighFD(exe); err != nil {
		return nil, step("open self", err)
	}
	defer func() { _ = unix.Close(exe) }()

	// The second helper reads its config from fd 3 like this one did. It
	// joins the pid and mount namespaces itself, on its locked thread, from
	// fds 5 and 6: a process whose children go to another pid namespace may
	// not create threads, which the Go runtime must do while starting, and
	// in the container's mount namespace this binary's dynamic loader (in
	// a cgo build) could not be found by exec.
	next := *cfg
	next.Joined = true
	ops := []rawproc.Op{rawproc.Setns(fds[0].fd, fds[0].flag, "user"), rawproc.BecomeRoot()}
	inheritFD := 5
	for _, n := range fds[1:] {
		if n.flag == unix.CLONE_NEWPID || n.flag == unix.CLONE_NEWNS {
			next.Inherited = append(next.Inherited, InheritedNS{Name: n.name, Flag: n.flag, FD: inheritFD})
			ops = append(ops, rawproc.Dup(n.fd, inheritFD))
			inheritFD++
			continue
		}
		ops = append(ops, rawproc.Setns(n.fd, n.flag, n.name))
	}
	b, err := json.Marshal(next)
	if err != nil {
		return nil, step("encode config", err)
	}
	var p [2]int
	if err := unix.Pipe2(p[:], unix.O_CLOEXEC); err != nil {
		return nil, step("config pipe", err)
	}
	cfgR, err := rawproc.HighFD(p[0])
	if err != nil {
		_ = unix.Close(p[1])
		return nil, step("config pipe", err)
	}
	defer func() { _ = unix.Close(cfgR) }()
	cfgW := os.NewFile(uintptr(p[1]), "exec-config")
	go func() {
		_, _ = cfgW.Write(b)
		_ = cfgW.Close()
	}()

	ops = append(ops,
		rawproc.Dup(cfgR, ConfigFD),
		rawproc.Dup(ErrorFD, ErrorFD), // keep the error pipe across exec
	)
	pid, err := rawproc.Start(&rawproc.Program{
		Ops:  ops,
		Exec: &rawproc.Exec{FD: exe, Argv: os.Args[:2], Env: []string{}},
	})
	if err != nil {
		return nil, step("join container", err)
	}
	return os.FindProcess(pid)
}
