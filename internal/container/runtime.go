package container

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	netpkg "github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/overlay"
	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
	"github.com/mananbatraa/mini-container-runtime/internal/pty"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
	"github.com/mananbatraa/mini-container-runtime/internal/userns"
)

// InitArg is the hidden subcommand that makes the binary act as init.
const InitArg = "__init"

// Runtime ties the image store, container store and cgroups together.
type Runtime struct {
	Images     *image.Store
	Containers *Store
	// Cgroups may be nil when no cgroup2 hierarchy exists; containers then
	// run without limits (and asking for limits is an error).
	Cgroups *cgroups.Manager
	// InitPath is re-executed as the container's init (default /proc/self/exe).
	InitPath string
	// Network attaches bridge-mode containers; nil refuses them.
	Network *netpkg.Manager
}

// CreateOptions are the user's choices for a new container.
type CreateOptions struct {
	Name       string
	Image      *image.Image
	ImageRef   string
	Entrypoint []string // overrides the image's when not nil
	Cmd        []string // overrides the image's when not empty
	Env        []string // added to / overriding the image's
	Cwd        string
	User       string
	Hostname   string
	Network    string
	Ports      []netpkg.Port
	// PublishAll adds every port the image exposes, on a host port picked
	// at start (run -P); a port -p already maps is left as -p says.
	PublishAll bool
	Resources  cgroups.Resources
	Mounts     []initproc.Mount
	Readonly   bool
	Init       bool
	AutoRemove bool
	Tty        bool
	Security   security.Profile
	// UserNS gives the container its own user namespace with these
	// mappings; with UserNSAuto a free 65536-id block is picked instead.
	UserNS     userns.Config
	UserNSAuto bool
}

