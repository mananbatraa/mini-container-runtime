// Package initproc is the code that runs as PID 1 inside a new container,
// between clone(2) and exec(2): it builds the root filesystem (overlayfs,
// /proc, /dev, /sys), pivots into it, sets hostname, network and user, and
// finally execs the container's command.
package initproc

import (
	"github.com/mananbatraa/mini-container-runtime/internal/overlay"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
)

// Config is everything init needs, sent by the parent over a pipe.
type Config struct {
	ID       string         `json:"id"`
	Hostname string         `json:"hostname"`
	Rootfs   string         `json:"rootfs"` // host path where the overlay is mounted
	Layout   overlay.Layout `json:"layout"`
	Args     []string       `json:"args"`
	Env      []string       `json:"env"`
	Cwd      string         `json:"cwd"`
	User     string         `json:"user,omitempty"`
	// NewNetwork is true when the container has its own network namespace
	// (loopback is brought up); false shares the host's.
	NewNetwork bool `json:"newNetwork"`
	// CgroupNamespace is true when the container has a cgroup namespace;
	// cgroup2 is then mounted read-only at /sys/fs/cgroup.
	CgroupNamespace bool `json:"cgroupNamespace"`
	ReadonlyRootfs  bool `json:"readonlyRootfs,omitempty"`
	// Init keeps init running as PID 1 after setup, reaping zombies and
	// forwarding signals, with the command as its child.
	Init   bool    `json:"init,omitempty"`
	Mounts []Mount `json:"mounts,omitempty"`
	// Security is applied last, just before exec.
	Security security.Profile `json:"security"`
	// UserNamespace is true when init runs in its own user namespace as a
	// remapped root: it may not create device nodes, and mounts it copied
	// from the host keep their flags locked.
	UserNamespace bool `json:"userNamespace,omitempty"`
	// RootfsMounted is true when the host already mounted the overlay at
	// Rootfs (it does for user namespaces, with idmapped layers).
	RootfsMounted bool `json:"rootfsMounted,omitempty"`
	// ConsoleFD, when not 0, is a unix socket inherited from the host: init
	// allocates a terminal from the container's devpts, makes its slave the
	// command's stdin, stdout, stderr and controlling terminal, and sends
	// the master back over the socket (mcr run -t).
	ConsoleFD int `json:"consoleFD,omitempty"`
}

// Mount is a bind mount from the host into the container.
type Mount struct {
	Source   string `json:"source"`
	Target   string `json:"target"`
	ReadOnly bool   `json:"readOnly,omitempty"`
	// IDMap shifts file ownership through the container's user namespace:
	// a file the host stores as uid 0 shows as the container's root, and
	// what the container's root writes is stored as uid 0. Needs a user
	// namespace.
	IDMap bool `json:"idmap,omitempty"`
	// TreeFD is set only on the config sent to init, for IDMap mounts: the
	// fd (inherited from the host) of a detached, already idmapped clone
	// of Source that init moves into place with move_mount(2). A remapped
	// root may not create idmapped mounts itself.
	TreeFD int `json:"treeFD,omitempty"`
}

// File descriptors passed to init by the parent (ExtraFiles start at 3).
const (
	ConfigFD = 3 // read end of the config pipe
	ErrorFD  = 4 // write end of the error pipe; closed by a successful exec
)
