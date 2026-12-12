package network

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sort"

	"github.com/mananbatraa/mini-container-runtime/internal/fsutil"
)

// Lease records an address held by a running container: one file per
// address under the bridge's lease directory. A lease is tied to the
// container's init process (pid + start time), so one whose process is
// gone (a crashed monitor, a deleted state root) is reclaimed by the next
// allocation instead of leaking the address and its published ports.
type Lease struct {
	IP          string `json:"ip"`
	ContainerID string `json:"containerID"`
	Pid         int    `json:"pid"`
	PidStart    uint64 `json:"pidStart"`
	HostVeth    string `json:"hostVeth"`
	Ports       []Port `json:"ports,omitempty"`
}

// Liveness reports whether the process a lease belongs to still runs.
type Liveness func(pid int, start uint64) bool

// readLeases lists the bridge's lease files.
func readLeases(c Config) ([]Lease, error) {
	entries, err := os.ReadDir(c.leaseDir())
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Lease
	for _, e := range entries {
		if net.ParseIP(e.Name()) == nil {
			continue // temp files of an interrupted write
		}
		var l Lease
		if err := fsutil.ReadJSON(c.leaseDir()+"/"+e.Name(), &l); err != nil {
			return nil, err
		}
		out = append(out, l)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].IP < out[j].IP })
	return out, nil
}

func writeLease(c Config, l Lease) error {
	if err := os.MkdirAll(c.leaseDir(), 0o700); err != nil {
		return err
	}
	return fsutil.WriteJSON(c.leasePath(net.ParseIP(l.IP)), l, 0o600)
}

func removeLease(c Config, ip string) error {
	err := os.Remove(c.leasePath(net.ParseIP(ip)))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	return err
}

// Allocate returns the lowest free host address of the subnet: not the
// network address, the gateway, the broadcast address or a leased one.
func Allocate(c Config, leased []Lease) (net.IP, error) {
	used := make(map[string]bool, len(leased))
	for _, l := range leased {
		used[l.IP] = true
	}
	n := hostCount(c.Subnet)
	for i := uint32(1); i < n-1; i++ {
		ip := nthHost(c.Subnet, i)
		if ip.Equal(c.Gateway) || used[ip.String()] {
			continue
		}
		return ip, nil
	}
	return nil, fmt.Errorf("bridge %s: no free address left in %s", c.Bridge, c.Subnet)
}

// portConflict finds a live lease that already publishes one of ports.
func portConflict(leases []Lease, ports []Port) error {
	for _, l := range leases {
		for _, held := range l.Ports {
			for _, p := range ports {
				if p.Conflicts(held) {
					id := l.ContainerID
					if len(id) > 12 {
						id = id[:12]
					}
					return fmt.Errorf("host port %d/%s is already published by container %s (%s)", p.HostPort, p.Proto, id, held)
				}
			}
		}
	}
	return nil
}