// Create records a new container; nothing runs yet.
func (r *Runtime) Create(o CreateOptions) (*Container, error) {
	if o.Image == nil {
		return nil, errors.New("no image")
	}
	if err := o.Resources.Validate(); err != nil {
		return nil, err
	}
	if err := o.Security.Validate(); err != nil {
		return nil, err
	}
	if len(o.Resources.Controllers()) > 0 && r.Cgroups == nil {
		return nil, errors.New("resource limits need cgroup v2, which is not mounted")
	}
	network := o.Network
	if network == "" {
		network = NetworkNone
	}
	switch network {
	case NetworkNone, NetworkHost, NetworkBridge:
	default:
		return nil, fmt.Errorf("unknown network mode %q (want none, bridge or host)", network)
	}
	if len(o.Ports) > 0 && network != NetworkBridge {
		return nil, errors.New("publishing ports (-p) needs --net bridge")
	}
	if o.PublishAll {
		if network != NetworkBridge {
			return nil, errors.New("publishing exposed ports (-P) needs --net bridge")
		}
		ports, err := publishExposed(o.Ports, o.Image.Config.ExposedPorts)
		if err != nil {
			return nil, err
		}
		o.Ports = ports
	}
	if err := netpkg.CheckPorts(o.Ports); err != nil {
		return nil, err
	}
	if o.UserNSAuto && o.UserNS.Enabled() {
		return nil, errors.New("--userns auto and explicit id mappings are mutually exclusive")
	}
	if err := o.UserNS.Validate(); err != nil {
		return nil, fmt.Errorf("user namespace: %w", err)
	}
	if (o.UserNSAuto || o.UserNS.Enabled()) && network == NetworkHost {
		// The host's network namespace belongs to the host's user
		// namespace: a remapped root could not configure it anyway, and
		// sysfs for it can't be mounted from inside.
		return nil, errors.New("--net host needs --userns host")
	}
	for _, m := range o.Mounts {
		if !strings.HasPrefix(m.Source, "/") || !strings.HasPrefix(m.Target, "/") {
			return nil, fmt.Errorf("bind mount %s:%s: both paths must be absolute", m.Source, m.Target)
		}
		if m.IDMap && !o.UserNSAuto && !o.UserNS.Enabled() {
			// Without a user namespace the container's ids are the host's:
			// there is nothing to shift.
			return nil, fmt.Errorf("bind mount %s:%s: idmap needs a user namespace (--userns auto or --uidmap)", m.Source, m.Target)
		}
		if m.TreeFD != 0 {
			return nil, fmt.Errorf("bind mount %s:%s: tree fds are set at start", m.Source, m.Target)
		}
	}
	id := NewID()
	name := o.Name
	if name == "" {
		name = RandomName() + "_" + id[:4]
	} else if err := ValidateName(name); err != nil {
		return nil, err
	}
	args := MergeArgs(o.Image.Config.Entrypoint, o.Image.Config.Cmd, o.Entrypoint, o.Cmd)
	if len(args) == 0 {
		return nil, errors.New("no command specified and the image has no Entrypoint or Cmd")
	}
	cwd := o.Cwd
	if cwd == "" {
		cwd = o.Image.Config.WorkingDir
	}
	if cwd == "" {
		cwd = "/"
	}
	if !strings.HasPrefix(cwd, "/") {
		return nil, fmt.Errorf("working directory %q is not absolute", cwd)
	}
	user := o.User
	if user == "" {
		user = o.Image.Config.User
	}
	hostname := o.Hostname
	if hostname == "" {
		hostname = id[:12]
	}
	cfg := Config{
		ID: id, Name: name, Image: o.ImageRef, ImageID: o.Image.ID,
		DiffIDs: o.Image.DiffIDs, Args: args, Env: MergeEnv(o.Image.Config.Env, o.Env),
		Cwd: cwd, User: user, Hostname: hostname, Network: network, Ports: o.Ports,
		Resources: o.Resources, Mounts: o.Mounts, Readonly: o.Readonly, Init: o.Init,
		AutoRemove: o.AutoRemove, Tty: o.Tty, Security: o.Security, UserNS: o.UserNS,
		CreatedAt: time.Now().UTC(),
	}
	if !o.UserNSAuto {
		return r.Containers.Create(cfg)
	}
	return r.Containers.CreateWith(cfg, func(existing []*Container, cfg *Config) error {
		used := make([]userns.Config, 0, len(existing))
		for _, c := range existing {
			used = append(used, c.UserNS)
		}
		m, err := userns.Auto(userns.AutoBase, userns.AutoSize, used)
		if err != nil {
			return err
		}
		cfg.UserNS = m
		return nil
	})
}

// publishExposed appends to ports a mapping with a host port to pick for
// each exposed port that ports doesn't already map.
func publishExposed(ports []netpkg.Port, exposed map[string]struct{}) ([]netpkg.Port, error) {
	all, err := netpkg.ExposedPorts(exposed)
	if err != nil {
		return nil, err
	}
	out := append([]netpkg.Port(nil), ports...)
	for _, e := range all {
		mapped := false
		for _, p := range ports {
			mapped = mapped || (p.ContainerPort == e.ContainerPort && p.Proto == e.Proto)
		}
		if !mapped {
			out = append(out, e)
		}
	}
	return out, nil
}

// MergeArgs combines image and user entrypoint/cmd the way Docker does:
// a user entrypoint replaces the image's and drops the image's cmd; a user
// cmd replaces the image's cmd.
func MergeArgs(imgEntrypoint, imgCmd, userEntrypoint, userCmd []string) []string {
	entry := imgEntrypoint
	cmd := imgCmd
	if userEntrypoint != nil {
		entry = userEntrypoint
		cmd = nil
	}
	if len(userCmd) > 0 {
		cmd = userCmd
	}
	return append(append([]string{}, entry...), cmd...)
}

// MergeEnv overlays user KEY=VALUE pairs on the image's, keeping order.
func MergeEnv(base, override []string) []string {
	out := append([]string{}, base...)
	index := map[string]int{}
	for i, kv := range out {
		k, _, _ := strings.Cut(kv, "=")
		index[k] = i
	}
	for _, kv := range override {
		k, _, _ := strings.Cut(kv, "=")
		if i, ok := index[k]; ok {
			out[i] = kv
			continue
		}
		index[k] = len(out)
		out = append(out, kv)
	}
	return out
}

