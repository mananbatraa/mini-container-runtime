// Package cli implements the mcr command line.
package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/container"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/reference"
	"github.com/mananbatraa/mini-container-runtime/internal/registry"
)

// Version is set at build time with -ldflags "-X .../cli.Version=v1.2.3".
var Version = "dev"

// Exit codes, following Docker: 125 means mcr itself failed.
const (
	exitRuntimeError = 125
	exitInitError    = 127
)

// Env holds the process environment the CLI reads (injectable for tests).
type Env struct {
	Stdin          io.Reader
	Stdout, Stderr io.Writer
	Getenv         func(string) string
}

type app struct {
	env      Env
	root     string
	cgroupFS string
}

const usage = `mcr - a minimal container runtime

Usage: mcr [--root DIR] COMMAND [ARGS...]

Commands:
  pull IMAGE            Download an image from a registry
  images                List images
  rmi IMAGE...          Remove images
  run [OPTIONS] IMAGE [COMMAND [ARG...]]
                        Create and start a container
  exec [OPTIONS] CONTAINER COMMAND [ARG...]
                        Run a command in a running container
  ps [-a]               List containers
  stop [-t SECONDS] CONTAINER...
  kill [-s SIGNAL] CONTAINER...
  rm [-f] CONTAINER...  Remove containers
  logs CONTAINER        Print a detached container's output
  stats [--interval D] [--json] [CONTAINER...]
                        Show CPU, memory and pid usage of running containers
  prune [-a]            Remove stopped containers (-a: and unused images)
  inspect CONTAINER     Print a container's config and state as JSON
  port CONTAINER [PRIVATE_PORT[/PROTO]]
                        List a running container's published ports
  network ls            Show the bridge network and its leases
  network prune         Remove the bridge and its nftables table when unused
  version               Print the version

Environment:
  MCR_ROOT                  state directory (default /var/lib/mcr)
  MCR_CGROUP_ROOT           cgroup2 mount (default: found in /proc/self/mountinfo)
  MCR_REGISTRY_MIRROR       registry host serving docker.io images (e.g. mirror.gcr.io)
  MCR_INSECURE_REGISTRIES   comma-separated hosts reached over plain HTTP
  MCR_BRIDGE                bridge for --net bridge (default mcr0)
  MCR_BRIDGE_SUBNET         its IPv4 subnet (default 10.88.0.0/16)
  MCR_RUN_DIR               host-wide runtime state: leases, locks (default /run/mcr)

Run 'mcr COMMAND -h' for a command's options.
`

