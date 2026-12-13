package container

import (
	"fmt"
	"io"
	"os"
	"os/exec"
	"strings"
	"syscall"
)

// ShimArg is the hidden subcommand for a detached container's monitor.
const ShimArg = "__shim"

// StartDetached starts c under a monitor process ("shim") in its own
// session, so the container outlives the CLI. The shim's stdout/stderr (and
// so the container's) go to the container log. It returns once the
// container is running or failed to start.
func (r *Runtime) StartDetached(c *Container, self string, shimArgs []string) error {
	if c.Tty {
		// Nothing would hold the terminal's master: mcr has no attach.
		return fmt.Errorf("container %s has a terminal (-t), which needs a foreground run", c.Name)
	}
	logf, err := os.OpenFile(r.Containers.LogPath(c.ID), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logf.Close() }()
	devnull, err := os.Open(os.DevNull)
	if err != nil {
		return err
	}
	defer func() { _ = devnull.Close() }()
	statusR, statusW, err := os.Pipe()
	if err != nil {
		return err
	}
	defer func() { _ = statusR.Close() }()

	cmd := exec.Command(self, append(append([]string{ShimArg}, shimArgs...), c.ID)...)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = devnull, logf, logf
	cmd.ExtraFiles = []*os.File{statusW}
	cmd.SysProcAttr = &syscall.SysProcAttr{Setsid: true}
	cmd.Env = os.Environ()
	err = cmd.Start()
	_ = statusW.Close()
	if err != nil {
		return fmt.Errorf("start monitor: %w", err)
	}
	// The shim is not our child to wait for in the long run; release it.
	defer func() { _ = cmd.Process.Release() }()
	msg, _ := io.ReadAll(statusR)
	if s := strings.TrimSpace(string(msg)); s != "ok" {
		if s == "" {
			s = "monitor exited before reporting"
		}
		return fmt.Errorf("%s", s)
	}
	return nil
}

// RunShim is the monitor's body: start the container with stdio on the
// shim's own (the log file), report on fd 3, wait and record the exit.
func (r *Runtime) RunShim(id string) int {
	status := os.NewFile(3, "shim-status")
	c, err := r.Containers.Load(id)
	if err != nil {
		_, _ = fmt.Fprintln(status, err)
		return 1
	}
	p, err := r.Start(c, Stdio{In: nil, Out: os.Stdout, Err: os.Stderr})
	if err != nil {
		_, _ = fmt.Fprintln(status, err)
		return 1
	}
	_, _ = fmt.Fprintln(status, "ok")
	_ = status.Close()
	// Signals to the shim (e.g. a terminal hangup) must not kill the monitor.
	code, err := r.Wait(p)
	if err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "mcr shim: %v\n", err)
	}
	if c.AutoRemove {
		if err := r.Remove(c, false); err != nil {
			_, _ = fmt.Fprintf(os.Stderr, "mcr shim: auto-remove: %v\n", err)
		}
	}
	return code
}