// Stdio connects a container's standard streams.
type Stdio struct {
	In       io.Reader
	Out, Err io.Writer
}

// Process is a started container.
type Process struct {
	cmd *exec.Cmd
	cg  *cgroups.Cgroup
	c   *Container
	// Console is the master of the container's terminal (Tty only); the
	// caller relays it and closes it.
	Console *os.File
}

// Pid is the container's init pid as seen from the host.
func (p *Process) Pid() int { return p.cmd.Process.Pid }

// cloneFlags returns the namespaces a container gets.
func cloneFlags(c *Container, withCgroupNS bool) uintptr {
	flags := uintptr(unix.CLONE_NEWPID | unix.CLONE_NEWNS | unix.CLONE_NEWUTS | unix.CLONE_NEWIPC)
	if c.UserNS.Enabled() {
		flags |= unix.CLONE_NEWUSER
	}
	if c.Network != NetworkHost {
		flags |= unix.CLONE_NEWNET
	}
	if withCgroupNS {
		flags |= unix.CLONE_NEWCGROUP
	}
	return flags
}

// Start launches the container. It returns once the user's command has
// been exec'd, or with init's error if setup failed.
func (r *Runtime) Start(c *Container, stdio Stdio) (*Process, error) {
	if c.State.Status != Created {
		return nil, fmt.Errorf("container %s is %s, not created", c.Name, c.State.Status)
	}
	var cg *cgroups.Cgroup
	if r.Cgroups != nil {
		var err error
		if cg, err = r.Cgroups.Create(c.ID, c.Resources); err != nil {
			return nil, r.failStart(c, nil, err)
		}
	}

	initPath := r.InitPath
	if initPath == "" {
		initPath = "/proc/self/exe"
	}
	rootfs := r.Containers.RootfsPath(c.ID)
	mounts := c.Mounts
	var trees []*os.File
	defer func() {
		for _, f := range trees {
			_ = f.Close()
		}
	}()
	if c.UserNS.Enabled() {
		var err error
		trees, mounts, err = r.prepareShiftedMounts(c)
		if err != nil {
			return nil, r.failStart(c, cg, fmt.Errorf("root filesystem: %w", err))
		}
		// init's mount namespace is a copy of ours taken at clone; once it
		// is running the host's copy is not needed.
		defer func() { _ = overlay.Unmount(rootfs) }()
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return nil, r.failStart(c, cg, err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		return nil, r.failStart(c, cg, err)
	}
	defer func() { _ = errR.Close() }()

	cmd := exec.Command(initPath, InitArg)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdio.In, stdio.Out, stdio.Err
	// One P keeps init's Go runtime to a few threads. They count against
	// pids.max, and with --init init stays for the container's lifetime.
	cmd.Env = []string{"GOMAXPROCS=1"}
	// fds 3 and 4, then the idmapped bind mount trees (TreeFD says which).
	cmd.ExtraFiles = append([]*os.File{cfgR, errW}, trees...)
	consoleFD := 0
	var consoleSock, initConsole *os.File
	if c.Tty {
		// init sends the terminal's master back over this socket.
		consoleSock, initConsole, err = consoleSocket()
		if err != nil {
			_ = cfgR.Close()
			_ = cfgW.Close()
			_ = errW.Close()
			return nil, r.failStart(c, cg, fmt.Errorf("console socket: %w", err))
		}
		defer func() { _ = consoleSock.Close() }()
		defer func() { _ = initConsole.Close() }()
		consoleFD = 3 + len(cmd.ExtraFiles)
		cmd.ExtraFiles = append(cmd.ExtraFiles, initConsole)
		// The terminal is the command's only stdio.
		cmd.Stdin, cmd.Stdout, cmd.Stderr = nil, nil, nil
	}
	cmd.SysProcAttr = &syscall.SysProcAttr{Cloneflags: cloneFlags(c, cg != nil)}
	if c.UserNS.Enabled() {
		setUserNS(cmd.SysProcAttr, c.UserNS)
	}
	if cg != nil {
		fd, err := cg.OpenFD()
		if err != nil {
			_ = cfgR.Close()
			_ = cfgW.Close()
			_ = errW.Close()
			return nil, r.failStart(c, cg, fmt.Errorf("open cgroup: %w", err))
		}
		defer func() { _ = unix.Close(fd) }()
		// clone3(CLONE_INTO_CGROUP): limits apply from the first instruction.
		cmd.SysProcAttr.UseCgroupFD = true
		cmd.SysProcAttr.CgroupFD = fd
	}
	startErr := cmd.Start()
	_ = cfgR.Close()
	_ = errW.Close()
	if initConsole != nil {
		// Only init holds it now: if init ends without sending a terminal,
		// our receive sees end of file instead of waiting.
		_ = initConsole.Close()
	}
	if startErr != nil {
		_ = cfgW.Close()
		return nil, r.failStart(c, cg, fmt.Errorf("start init: %w", startErr))
	}
	pid := cmd.Process.Pid
	start, _ := procfs.StartTime(pid)

	// init waits for its config, so its namespaces exist and nothing runs
	// in them yet: the host wires up the network now.
	var attachment *netpkg.Attachment
	var netMounts []initproc.Mount
	if c.Network == NetworkBridge {
		var err error
		attachment, netMounts, err = r.attachNetwork(c, pid, start)
		if err != nil {
			_ = cfgW.Close() // init reads EOF and exits
			_ = cmd.Wait()
			return nil, r.failStart(c, cg, fmt.Errorf("network: %w", err))
		}
	}

	initCfg := initproc.Config{
		ID: c.ID, Hostname: c.Hostname,
		Rootfs: rootfs,
		Layout: overlay.Layout{
			Lower: r.Images.LayerDirs(&image.Image{DiffIDs: c.DiffIDs}),
			Upper: r.Containers.UpperPath(c.ID),
			Work:  r.Containers.WorkPath(c.ID),
		},
		Args: c.Args, Env: c.Env, Cwd: c.Cwd, User: c.User,
		NewNetwork:      c.Network != NetworkHost,
		CgroupNamespace: cg != nil,
		ReadonlyRootfs:  c.Readonly,
		Init:            c.Init,
		// The generated /etc files go first: a user's -v can override them.
		Mounts:        append(netMounts, mounts...),
		Security:      c.Security,
		UserNamespace: c.UserNS.Enabled(),
		RootfsMounted: c.UserNS.Enabled(),
		ConsoleFD:     consoleFD,
	}
	encErr := json.NewEncoder(cfgW).Encode(initCfg)
	_ = cfgW.Close()

	// init closes the error pipe by exec'ing; anything written is a failure.
	msg, _ := io.ReadAll(errR)
	if len(msg) > 0 || encErr != nil {
		_ = cmd.Wait()
		var ie initproc.Error
		err := encErr
		if err == nil {
			if jerr := json.Unmarshal(msg, &ie); jerr == nil {
				err = &ie
			} else {
				err = errors.New(strings.TrimSpace(string(msg)))
			}
		}
		return nil, r.failStart(c, cg, fmt.Errorf("container init: %w", err))
	}

	var console *os.File
	if consoleSock != nil {
		// init sent the master before exec'ing, so it is already queued.
		if console, err = receiveConsole(consoleSock); err != nil {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
			return nil, r.failStart(c, cg, fmt.Errorf("terminal: %w", err))
		}
	}
	st, err := r.Containers.UpdateState(c.ID, func(s *State) {
		s.Status, s.Pid, s.PidStart, s.MonitorPid = Running, pid, start, os.Getpid()
		s.StartedAt = time.Now().UTC()
		s.Error = ""
		s.Network = attachment
	})
	if err != nil {
		if console != nil {
			_ = console.Close()
		}
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return nil, r.failStart(c, cg, err)
	}
	c.State = st
	return &Process{cmd: cmd, cg: cg, c: c, Console: console}, nil
}

// consoleSocket returns a connected pair of unix sockets: ours, and the
// one init inherits.
func consoleSocket() (ours, theirs *os.File, err error) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, nil, err
	}
	return os.NewFile(uintptr(fds[0]), "console"), os.NewFile(uintptr(fds[1]), "console-init"), nil
}

