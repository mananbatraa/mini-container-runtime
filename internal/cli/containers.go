package cli

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/container"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	"github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/pty"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
	"github.com/mananbatraa/mini-container-runtime/internal/units"
	"github.com/mananbatraa/mini-container-runtime/internal/userns"
)

// runOptions holds parsed `mcr run` flags.
type runOptions struct {
	create   container.CreateOptions
	detach   bool
	pull     string
	platform string
}

func (a *app) parseRun(args []string) (*runOptions, error) {
	fs := a.flagSet("run", "[OPTIONS] IMAGE [COMMAND [ARG...]]")
	var (
		o                      runOptions
		env, volumes           stringList
		memory, entrypoint     string
		cpus                   float64
		pids                   int64
		entrypointSet, rmAfter bool
		capAdd, capDrop        stringList
		securityOpts           stringList
		privileged             bool
		usernsMode             string
		uidMaps, gidMaps       stringList
		publish                stringList
	)
	fs.StringVar(&o.create.Name, "name", "", "container name")
	fs.BoolVar(&o.detach, "d", false, "run in the background and print the container ID")
	fs.BoolVar(&o.create.Tty, "t", false, "allocate a pseudo-terminal for the command (stdout and stderr merge; not with -d)")
	fs.Bool("i", true, "keep stdin attached (always on in the foreground; accepted so -it works)")
	fs.Var(&env, "e", "set an environment variable KEY=VALUE (repeatable)")
	fs.StringVar(&o.create.Cwd, "w", "", "working directory inside the container")
	fs.StringVar(&o.create.User, "u", "", "user[:group] to run as (name or id)")
	fs.StringVar(&o.create.Hostname, "hostname", "", "container hostname (default: short ID)")
	fs.StringVar(&o.create.Network, "net", container.NetworkNone, "network: none (own namespace, loopback only), bridge (eth0 on the host bridge, NAT) or host")
	fs.Var(&publish, "p", "publish a port or range, [[HOST_IP:][HOST_PORT]:]CONTAINER_PORT[/tcp|udp]; no host port picks a free one (repeatable; --net bridge)")
	fs.BoolVar(&o.create.PublishAll, "P", false, "publish every port the image exposes on a free host port (--net bridge)")
	fs.StringVar(&memory, "m", "", "memory limit, e.g. 256m")
	fs.Float64Var(&cpus, "cpus", 0, "CPU limit, e.g. 0.5")
	fs.Int64Var(&pids, "pids-limit", 0, "maximum number of processes")
	fs.Var(&volumes, "v", "bind mount HOST:CONTAINER[:ro] (repeatable)")
	fs.BoolVar(&o.create.Readonly, "read-only", false, "mount the root filesystem read-only")
	fs.BoolVar(&o.create.Init, "init", false, "run a minimal init as PID 1 that reaps zombies and forwards signals")
	fs.BoolVar(&rmAfter, "rm", false, "remove the container when it exits")
	fs.StringVar(&entrypoint, "entrypoint", "", "override the image entrypoint")
	fs.StringVar(&o.pull, "pull", "missing", "pull policy: missing, always or never")
	fs.StringVar(&o.platform, "platform", "", "image platform os/arch[/variant]")
	fs.Var(&capAdd, "cap-add", "add a capability to the default set, or ALL (repeatable)")
	fs.Var(&capDrop, "cap-drop", "drop a capability from the default set, or ALL (repeatable)")
	fs.Var(&securityOpts, "security-opt", "seccomp=unconfined or no-new-privileges (repeatable)")
	fs.BoolVar(&privileged, "privileged", false, "all capabilities and no seccomp filter")
	fs.StringVar(&usernsMode, "userns", "", "user namespace: host (default) or auto (a free block of 65536 host ids)")
	fs.Var(&uidMaps, "uidmap", "map container uids to host uids, CONTAINER:HOST:SIZE (repeatable)")
	fs.Var(&gidMaps, "gidmap", "map container gids to host gids, CONTAINER:HOST:SIZE (repeatable; default: as --uidmap)")
	if err := fs.Parse(expandShortFlags(fs, args)); err != nil {
		return nil, parseError(err)
	}
	if o.create.Tty && o.detach {
		return nil, usageError{errors.New("-t needs a foreground run: a detached container's output goes to its log, and mcr has no attach")}
	}
	fs.Visit(func(f *flag.Flag) {
		if f.Name == "entrypoint" {
			entrypointSet = true
		}
	})
	if fs.NArg() < 1 {
		return nil, usageError{errors.New("expected an image")}
	}
	o.create.AutoRemove = rmAfter
	o.create.ImageRef = fs.Arg(0)
	o.create.Cmd = fs.Args()[1:]
	if entrypointSet {
		o.create.Entrypoint = []string{}
		if entrypoint != "" {
			o.create.Entrypoint = []string{entrypoint}
		}
	}
	o.create.Env = a.expandEnv(env)
	if memory != "" {
		n, err := units.ParseBytes(memory)
		if err != nil {
			return nil, usageError{err}
		}
		o.create.Resources.MemoryMax = n
	}
	if cpus != 0 {
		q, err := cgroups.CPUsToQuota(cpus)
		if err != nil {
			return nil, usageError{err}
		}
		o.create.Resources.CPUQuota = q
	}
	o.create.Resources.PidsMax = pids
	for _, v := range volumes {
		m, err := ParseVolume(v)
		if err != nil {
			return nil, usageError{err}
		}
		o.create.Mounts = append(o.create.Mounts, m)
	}
	for _, v := range publish {
		ps, err := network.ParsePorts(v)
		if err != nil {
			return nil, usageError{err}
		}
		o.create.Ports = append(o.create.Ports, ps...)
	}
	if len(o.create.Ports) > 0 && o.create.Network != container.NetworkBridge {
		return nil, usageError{errors.New("-p needs --net bridge")}
	}
	if o.create.PublishAll && o.create.Network != container.NetworkBridge {
		return nil, usageError{errors.New("-P needs --net bridge")}
	}
	sec, err := ParseSecurity(capAdd, capDrop, securityOpts, privileged)
	if err != nil {
		return nil, usageError{err}
	}
	o.create.Security = sec
	if o.create.UserNS, o.create.UserNSAuto, err = ParseUserNS(usernsMode, uidMaps, gidMaps); err != nil {
		return nil, usageError{err}
	}
	switch o.pull {
	case "missing", "always", "never":
	default:
		return nil, usageError{fmt.Errorf("invalid --pull %q", o.pull)}
	}
	return &o, nil
}

