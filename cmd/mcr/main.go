// Command mcr is a minimal container runtime: it pulls OCI images and runs
// them in Linux namespaces on overlayfs with cgroup v2 limits.
package main

import (
	"os"

	"github.com/mananbatraa/mini-container-runtime/internal/cli"
	"github.com/mananbatraa/mini-container-runtime/internal/container"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
)

func main() {
	// Inside a new container: become its init before anything else runs.
	if len(os.Args) > 1 && os.Args[1] == container.InitArg {
		initproc.Main()
		return
	}
	// Joining a running container (mcr exec).
	if len(os.Args) > 1 && os.Args[1] == container.ExecArg {
		initproc.ExecMain()
		return
	}
	os.Exit(cli.Main(os.Args[1:], cli.Env{
		Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr, Getenv: os.Getenv,
	}))
}