// receiveConsole reads the master init sent. A timeout guards against an
// init that exec'd without sending one.
func receiveConsole(sock *os.File) (*os.File, error) {
	rc, err := sock.SyscallConn()
	if err != nil {
		return nil, err
	}
	fd := -1
	var recvErr error
	err = rc.Control(func(s uintptr) {
		tv := unix.Timeval{Sec: 5}
		if recvErr = unix.SetsockoptTimeval(int(s), unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); recvErr != nil {
			return
		}
		fd, recvErr = pty.RecvFD(int(s))
	})
	if err != nil {
		return nil, err
	}
	if recvErr != nil {
		return nil, recvErr
	}
	return pty.NewMaster(fd)
}

// failStart records a failed start and cleans up.
func (r *Runtime) failStart(c *Container, cg *cgroups.Cgroup, cause error) error {
	if cg != nil {
		_ = cg.Destroy(5 * time.Second)
	}
	r.detachNetwork(c)
	st, err := r.Containers.UpdateState(c.ID, func(s *State) {
		s.Status, s.ExitCode, s.Error = Stopped, 127, cause.Error()
		s.FinishedAt = time.Now().UTC()
	})
	if err == nil {
		c.State = st
	}
	return cause
}

// Wait blocks until the container exits, records its exit status and
// removes its cgroup. It returns the exit code (128+N for signal N).
func (r *Runtime) Wait(p *Process) (int, error) {
	err := p.cmd.Wait()
	code := 0
	if err != nil {
		var ee *exec.ExitError
		if !errors.As(err, &ee) {
			return -1, err
		}
		code = ExitCode(ee.Sys().(syscall.WaitStatus))
	}
	oom := false
	if p.cg != nil {
		if s, err := p.cg.Stats(); err == nil && s.OOMKills > 0 {
			oom = true
		}
		_ = p.cg.Destroy(10 * time.Second)
	}
	r.detachNetwork(p.c)
	st, err := r.Containers.UpdateState(p.c.ID, func(s *State) {
		s.Status, s.ExitCode, s.OOMKilled = Stopped, code, oom
		s.FinishedAt = time.Now().UTC()
		s.Network = nil
	})
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return code, err
	}
	p.c.State = st
	return code, nil
}