// ParseSecurity turns --cap-add/--cap-drop/--security-opt/--privileged
// into a profile. Capability flags accept comma-separated lists.
func ParseSecurity(capAdd, capDrop, opts []string, privileged bool) (security.Profile, error) {
	split := func(list []string) []string {
		var out []string
		for _, v := range list {
			for _, c := range strings.Split(v, ",") {
				if c = strings.TrimSpace(c); c != "" {
					out = append(out, c)
				}
			}
		}
		return out
	}
	var p security.Profile
	add := split(capAdd)
	if privileged {
		add = append(add, "ALL")
		p.SeccompUnconfined = true
	}
	caps, err := security.ResolveCapabilities(add, split(capDrop))
	if err != nil {
		return p, err
	}
	p.Capabilities = caps
	for _, o := range opts {
		k, v, hasValue := strings.Cut(o, "=")
		if !hasValue {
			k, v, hasValue = strings.Cut(o, ":")
		}
		switch k {
		case "seccomp":
			if v != "unconfined" {
				return p, fmt.Errorf("--security-opt seccomp=%s: only unconfined is supported (the built-in profile is the default)", v)
			}
			p.SeccompUnconfined = true
		case "no-new-privileges":
			switch {
			case !hasValue || v == "true":
				p.NoNewPrivileges = true
			case v == "false":
				p.NoNewPrivileges = false
			default:
				return p, fmt.Errorf("--security-opt no-new-privileges=%s: want true or false", v)
			}
		default:
			return p, fmt.Errorf("unsupported --security-opt %q", o)
		}
	}
	return p, nil
}

