package initproc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
)

// ExecConfig describes a process to start inside a running container.
type ExecConfig struct {
	// Pid and PidStart identify the container's init (PidStart guards
	// against the pid having been reused by an unrelated process).
	Pid      int              `json:"pid"`
	PidStart uint64           `json:"pidStart"`
	Args     []string         `json:"args"`
	Env      []string         `json:"env"`
	Cwd      string           `json:"cwd"`
	User     string           `json:"user,omitempty"`
	Hostname string           `json:"hostname"`
	Security security.Profile `json:"security"`
}

// Namespaces are joined in this order. The mount namespace comes last:
// after it, /proc/<pid> paths on the host are no longer reachable.
var execNamespaces = []struct {
	name string
	flag int
}{
	{"ipc", unix.CLONE_NEWIPC},
	{"uts", unix.CLONE_NEWUTS},
	{"net", unix.CLONE_NEWNET},
	{"cgroup", unix.CLONE_NEWCGROUP},
	{"pid", unix.CLONE_NEWPID},
	{"mnt", unix.CLONE_NEWNS},
}

// ExecMain is the body of the exec helper ("mcr __exec"). The host started
// it inside the container's cgroup; it joins the container's namespaces on
// one locked OS thread, confines that thread like the container's init and
// forks the command from it, so the command inherits all of that. The
// helper itself stays outside the container's pid namespace, waits for the
// command, forwards signals to it and exits with its status.
//
// A multithreaded Go program cannot join a mount namespace (the kernel
// refuses while threads share one fs_struct), which is why runc does this
// in C before the Go runtime starts. Here the locked thread first
// unshares its fs_struct (CLONE_FS) and then joins on its own.
func ExecMain() {
	runtime.LockOSThread() // never unlocked: the thread dies with the helper
	errPipe := os.NewFile(ErrorFD, "exec-error")
	unix.CloseOnExec(ErrorFD)
	cmd, err := startExec()
	if err != nil {
		var ie *Error
		if !errors.As(err, &ie) {
			ie = &Error{Step: "exec", Message: err.Error()}
		}
		_ = json.NewEncoder(errPipe).Encode(ie)
		_ = errPipe.Close()
		os.Exit(127)
	}
	_ = errPipe.Close() // success: the host stops waiting for an error

	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT,
		syscall.SIGUSR1, syscall.SIGUSR2, syscall.SIGWINCH)
	go func() {
		for s := range sigs {
			_ = cmd.Process.Signal(s)
		}
	}()
	err = cmd.Wait()
	signal.Stop(sigs)
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			ws := ee.Sys().(syscall.WaitStatus)
			if ws.Signaled() {
				os.Exit(128 + int(ws.Signal()))
			}
			os.Exit(ws.ExitStatus())
		}
		_, _ = fmt.Fprintln(os.Stderr, "mcr exec:", err)
		os.Exit(125)
	}
	os.Exit(0)
}

