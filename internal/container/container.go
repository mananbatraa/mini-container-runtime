// Package container is the host side of the runtime: it creates container
// directories and state, starts the init process in new namespaces and its
// cgroup, waits for it, and lists, stops and removes containers.
package container

import (
	"crypto/rand"
	"encoding/hex"
	"fmt"
	"math/big"
	"regexp"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	"github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
	"github.com/mananbatraa/mini-container-runtime/internal/userns"
)

// Status of a container.
type Status string

// Container lifecycle states.
const (
	Created Status = "created"
	Running Status = "running"
	Stopped Status = "stopped"
)

// Network modes.
const (
	NetworkNone   = "none"   // own network namespace with only loopback
	NetworkHost   = "host"   // share the host's network namespace
	NetworkBridge = "bridge" // own namespace with eth0 on the host bridge
)

// Config is fixed when the container is created.
type Config struct {
	ID       string          `json:"id"`
	Name     string          `json:"name"`
	Image    string          `json:"image"`   // reference as the user typed it
	ImageID  digest.Digest   `json:"imageID"` // config digest
	DiffIDs  []digest.Digest `json:"diffIDs"` // layers in use, for image GC
	Args     []string        `json:"args"`
	Env      []string        `json:"env"`
	Cwd      string          `json:"cwd"`
	User     string          `json:"user,omitempty"`
	Hostname string          `json:"hostname"`
	Network  string          `json:"network"`
	// Ports are published from the host (bridge network only).
	Ports     []network.Port    `json:"ports,omitempty"`
	Resources cgroups.Resources `json:"resources"`
	Mounts    []initproc.Mount  `json:"mounts,omitempty"`
	Readonly  bool              `json:"readonlyRootfs,omitempty"`
	// Init runs a minimal init as PID 1 that reaps zombies and forwards
	// signals, with the command as its child (--init).
	Init     bool             `json:"init,omitempty"`
	Security security.Profile `json:"security"`
	// UserNS maps the container's uids and gids to unprivileged host ids;
	// zero means the container shares the host's user namespace.
	UserNS    userns.Config `json:"userns,omitzero"`
	CreatedAt time.Time     `json:"createdAt"`
	// AutoRemove deletes the container when it exits (run --rm).
	AutoRemove bool `json:"autoRemove,omitempty"`
	// Tty gives the command a terminal from the container's devpts as its
	// stdin, stdout, stderr and controlling terminal (run -t).
	Tty bool `json:"tty,omitempty"`
}

// State changes over the container's life.
type State struct {
	Status     Status    `json:"status"`
	Pid        int       `json:"pid,omitempty"`
	PidStart   uint64    `json:"pidStart,omitempty"` // /proc/<pid>/stat starttime, guards pid reuse
	MonitorPid int       `json:"monitorPid,omitempty"`
	ExitCode   int       `json:"exitCode"`
	OOMKilled  bool      `json:"oomKilled,omitempty"`
	StartedAt  time.Time `json:"startedAt,omitzero"`
	FinishedAt time.Time `json:"finishedAt,omitzero"`
	Error      string    `json:"error,omitempty"`
	// Network is the container's place on the bridge while it runs.
	Network *network.Attachment `json:"network,omitempty"`
}

// Container is a config plus its current state.
type Container struct {
	Config
	State State `json:"state"`
}

// ShortID is the 12-character form shown by ps.
func (c *Container) ShortID() string { return c.ID[:12] }

// NewID returns a random 64-hex-character container ID.
func NewID() string {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return hex.EncodeToString(b)
}

var nameRe = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9_.-]{0,63}$`)

// ValidateName checks a user-supplied container name.
func ValidateName(name string) error {
	if !nameRe.MatchString(name) {
		return fmt.Errorf("invalid container name %q: use 1-64 of [a-zA-Z0-9_.-], starting with a letter or digit", name)
	}
	return nil
}

var (
	adjectives = []string{"brave", "calm", "eager", "fierce", "gentle", "happy", "jolly", "keen", "lucid", "mighty", "nimble", "proud", "quiet", "rapid", "sharp", "tender", "upbeat", "vivid", "witty", "zen"}
	nouns      = []string{"otter", "falcon", "lynx", "heron", "panda", "badger", "cobra", "dingo", "egret", "ferret", "gecko", "ibis", "jaguar", "koala", "lemur", "marten", "newt", "ocelot", "puffin", "quokka"}
)

// RandomName returns a Docker-style "adjective_noun" name.
func RandomName() string {
	pick := func(list []string) string {
		n, err := rand.Int(rand.Reader, big.NewInt(int64(len(list))))
		if err != nil {
			panic(err)
		}
		return list[n.Int64()]
	}
	return pick(adjectives) + "_" + pick(nouns)
}