// ParseUserNS turns --userns/--uidmap/--gidmap into mappings, or auto.
// --gidmap defaults to the uid mappings, as in Podman.
func ParseUserNS(mode string, uidMaps, gidMaps []string) (userns.Config, bool, error) {
	var c userns.Config
	parse := func(list []string) ([]userns.IDMap, error) {
		var out []userns.IDMap
		for _, v := range list {
			m, err := userns.ParseIDMap(v)
			if err != nil {
				return nil, err
			}
			out = append(out, m)
		}
		return out, nil
	}
	var err error
	if c.UIDs, err = parse(uidMaps); err != nil {
		return c, false, err
	}
	if c.GIDs, err = parse(gidMaps); err != nil {
		return c, false, err
	}
	if len(c.UIDs) == 0 && len(c.GIDs) > 0 {
		return c, false, errors.New("--gidmap needs --uidmap")
	}
	if len(c.UIDs) > 0 && len(c.GIDs) == 0 {
		c.GIDs = append([]userns.IDMap{}, c.UIDs...)
	}
	switch mode {
	case "", "host":
		if mode == "host" && c.Enabled() {
			return c, false, errors.New("--userns host and --uidmap are mutually exclusive")
		}
	case "auto":
		if c.Enabled() {
			return c, false, errors.New("--userns auto and --uidmap are mutually exclusive")
		}
		return c, true, nil
	default:
		return c, false, fmt.Errorf("invalid --userns %q: want host or auto", mode)
	}
	if err := c.Validate(); err != nil {
		return c, false, err
	}
	return c, false, nil
}

// ParseVolume parses "-v /host:/container[:OPTIONS]", where OPTIONS is a
// comma list of ro, rw and idmap.
func ParseVolume(v string) (initproc.Mount, error) {
	parts := strings.Split(v, ":")
	if len(parts) < 2 || len(parts) > 3 {
		return initproc.Mount{}, fmt.Errorf("invalid volume %q: want HOST:CONTAINER[:ro|rw][,idmap]", v)
	}
	m := initproc.Mount{Source: parts[0], Target: parts[1]}
	if len(parts) == 3 {
		var mode, idmap int
		for _, opt := range strings.Split(parts[2], ",") {
			switch opt {
			case "ro":
				m.ReadOnly = true
				mode++
			case "rw":
				mode++
			case "idmap":
				m.IDMap = true
				idmap++
			default:
				return initproc.Mount{}, fmt.Errorf("invalid volume option %q in %q: want ro, rw or idmap", opt, v)
			}
		}
		if mode > 1 || idmap > 1 {
			return initproc.Mount{}, fmt.Errorf("invalid volume %q: repeated or conflicting options", v)
		}
	}
	if !strings.HasPrefix(m.Source, "/") || !strings.HasPrefix(m.Target, "/") {
		return initproc.Mount{}, fmt.Errorf("invalid volume %q: paths must be absolute", v)
	}
	return m, nil
}

func (a *app) run(args []string) (int, error) {
	o, err := a.parseRun(args)
	if err != nil {
		return 0, err
	}
	if os.Geteuid() != 0 {
		return 0, errors.New("running containers needs root (namespaces, mounts and cgroups)")
	}
	rt, err := a.runtime()
	if err != nil {
		return 0, err
	}
	if o.create.Network == container.NetworkBridge {
		if _, err := network.ConfigFromEnv(a.env.Getenv); err != nil {
			return 0, err
		}
	}
	ctx, stopSignals := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	img, err := a.resolveImage(ctx, rt.Images, o)
	stopSignals()
	if err != nil {
		return 0, err
	}
	o.create.Image = img
	c, err := rt.Create(o.create)
	if err != nil {
		return 0, err
	}

	if o.detach {
		self, err := os.Executable()
		if err != nil {
			return 0, err
		}
		if err := rt.StartDetached(c, self, a.shimArgs()); err != nil {
			return 0, codeError{err, exitInitError}
		}
		_, _ = fmt.Fprintln(a.env.Stdout, c.ID)
		return 0, nil
	}

	p, err := rt.Start(c, container.Stdio{In: a.env.Stdin, Out: a.env.Stdout, Err: a.env.Stderr})
	if err != nil {
		if c.AutoRemove {
			_ = rt.Remove(c, true)
		}
		return 0, codeError{err, exitInitError}
	}
	var session *pty.Session
	if p.Console != nil {
		session = pty.Attach(p.Console, a.env.Stdin, a.env.Stdout)
	}
	// Forward termination signals to the container's init.
	sigs := make(chan os.Signal, 4)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = syscall.Kill(p.Pid(), s.(syscall.Signal))
			case <-done:
				return
			}
		}
	}()
	code, werr := rt.Wait(p)
	if session != nil {
		// The terminal's last output may still be in flight; it ends with
		// the container's pid namespace.
		session.Close(2 * time.Second)
	}
	close(done)
	signal.Stop(sigs)
	if c.AutoRemove {
		if err := rt.Remove(c, true); err != nil {
			_, _ = fmt.Fprintf(a.env.Stderr, "mcr run: remove: %v\n", err)
		}
	}
	if werr != nil {
		return 0, werr
	}
	return code, nil
}

