package container

import (
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"

	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	netpkg "github.com/mananbatraa/mini-container-runtime/internal/network"
)

// Generated files bind-mounted into bridge-mode containers.
const (
	resolvConfFile = "resolv.conf"
	hostsFile      = "hosts"
)

// readHostFile is swapped in tests.
var readHostFile = os.ReadFile

// attachNetwork puts the container (init at pid) on the bridge and writes
// its /etc/resolv.conf and /etc/hosts, returned as bind mounts for init.
func (r *Runtime) attachNetwork(c *Container, pid int, start uint64) (*netpkg.Attachment, []initproc.Mount, error) {
	if r.Network == nil {
		return nil, nil, errors.New("bridge networking is not configured")
	}
	a, err := r.Network.Attach(netpkg.AttachRequest{
		ContainerID: c.ID, Pid: pid, PidStart: start, Ports: c.Ports,
	})
	if err != nil {
		return nil, nil, err
	}
	mounts, err := r.writeNetworkFiles(c, net.ParseIP(a.IP))
	if err != nil {
		_ = r.Network.Detach(c.ID)
		return nil, nil, err
	}
	return a, mounts, nil
}

// writeNetworkFiles writes the container's resolv.conf and hosts into its
// state directory. With a user namespace they belong to the container's
// root, so it can edit them as it could in Docker.
func (r *Runtime) writeNetworkFiles(c *Container, ip net.IP) ([]initproc.Mount, error) {
	files := []struct {
		name, target string
		data         []byte
	}{
		{resolvConfFile, "/etc/resolv.conf", netpkg.ResolvConf(netpkg.HostResolvConf(readHostFile))},
		{hostsFile, "/etc/hosts", netpkg.Hosts(ip, c.Hostname)},
	}
	var mounts []initproc.Mount
	for _, f := range files {
		path := filepath.Join(r.Containers.Dir(c.ID), f.name)
		if err := os.WriteFile(path, f.data, 0o644); err != nil {
			return nil, fmt.Errorf("write %s: %w", f.name, err)
		}
		if c.UserNS.Enabled() {
			uid, gid := c.UserNS.Root()
			if err := os.Chown(path, int(uid), int(gid)); err != nil {
				return nil, fmt.Errorf("chown %s: %w", f.name, err)
			}
		}
		mounts = append(mounts, initproc.Mount{Source: path, Target: f.target})
	}
	return mounts, nil
}

// detachNetwork releases the container's address and published ports. It
// is called on every exit path and does nothing for other network modes
// or a container that holds no lease.
func (r *Runtime) detachNetwork(c *Container) {
	if c.Network != NetworkBridge || r.Network == nil {
		return
	}
	if err := r.Network.Detach(c.ID); err != nil {
		_, _ = fmt.Fprintf(os.Stderr, "mcr: release network of %s: %v\n", c.ShortID(), err)
	}
}

// PublishedPorts are the container's port mappings as published: with the
// host ports picked at start while it runs on the bridge, otherwise as
// configured (a host port of 0 still to be picked).
func PublishedPorts(c *Container) []netpkg.Port {
	if c.State.Network != nil && DisplayStatus(c) == Running {
		return c.State.Network.Ports
	}
	return c.Ports
}