// Main runs the CLI and returns the process exit code.
func Main(args []string, env Env) int {
	a := &app{env: env}
	a.root = env.Getenv("MCR_ROOT")
	if a.root == "" {
		a.root = "/var/lib/mcr"
	}
	a.cgroupFS = env.Getenv("MCR_CGROUP_ROOT")

	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		switch {
		case args[0] == "--root" && len(args) > 1:
			a.root, args = args[1], args[2:]
		case strings.HasPrefix(args[0], "--root="):
			a.root, args = strings.TrimPrefix(args[0], "--root="), args[1:]
		case args[0] == "-h" || args[0] == "--help":
			_, _ = fmt.Fprint(env.Stdout, usage)
			return 0
		case args[0] == "--version":
			args = []string{"version"}
		default:
			_, _ = fmt.Fprintf(env.Stderr, "mcr: unknown global flag %s\n\n%s", args[0], usage)
			return 2
		}
	}
	if len(args) == 0 {
		_, _ = fmt.Fprint(env.Stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	var err error
	code := 0
	switch cmd {
	case "pull":
		err = a.pull(rest)
	case "images":
		err = a.images(rest)
	case "rmi":
		err = a.rmi(rest)
	case "run":
		code, err = a.run(rest)
	case "exec":
		code, err = a.exec(rest)
	case "ps":
		err = a.ps(rest)
	case "stop":
		err = a.stop(rest)
	case "kill":
		err = a.kill(rest)
	case "rm":
		err = a.rm(rest)
	case "logs":
		err = a.logs(rest)
	case "inspect":
		err = a.inspect(rest)
	case "port":
		err = a.port(rest)
	case "stats":
		err = a.stats(rest)
	case "prune":
		err = a.prune(rest)
	case "network":
		err = a.network(rest)
	case "version":
		_, _ = fmt.Fprintf(env.Stdout, "mcr %s\n", Version)
	case container.ShimArg:
		return a.shim(rest)
	case "help":
		_, _ = fmt.Fprint(env.Stdout, usage)
	default:
		_, _ = fmt.Fprintf(env.Stderr, "mcr: unknown command %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		var ue usageError
		if errors.As(err, &ue) {
			_, _ = fmt.Fprintf(env.Stderr, "mcr %s: %v\n", cmd, err)
			return 2
		}
		_, _ = fmt.Fprintf(env.Stderr, "mcr %s: %v\n", cmd, err)
		var ce codeError
		if errors.As(err, &ce) {
			return ce.code
		}
		return exitRuntimeError
	}
	return code
}

type usageError struct{ error }

// parseError marks a flag parsing failure as a usage error (exit 2); -h
// passes through as flag.ErrHelp (exit 0).
func parseError(err error) error {
	if errors.Is(err, flag.ErrHelp) {
		return err
	}
	return usageError{err}
}

type codeError struct {
	error
	code int
}

func (a *app) flagSet(name, args string) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(a.env.Stderr)
	fs.Usage = func() {
		_, _ = fmt.Fprintf(a.env.Stderr, "Usage: mcr %s %s\n", name, args)
		fs.PrintDefaults()
	}
	return fs
}

// expandShortFlags splits grouped single-letter boolean flags, so that
// `-it` or `-dt` mean `-i -t` and `-d -t` as in Docker (the flag package
// reads `-it` as one flag named "it"). Only arguments before the first
// non-flag (the image or container) are touched, a group is split only if
// every letter is a boolean flag of fs, and the value of a flag that takes
// one is skipped.
func expandShortFlags(fs *flag.FlagSet, args []string) []string {
	isBool := func(name string) bool {
		f := fs.Lookup(name)
		if f == nil {
			return false
		}
		b, ok := f.Value.(interface{ IsBoolFlag() bool })
		return ok && b.IsBoolFlag()
	}
	out := make([]string, 0, len(args))
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" || len(arg) < 2 || arg[0] != '-' || arg == "-" {
			return append(out, args[i:]...)
		}
		name := strings.TrimLeft(arg, "-")
		if strings.Contains(name, "=") || fs.Lookup(name) != nil {
			out = append(out, arg)
			if !strings.Contains(name, "=") && !isBool(name) && i+1 < len(args) {
				i++
				out = append(out, args[i]) // the flag's value
			}
			continue
		}
		group := strings.HasPrefix(arg, "-") && !strings.HasPrefix(arg, "--") && len(name) > 1
		for _, r := range name {
			if !isBool(string(r)) {
				group = false
				break
			}
		}
		if !group {
			out = append(out, arg) // let Parse report it
			continue
		}
		for _, r := range name {
			out = append(out, "-"+string(r))
		}
	}
	return out
}

func (a *app) imageStore() (*image.Store, error) { return image.Open(a.root) }

func (a *app) runtime() (*container.Runtime, error) {
	imgs, err := a.imageStore()
	if err != nil {
		return nil, err
	}
	cs, err := container.OpenStore(a.root)
	if err != nil {
		return nil, err
	}
	rt := &container.Runtime{Images: imgs, Containers: cs}
	if mgr, err := cgroups.NewManager(a.cgroupFS, "mcr"); err == nil {
		rt.Cgroups = mgr
	}
	// A bad MCR_BRIDGE* setting only matters to bridge-mode containers,
	// which report it (see networkManager).
	if cfg, err := network.ConfigFromEnv(a.env.Getenv); err == nil {
		rt.Network = network.NewManager(cfg)
	}
	return rt, nil
}

func (a *app) registryClient() *registry.Client {
	var insecure []string
	for _, h := range strings.Split(a.env.Getenv("MCR_INSECURE_REGISTRIES"), ",") {
		if h = strings.TrimSpace(h); h != "" {
			insecure = append(insecure, h)
		}
	}
	return registry.New(registry.Options{
		Insecure:        insecure,
		DockerHubMirror: a.env.Getenv("MCR_REGISTRY_MIRROR"),
		UserAgent:       "mcr/" + Version,
	})
}

func parsePlatform(s string) (oci.Platform, error) {
	if s == "" {
		return oci.HostPlatform(), nil
	}
	parts := strings.Split(s, "/")
	if len(parts) < 2 || len(parts) > 3 || parts[0] == "" || parts[1] == "" {
		return oci.Platform{}, fmt.Errorf("invalid platform %q (want os/arch[/variant])", s)
	}
	p := oci.Platform{OS: parts[0], Architecture: parts[1]}
	if len(parts) == 3 {
		p.Variant = parts[2]
	}
	return p, nil
}