func (a *app) exec(args []string) (int, error) {
	fs := a.flagSet("exec", "[OPTIONS] CONTAINER COMMAND [ARG...]")
	var (
		o           container.ExecOptions
		env         stringList
		interactive bool
	)
	fs.Var(&env, "e", "set an environment variable KEY=VALUE (repeatable)")
	fs.StringVar(&o.Cwd, "w", "", "working directory (default: the container's)")
	fs.StringVar(&o.User, "u", "", "user[:group] (default: the container's)")
	fs.BoolVar(&interactive, "i", false, "keep stdin attached")
	fs.BoolVar(&o.Tty, "t", false, "allocate a pseudo-terminal for the command (stdout and stderr merge)")
	if err := fs.Parse(expandShortFlags(fs, args)); err != nil {
		return 0, parseError(err)
	}
	if fs.NArg() < 2 {
		return 0, usageError{errors.New("expected a container and a command")}
	}
	o.Args = fs.Args()[1:]
	o.Env = a.expandEnv(env)
	if os.Geteuid() != 0 {
		return 0, errors.New("exec needs root (joining namespaces)")
	}
	rt, err := a.runtime()
	if err != nil {
		return 0, err
	}
	c, err := rt.Containers.Find(fs.Arg(0))
	if err != nil {
		return 0, err
	}
	stdio := container.Stdio{In: nil, Out: a.env.Stdout, Err: a.env.Stderr}
	if interactive {
		stdio.In = a.env.Stdin
	}
	// Forward signals from the moment the helper exists.
	sigs := make(chan os.Signal, 8)
	signal.Notify(sigs, syscall.SIGINT, syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGUSR1, syscall.SIGUSR2)
	defer signal.Stop(sigs)
	p, err := rt.Exec(c, o, stdio)
	if err != nil {
		return 0, codeError{err, exitInitError}
	}
	var session *pty.Session
	if p.Console != nil {
		session = pty.Attach(p.Console, stdio.In, a.env.Stdout)
	}
	done := make(chan struct{})
	go func() {
		for {
			select {
			case s := <-sigs:
				_ = syscall.Kill(p.Pid(), s.(syscall.Signal))
			case <-done:
				return
			}
		}
	}()
	code, err := p.Wait()
	if session != nil {
		session.Close(2 * time.Second)
	}
	close(done)
	return code, err
}

// expandEnv applies Docker's "-e NAME copies the caller's variable" rule.
func (a *app) expandEnv(list []string) []string {
	var out []string
	for _, kv := range list {
		if !strings.Contains(kv, "=") {
			v := a.env.Getenv(kv)
			if v == "" {
				continue
			}
			kv += "=" + v
		}
		out = append(out, kv)
	}
	return out
}

func (a *app) resolveImage(ctx context.Context, store *image.Store, o *runOptions) (*image.Image, error) {
	if o.pull != "always" {
		img, err := store.Get(o.create.ImageRef)
		if err == nil {
			return img, nil
		}
		if !errors.Is(err, image.ErrNotFound) || o.pull == "never" {
			return nil, err
		}
		_, _ = fmt.Fprintf(a.env.Stderr, "Unable to find image '%s' locally\n", o.create.ImageRef)
	}
	return a.doPull(ctx, o.create.ImageRef, o.platform)
}