func startExec() (*exec.Cmd, error) {
	cfgFile := os.NewFile(ConfigFD, "exec-config")
	b, err := io.ReadAll(cfgFile)
	_ = cfgFile.Close()
	if err != nil {
		return nil, step("read config", err)
	}
	var cfg ExecConfig
	if err := json.Unmarshal(b, &cfg); err != nil {
		return nil, step("decode config", err)
	}
	if len(cfg.Args) == 0 {
		return nil, step("config", errors.New("no command"))
	}
	if err := joinNamespaces(cfg.Pid, cfg.PidStart); err != nil {
		return nil, err
	}

	// From here on paths resolve inside the container.
	id, err := ResolveUserInRoot(cfg.User)
	if err != nil {
		return nil, step("resolve user", err)
	}
	env := withDefaults(cfg.Env, id.Home, cfg.Hostname)
	cwd := cfg.Cwd
	if cwd == "" {
		cwd = "/"
	}
	if fi, err := os.Stat(cwd); err != nil || !fi.IsDir() {
		return nil, step("working directory", fmt.Errorf("%s is not a directory in the container", cwd))
	}
	path, err := LookPath(cfg.Args[0], envValue(env, "PATH"))
	if err != nil {
		return nil, step("exec", err)
	}
	if err := security.Apply(cfg.Security); err != nil {
		return nil, step("security", err)
	}
	groups := make([]uint32, 0, len(id.Groups))
	for _, g := range id.Groups {
		groups = append(groups, uint32(g))
	}
	cmd := &exec.Cmd{
		Path: path, Args: cfg.Args, Env: env, Dir: cwd,
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr,
		SysProcAttr: &syscall.SysProcAttr{
			Credential: &syscall.Credential{Uid: uint32(id.UID), Gid: uint32(id.GID), Groups: groups},
			// No Pdeathsig: Go's child kills itself when getppid() differs
			// from the forking pid, and across a pid namespace it is 0.
		},
	}
	// Started from this locked thread, so the child gets its namespaces,
	// root, capabilities and seccomp filter.
	if err := cmd.Start(); err != nil {
		return nil, step("exec", fmt.Errorf("%s: %w", cfg.Args[0], unwrapPathError(err)))
	}
	return cmd, nil
}

func unwrapPathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

// joinNamespaces moves the calling thread into the namespaces of pid.
func joinNamespaces(pid int, pidStart uint64) error {
	type nsFD struct {
		name string
		flag int
		fd   int
	}
	var fds []nsFD
	defer func() {
		for _, n := range fds {
			_ = unix.Close(n.fd)
		}
	}()
	for _, ns := range execNamespaces {
		target := fmt.Sprintf("/proc/%d/ns/%s", pid, ns.name)
		same, err := sameNamespace(target, "/proc/thread-self/ns/"+ns.name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && ns.name == "cgroup" {
				continue // kernel without cgroup namespaces
			}
			return step("open namespace "+ns.name, err)
		}
		if same {
			continue // e.g. --net host shares ours
		}
		fd, err := unix.Open(target, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return step("open namespace "+ns.name, err)
		}
		fds = append(fds, nsFD{ns.name, ns.flag, fd})
	}
	// The fds are open; if init is still the same process now, they are its.
	if start, err := procfs.StartTime(pid); err != nil || start != pidStart {
		return step("join container", errors.New("the container is no longer running"))
	}
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return step("unshare fs", err)
	}
	for _, n := range fds {
		if err := unix.Setns(n.fd, n.flag); err != nil {
			return step("join namespace "+n.name, err)
		}
	}
	return nil
}

func sameNamespace(a, b string) (bool, error) {
	var sa, sb unix.Stat_t
	if err := unix.Stat(a, &sa); err != nil {
		return false, &os.PathError{Op: "stat", Path: a, Err: err}
	}
	if err := unix.Stat(b, &sb); err != nil {
		return false, &os.PathError{Op: "stat", Path: b, Err: err}
	}
	return sa.Dev == sb.Dev && sa.Ino == sb.Ino, nil
}

func envValue(env []string, key string) string {
	for i := len(env) - 1; i >= 0; i-- {
		if k, v, ok := strings.Cut(env[i], "="); ok && k == key {
			return v
		}
	}
	return ""
}

// LookPath finds an executable like a shell would, using the given PATH
// instead of the helper's own environment.
func LookPath(file, pathEnv string) (string, error) {
	if strings.Contains(file, "/") {
		if err := isExecutable(file); err != nil {
			return "", fmt.Errorf("%s: %w", file, err)
		}
		return file, nil
	}
	for _, dir := range filepath.SplitList(pathEnv) {
		if dir == "" {
			dir = "."
		}
		p := filepath.Join(dir, file)
		if isExecutable(p) == nil {
			return p, nil
		}
	}
	return "", fmt.Errorf("%q: executable file not found in $PATH", file)
}

func isExecutable(p string) error {
	fi, err := os.Stat(p)
	if err != nil {
		return unwrapPathError(err)
	}
	if fi.IsDir() || fi.Mode()&0o111 == 0 {
		return unix.EACCES
	}
	return nil
}
