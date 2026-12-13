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
	// UserNamespace is true when the container has its own user namespace,
	// which a multithreaded process cannot join (see joinWithFork).
	UserNamespace bool `json:"userNamespace,omitempty"`
	// Tty is set when the helper's stdin, stdout and stderr are the slave
	// of a terminal from the container's devpts (mcr exec -t): the command
	// gets a new session with it as its controlling terminal.
	Tty bool `json:"tty,omitempty"`
	// Joined is set for the second helper that joinWithFork starts already
	// inside every namespace.
	Joined bool `json:"joined,omitempty"`
	// Inherited are namespaces the second helper joins itself, on its
	// locked thread, from descriptors it inherited (see joinWithFork).
	Inherited []InheritedNS `json:"inherited,omitempty"`
}

// InheritedNS is a namespace open at FD in the second exec helper.
type InheritedNS struct {
	Name string `json:"name"`
	Flag int    `json:"flag"`
	FD   int    `json:"fd"`
}

// Namespaces are joined in this order. The mount namespace comes last:
// after it, /proc/<pid> paths on the host are no longer reachable.
type nsType struct {
	name string
	flag int
}

var execNamespaces = []nsType{
	{"ipc", unix.CLONE_NEWIPC},
	{"uts", unix.CLONE_NEWUTS},
	{"net", unix.CLONE_NEWNET},
	{"cgroup", unix.CLONE_NEWCGROUP},
	{"pid", unix.CLONE_NEWPID},
	{"mnt", unix.CLONE_NEWNS},
}

// ExecMain is the body of the exec helper ("mcr __exec"). The host started
// it inside the container's cgroup; it joins the container's namespaces on
// one locked OS thread, confines the process like the container's init and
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
	proc, err := startExec()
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
			_ = proc.Signal(s)
		}
	}()
	st, err := proc.Wait()
	signal.Stop(sigs)
	if err != nil {
		_, _ = fmt.Fprintln(os.Stderr, "mcr exec:", err)
		os.Exit(125)
	}
	ws := st.Sys().(syscall.WaitStatus)
	if ws.Signaled() {
		os.Exit(128 + int(ws.Signal()))
	}
	os.Exit(ws.ExitStatus())
}

func startExec() (*os.Process, error) {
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
	switch {
	case cfg.Joined:
		if err := joinInherited(cfg.Inherited); err != nil {
			return nil, err
		}
	case cfg.UserNamespace:
		return joinWithFork(&cfg)
	default:
		if err := joinNamespaces(cfg.Pid, cfg.PidStart); err != nil {
			return nil, err
		}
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
	if cfg.Tty {
		// Give the terminal to the user the command runs as, as init does
		// for run -t (the host opened it, so the host's root owns it).
		if err := unix.Fchown(0, id.UID, id.GID); err != nil {
			return nil, step("terminal", fmt.Errorf("chown pty: %w", err))
		}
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
			Setsid:     cfg.Tty,
			Setctty:    cfg.Tty,
			Ctty:       0, // the child's stdin
			// No Pdeathsig: Go's child kills itself when getppid() differs
			// from the forking pid, and across a pid namespace it is 0.
		},
	}
	// Started from the locked thread, so the child gets its namespaces,
	// root, capabilities and seccomp filter.
	if err := cmd.Start(); err != nil {
		return nil, step("exec", fmt.Errorf("%s: %w", cfg.Args[0], unwrapPathError(err)))
	}
	return cmd.Process, nil
}

func unwrapPathError(err error) error {
	var pe *os.PathError
	if errors.As(err, &pe) {
		return pe.Err
	}
	return err
}

type nsFD struct {
	name string
	flag int
	fd   int
}

func closeNamespaces(fds []nsFD) {
	for _, n := range fds {
		_ = unix.Close(n.fd)
	}
}

// joinNamespaces moves the calling thread into the namespaces of pid.
func joinNamespaces(pid int, pidStart uint64) error {
	fds, err := openNamespaces(pid, pidStart, execNamespaces)
	if err != nil {
		return err
	}
	defer closeNamespaces(fds)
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

// joinInherited joins namespaces from inherited descriptors on the
// calling (locked) thread, like joinNamespaces.
func joinInherited(list []InheritedNS) error {
	defer func() {
		for _, n := range list {
			_ = unix.Close(n.FD)
		}
	}()
	if len(list) == 0 {
		return nil
	}
	if err := unix.Unshare(unix.CLONE_FS); err != nil {
		return step("unshare fs", err)
	}
	for _, n := range list {
		if err := unix.Setns(n.FD, n.Flag); err != nil {
			return step("join namespace "+n.Name, err)
		}
	}
	return nil
}

// openNamespaces opens the namespaces of pid that differ from ours.
func openNamespaces(pid int, pidStart uint64, which []nsType) (fds []nsFD, err error) {
	defer func() {
		if err != nil {
			closeNamespaces(fds)
		}
	}()
	for _, ns := range which {
		target := fmt.Sprintf("/proc/%d/ns/%s", pid, ns.name)
		same, err := sameNamespace(target, "/proc/thread-self/ns/"+ns.name)
		if err != nil {
			if errors.Is(err, os.ErrNotExist) && ns.name == "cgroup" {
				continue // kernel without cgroup namespaces
			}
			return fds, step("open namespace "+ns.name, err)
		}
		if same {
			continue // e.g. --net host shares ours
		}
		fd, err := unix.Open(target, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err != nil {
			return fds, step("open namespace "+ns.name, err)
		}
		fds = append(fds, nsFD{ns.name, ns.flag, fd})
	}
	// The fds are open; if init is still the same process now, they are its.
	if start, err := procfs.StartTime(pid); err != nil || start != pidStart {
		return fds, step("join container", errors.New("the container is no longer running"))
	}
	return fds, nil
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