// shimArgs passes the global options on to the detached monitor.
func (a *app) shimArgs() []string {
	return []string{"--root", a.root}
}

func (a *app) shim(args []string) int {
	signal.Ignore(syscall.SIGHUP, syscall.SIGINT, syscall.SIGPIPE)
	if len(args) == 3 && args[0] == "--root" {
		a.root = args[1]
		args = args[2:]
	}
	if len(args) != 1 {
		_, _ = fmt.Fprintln(a.env.Stderr, "mcr: bad shim arguments")
		return 2
	}
	rt, err := a.runtime()
	if err != nil {
		_, _ = fmt.Fprintln(os.NewFile(3, "status"), err)
		return 1
	}
	return rt.RunShim(args[0])
}

func (a *app) ps(args []string) error {
	fs := a.flagSet("ps", "[-a] [-q]")
	all := fs.Bool("a", false, "show all containers (default: running only)")
	quiet := fs.Bool("q", false, "only print container IDs")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	list, err := rt.Containers.List()
	if err != nil {
		return err
	}
	tw := tabwriter.NewWriter(a.env.Stdout, 0, 4, 3, ' ', 0)
	if !*quiet {
		_, _ = fmt.Fprintln(tw, "CONTAINER ID\tIMAGE\tCOMMAND\tCREATED\tSTATUS\tPID\tMEMORY\tPORTS\tNAMES")
	}
	for _, c := range list {
		status := container.DisplayStatus(c)
		if !*all && status != container.Running {
			continue
		}
		if *quiet {
			_, _ = fmt.Fprintln(tw, c.ShortID())
			continue
		}
		pid, mem, ports := "-", "-", ""
		if status == container.Running {
			pid = fmt.Sprint(c.State.Pid)
			ports = network.FormatPorts(container.PublishedPorts(c))
			if rt.Cgroups != nil {
				if s, err := rt.Cgroups.Load(c.ID).Stats(); err == nil && s.MemoryCurrent > 0 {
					mem = image.HumanBytes(s.MemoryCurrent)
				}
			}
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			c.ShortID(), c.Image, quoteCommand(c.Args), ago(c.CreatedAt), describe(c, status), pid, mem, ports, c.Name)
	}
	return tw.Flush()
}

func quoteCommand(args []string) string {
	s := strings.Join(args, " ")
	if len(s) > 30 {
		s = s[:27] + "..."
	}
	return `"` + s + `"`
}

func describe(c *container.Container, status container.Status) string {
	switch status {
	case container.Running:
		return "Up " + since(c.State.StartedAt)
	case container.Stopped:
		if c.State.Status == container.Running {
			return "Exited (unknown)" // monitor died
		}
		s := fmt.Sprintf("Exited (%d) %s ago", c.State.ExitCode, since(c.State.FinishedAt))
		if c.State.OOMKilled {
			s += " (OOM killed)"
		}
		return s
	default:
		return "Created"
	}
}

func since(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t).Round(time.Second)
	if d < time.Second {
		return "less than a second"
	}
	return d.String()
}

func (a *app) forEach(names []string, fn func(rt *container.Runtime, c *container.Container) error) error {
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	var failed []string
	for _, name := range names {
		c, err := rt.Containers.Find(name)
		if err == nil {
			err = fn(rt, c)
		}
		if err != nil {
			_, _ = fmt.Fprintf(a.env.Stderr, "Error: %s: %v\n", name, err)
			failed = append(failed, name)
			continue
		}
		_, _ = fmt.Fprintln(a.env.Stdout, name)
	}
	if len(failed) > 0 {
		return fmt.Errorf("failed for %s", strings.Join(failed, ", "))
	}
	return nil
}

func (a *app) stop(args []string) error {
	fs := a.flagSet("stop", "[-t SECONDS] CONTAINER...")
	timeout := fs.Int("t", 10, "seconds to wait after SIGTERM before SIGKILL")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() == 0 {
		return usageError{errors.New("expected at least one container")}
	}
	return a.forEach(fs.Args(), func(rt *container.Runtime, c *container.Container) error {
		return rt.Stop(c, time.Duration(*timeout)*time.Second)
	})
}