// ExitCode converts a wait status the way shells do.
func ExitCode(ws syscall.WaitStatus) int {
	if ws.Signaled() {
		return 128 + int(ws.Signal())
	}
	return ws.ExitStatus()
}

// Alive reports whether the container's init process still exists (and is
// the same process, not a reused pid).
func Alive(c *Container) bool {
	if c.State.Status != Running || c.State.Pid <= 0 {
		return false
	}
	start, err := procfs.StartTime(c.State.Pid)
	if err != nil {
		return false
	}
	if start != c.State.PidStart {
		return false
	}
	// A zombie is not running; its monitor just hasn't reaped it yet.
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", c.State.Pid))
	if err != nil {
		return false
	}
	s := string(b)
	if i := strings.LastIndexByte(s, ')'); i >= 0 && len(s) > i+2 {
		return s[i+2] != 'Z'
	}
	return true
}

// DisplayStatus is the status ps shows; a container whose monitor died
// without recording an exit shows as stopped.
func DisplayStatus(c *Container) Status {
	if c.State.Status == Running && !Alive(c) {
		return Stopped
	}
	return c.State.Status
}

// Signal sends sig to the container's init process.
func (r *Runtime) Signal(c *Container, sig syscall.Signal) error {
	if !Alive(c) {
		return fmt.Errorf("container %s is not running", c.Name)
	}
	if sig == syscall.SIGKILL && r.Cgroups != nil {
		if err := r.Cgroups.Load(c.ID).Kill(); err == nil {
			return nil
		}
	}
	return syscall.Kill(c.State.Pid, sig)
}

