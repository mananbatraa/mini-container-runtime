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

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
)

// ExecArg is the hidden subcommand for the exec helper.
const ExecArg = "__exec"

// ExecOptions describe a command to run in a running container. Empty
// fields fall back to the container's own settings.
type ExecOptions struct {
	Args []string
	Env  []string // added to / overriding the container's
	Cwd  string
	User string
}

// ExecProcess is a command started in a container.
type ExecProcess struct {
	cmd *exec.Cmd
}

// Pid is the exec helper's pid (it forwards signals to the command).
func (p *ExecProcess) Pid() int { return p.cmd.Process.Pid }

// ExecConfig builds what the helper needs from the container's state.
func ExecConfig(c *Container, o ExecOptions) (initproc.ExecConfig, error) {
	if len(o.Args) == 0 {
		return initproc.ExecConfig{}, errors.New("no command given")
	}
	cwd := o.Cwd
	if cwd == "" {
		cwd = c.Cwd
	}
	if cwd != "" && !strings.HasPrefix(cwd, "/") {
		return initproc.ExecConfig{}, fmt.Errorf("working directory %q is not absolute", cwd)
	}
	user := o.User
	if user == "" {
		user = c.User
	}
	return initproc.ExecConfig{
		Pid: c.State.Pid, PidStart: c.State.PidStart,
		Args: o.Args, Env: MergeEnv(c.Env, o.Env), Cwd: cwd, User: user,
		Hostname: c.Hostname, Security: c.Security,
		UserNamespace: c.UserNS.Enabled(),
	}, nil
}

// Exec starts a command inside a running container: in its namespaces,
// its cgroup (so it counts against the container's limits and dies with
// it), with its security profile. It returns once the command has
// started, or with the helper's error.
func (r *Runtime) Exec(c *Container, o ExecOptions, stdio Stdio) (*ExecProcess, error) {
	if !Alive(c) {
		return nil, fmt.Errorf("container %s is not running", c.Name)
	}
	cfg, err := ExecConfig(c, o)
	if err != nil {
		return nil, err
	}
	initPath := r.InitPath
	if initPath == "" {
		initPath = "/proc/self/exe"
	}
	cfgR, cfgW, err := os.Pipe()
	if err != nil {
		return nil, err
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		_ = cfgR.Close()
		_ = cfgW.Close()
		return nil, err
	}
	defer func() { _ = errR.Close() }()

	cmd := exec.Command(initPath, ExecArg)
	cmd.Stdin, cmd.Stdout, cmd.Stderr = stdio.In, stdio.Out, stdio.Err
	cmd.Env = []string{}
	cmd.ExtraFiles = []*os.File{cfgR, errW} // fds 3 and 4
	// Like docker exec, the command is not tied to the CLI's lifetime: it
	// ends when it exits or when the container stops.
	cmd.SysProcAttr = &syscall.SysProcAttr{}
	if r.Cgroups != nil {
		cg := r.Cgroups.Load(c.ID)
		if _, err := os.Stat(cg.Path); err == nil {
			fd, err := cg.OpenFD()
			if err != nil {
				_ = cfgR.Close()
				_ = cfgW.Close()
				_ = errW.Close()
				return nil, fmt.Errorf("open cgroup: %w", err)
			}
			defer func() { _ = unix.Close(fd) }()
			cmd.SysProcAttr.UseCgroupFD = true
			cmd.SysProcAttr.CgroupFD = fd
		}
	}
	startErr := cmd.Start()
	_ = cfgR.Close()
	_ = errW.Close()
	if startErr != nil {
		_ = cfgW.Close()
		return nil, fmt.Errorf("start exec helper: %w", startErr)
	}
	encErr := json.NewEncoder(cfgW).Encode(cfg)
	_ = cfgW.Close()

	msg, _ := io.ReadAll(errR)
	if len(msg) > 0 || encErr != nil {
		_ = cmd.Wait()
		err := encErr
		if err == nil {
			var ie initproc.Error
			if jerr := json.Unmarshal(msg, &ie); jerr == nil {
				err = &ie
			} else {
				err = errors.New(strings.TrimSpace(string(msg)))
			}
		}
		return nil, err
	}
	return &ExecProcess{cmd: cmd}, nil
}

// Wait returns the command's exit code (128+N for signal N).
func (p *ExecProcess) Wait() (int, error) {
	err := p.cmd.Wait()
	if err == nil {
		return 0, nil
	}
	var ee *exec.ExitError
	if errors.As(err, &ee) {
		return ExitCode(ee.Sys().(syscall.WaitStatus)), nil
	}
	return -1, err
}