func (a *app) doPull(ctx context.Context, name, platform string) (*image.Image, error) {
	ref, err := reference.Parse(name)
	if err != nil {
		return nil, usageError{err}
	}
	p, err := parsePlatform(platform)
	if err != nil {
		return nil, usageError{err}
	}
	store, err := a.imageStore()
	if err != nil {
		return nil, err
	}
	return store.Pull(ctx, a.registryClient(), ref, p, a.env.Stderr)
}

func (a *app) pull(args []string) error {
	fs := a.flagSet("pull", "[--platform os/arch] IMAGE")
	platform := fs.String("platform", "", "pull for this platform instead of the host's")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() != 1 {
		return usageError{errors.New("expected exactly one image")}
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	img, err := a.doPull(ctx, fs.Arg(0), *platform)
	if err != nil {
		return err
	}
	_, _ = fmt.Fprintf(a.env.Stdout, "%s\n", img.ID)
	return nil
}

func (a *app) images(args []string) error {
	fs := a.flagSet("images", "[-q]")
	quiet := fs.Bool("q", false, "only print image IDs")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	store, err := a.imageStore()
	if err != nil {
		return err
	}
	imgs, err := store.List()
	if err != nil {
		return err
	}
	if *quiet {
		for _, img := range imgs {
			_, _ = fmt.Fprintln(a.env.Stdout, img.ID.Short())
		}
		return nil
	}
	tw := tabwriter.NewWriter(a.env.Stdout, 0, 4, 3, ' ', 0)
	_, _ = fmt.Fprintln(tw, "REPOSITORY\tTAG\tIMAGE ID\tPLATFORM\tLAYERS\tSIZE\tPULLED")
	for _, img := range imgs {
		for _, r := range img.Refs {
			repo, tag := r, ""
			if ref, err := reference.Parse(r); err == nil {
				repo, tag = strings.TrimSuffix(ref.Familiar(), ":"+ref.Tag), ref.Tag
			}
			_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%d\t%s\t%s\n", repo, tag, img.ID.Short(), img.Platform, len(img.DiffIDs), image.HumanBytes(img.Size), ago(img.PulledAt))
		}
	}
	return tw.Flush()
}

func (a *app) rmi(args []string) error {
	fs := a.flagSet("rmi", "IMAGE...")
	if err := fs.Parse(args); err != nil {
		return parseError(err)
	}
	if fs.NArg() == 0 {
		return usageError{errors.New("expected at least one image")}
	}
	rt, err := a.runtime()
	if err != nil {
		return err
	}
	var failed []string
	for _, name := range fs.Args() {
		removed, err := rt.Images.Remove(name, rt.LayerInUse)
		if err != nil {
			_, _ = fmt.Fprintf(a.env.Stderr, "mcr rmi: %s: %v\n", name, err)
			failed = append(failed, name)
			continue
		}
		_, _ = fmt.Fprintf(a.env.Stdout, "Untagged: %s\n", name)
		for _, d := range removed {
			_, _ = fmt.Fprintf(a.env.Stdout, "Deleted layer: %s\n", d)
		}
	}
	if len(failed) > 0 {
		return fmt.Errorf("could not remove %s", strings.Join(failed, ", "))
	}
	return nil
}

func ago(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	d := time.Since(t)
	switch {
	case d < time.Minute:
		return "seconds ago"
	case d < time.Hour:
		return fmt.Sprintf("%d minutes ago", int(d.Minutes()))
	case d < 48*time.Hour:
		return fmt.Sprintf("%d hours ago", int(d.Hours()))
	default:
		return fmt.Sprintf("%d days ago", int(d.Hours()/24))
	}
}

// stringList is a repeatable flag.
type stringList []string

func (s *stringList) String() string     { return strings.Join(*s, ",") }
func (s *stringList) Set(v string) error { *s = append(*s, v); return nil }

// parseSignal accepts "KILL", "SIGKILL" or "9".
func parseSignal(s string) (syscall.Signal, error) {
	if n, err := strconv.Atoi(s); err == nil && n > 0 && n < 65 {
		return syscall.Signal(n), nil
	}
	name := strings.TrimPrefix(strings.ToUpper(s), "SIG")
	sigs := map[string]syscall.Signal{
		"HUP": syscall.SIGHUP, "INT": syscall.SIGINT, "QUIT": syscall.SIGQUIT, "KILL": syscall.SIGKILL,
		"USR1": syscall.SIGUSR1, "USR2": syscall.SIGUSR2, "TERM": syscall.SIGTERM, "STOP": syscall.SIGSTOP,
		"CONT": syscall.SIGCONT, "WINCH": syscall.SIGWINCH,
	}
	if sig, ok := sigs[name]; ok {
		return sig, nil
	}
	return 0, fmt.Errorf("unknown signal %q", s)
}