// Stop sends SIGTERM, waits up to timeout, then SIGKILLs.
func (r *Runtime) Stop(c *Container, timeout time.Duration) error {
	if !Alive(c) {
		return nil
	}
	if err := r.Signal(c, syscall.SIGTERM); err != nil && !errors.Is(err, syscall.ESRCH) {
		return err
	}
	if waitDead(c, timeout) {
		return r.settle(c)
	}
	if err := r.Signal(c, syscall.SIGKILL); err != nil && Alive(c) {
		return err
	}
	if !waitDead(c, 10*time.Second) {
		return fmt.Errorf("container %s did not die after SIGKILL", c.Name)
	}
	return r.settle(c)
}

func waitDead(c *Container, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	for Alive(c) {
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(25 * time.Millisecond)
	}
	return true
}

// settle waits briefly for the monitor to record the exit; if it is gone,
// records one itself so the state is not left as running.
func (r *Runtime) settle(c *Container) error {
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		cur, err := r.Containers.Load(c.ID)
		if errors.Is(err, ErrNotFound) || errors.Is(err, os.ErrNotExist) {
			// Its monitor recorded the exit and removed it (run -d --rm).
			c.State.Status = Stopped
			return nil
		}
		if err != nil {
			return err
		}
		if cur.State.Status != Running {
			c.State = cur.State
			return nil
		}
		if !processExists(cur.State.MonitorPid) {
			break
		}
		time.Sleep(25 * time.Millisecond)
	}
	r.detachNetwork(c)
	st, err := r.Containers.UpdateState(c.ID, func(s *State) {
		if s.Status == Running {
			s.Status, s.ExitCode, s.FinishedAt = Stopped, 137, time.Now().UTC()
			s.Error = "monitor exited before the container"
			s.Network = nil
		}
	})
	if err == nil {
		c.State = st
	}
	if r.Cgroups != nil {
		_ = r.Cgroups.Load(c.ID).Destroy(5 * time.Second)
	}
	return err
}

func processExists(pid int) bool {
	if pid <= 0 {
		return false
	}
	err := syscall.Kill(pid, 0)
	return err == nil || errors.Is(err, syscall.EPERM)
}

// Remove deletes a container. A running one is refused unless force, in
// which case it is killed first.
func (r *Runtime) Remove(c *Container, force bool) error {
	if Alive(c) {
		if !force {
			return fmt.Errorf("container %s is running: stop it first or use --force", c.Name)
		}
		if err := r.Signal(c, syscall.SIGKILL); err != nil && Alive(c) {
			return err
		}
		if !waitDead(c, 10*time.Second) {
			return fmt.Errorf("container %s did not die after SIGKILL", c.Name)
		}
		_ = r.settle(c)
	}
	if r.Cgroups != nil {
		if err := r.Cgroups.Load(c.ID).Destroy(5 * time.Second); err != nil {
			return err
		}
	}
	r.detachNetwork(c)
	// The overlay lives in the container's mount namespace and vanished with
	// it; unmount defensively in case an older layout mounted it on the host.
	_ = overlay.Unmount(r.Containers.RootfsPath(c.ID))
	return r.Containers.Delete(c.ID)
}

// LayerInUse reports whether any container uses the layer, for image GC.
func (r *Runtime) LayerInUse(d digest.Digest) bool {
	all, err := r.Containers.List()
	if err != nil {
		return true // be safe
	}
	for _, c := range all {
		for _, l := range c.DiffIDs {
			if l == d {
				return true
			}
		}
	}
	return false
}