func (a *app) kill(args []string) error {
	fs := a.flagSet("kill", "[-s SIGNAL] CONTAINER...")
	sigName := fs.String("s", "KILL", "signal to send")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	sig, err := parseSignal(*sigName)
	if err != nil {
		return usageError{err}
	}
	if fs.NArg() == 0 {
		return usageError{errors.New("expected at least one container")}
	}
	return a.forEach(fs.Args(), func(rt *container.Runtime, c *container.Container) error {
		return rt.Signal(c, sig)
	})
}

func (a *app) rm(args []string) error {
	fs := a.flagSet("rm", "[-f] CONTAINER...")
	force := fs.Bool("f", false, "kill the container first if it is running")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() == 0 {
		return usageError{errors.New("expected at least one container")}
	}
	return a.forEach(fs.Args(), func(rt *container.Runtime, c *container.Container) error {
		return rt.Remove(c, *force)
	})
}

func (a *app) logs(args []string) error {
	fs := a.flagSet("logs", "CONTAINER")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() != 1 {
		return usageError{errors.New("expected one container")}
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	c, err := rt.Containers.Find(fs.Arg(0))
	if err != nil {
		return err
	}
	f, err := os.Open(rt.Containers.LogPath(c.ID))
	if errors.Is(err, os.ErrNotExist) {
		return nil // never detached: output went to the terminal
	}
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	_, err = io.Copy(a.env.Stdout, f)
	return err
}

func (a *app) inspect(args []string) error {
	fs := a.flagSet("inspect", "CONTAINER")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() != 1 {
		return usageError{errors.New("expected one container")}
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	c, err := rt.Containers.Find(fs.Arg(0))
	if err != nil {
		return err
	}
	out := struct {
		*container.Container
		DisplayStatus container.Status `json:"displayStatus"`
		Cgroup        *cgroups.Stats   `json:"cgroup,omitempty"`
	}{Container: c, DisplayStatus: container.DisplayStatus(c)}
	if rt.Cgroups != nil && out.DisplayStatus == container.Running {
		if s, err := rt.Cgroups.Load(c.ID).Stats(); err == nil {
			out.Cgroup = &s
		}
	}
	enc := json.NewEncoder(a.env.Stdout)
	enc.SetIndent("", "  ")
	return enc.Encode(out)
}

// port lists a running container's published ports, or the host
// addresses one private port (80 or 80/udp) is published on.
func (a *app) port(args []string) error {
	fs := a.flagSet("port", "CONTAINER [PRIVATE_PORT[/PROTO]]")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() < 1 || fs.NArg() > 2 {
		return usageError{errors.New("expected a container and at most one private port")}
	}
	var want *network.Port
	if fs.NArg() == 2 {
		spec, proto, hasProto := strings.Cut(fs.Arg(1), "/")
		if !hasProto {
			proto = "tcp"
		}
		ps, err := network.ParsePorts(spec + "/" + proto)
		if err != nil || len(ps) != 1 || strings.Contains(spec, ":") {
			return usageError{fmt.Errorf("private port %q: want PORT[/tcp|udp]", fs.Arg(1))}
		}
		want = &ps[0]
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	c, err := rt.Containers.Find(fs.Arg(0))
	if err != nil {
		return err
	}
	if container.DisplayStatus(c) != container.Running {
		return fmt.Errorf("container %s is not running", c.Name)
	}
	found := false
	for _, p := range container.PublishedPorts(c) {
		switch {
		case want == nil:
			_, _ = fmt.Fprintf(a.env.Stdout, "%s -> %s\n", p.Private(), p.Public())
		case p.ContainerPort == want.ContainerPort && p.Proto == want.Proto:
			_, _ = fmt.Fprintln(a.env.Stdout, p.Public())
			found = true
		}
	}
	if want != nil && !found {
		return fmt.Errorf("no public port %s published for %s", want.Private(), c.Name)
	}
	return nil
}
