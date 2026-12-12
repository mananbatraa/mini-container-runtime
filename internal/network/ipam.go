package network

import (
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"strings"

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

// Allocate returns the first free host address after last (the address
// handed out most recently; nil starts at the bottom), wrapping around at
// the end of the subnet. Free means not the network address, the gateway,
// the broadcast address or a leased one.
//
// Addresses go round rather than lowest-first because a container's
// network namespace outlives its last process for a moment: the kernel
// tears it down asynchronously, and until it does, the old veth is still
// a bridge port answering for the address and its MAC (derived from the
// address, so the same). A new container given that address at once would
// have its traffic answered by the dying namespace (a "connection
// refused" seen in tests). Docker's IPAM hands out addresses the same way.
func Allocate(c Config, leased []Lease, last net.IP) (net.IP, error) {
	used := make(map[string]bool, len(leased))
	for _, l := range leased {
		used[l.IP] = true
	}
	n := hostCount(c.Subnet)
	start := uint32(0)
	if last4 := last.To4(); last4 != nil && c.Subnet.Contains(last4) {
		start = ipIndex(c.Subnet, last4)
	}
	for k := uint32(1); k < n; k++ {
		i := (start + k) % n
		if i == 0 || i == n-1 {
			continue // network and broadcast addresses
		}
		ip := nthHost(c.Subnet, i)
		if ip.Equal(c.Gateway) || used[ip.String()] {
			continue
		}
		return ip, nil
	}
	return nil, fmt.Errorf("bridge %s: no free address left in %s", c.Bridge, c.Subnet)
}

// ipIndex is ip's offset from the subnet's address.
func ipIndex(n *net.IPNet, ip net.IP) uint32 {
	a, b := n.IP.To4(), ip.To4()
	return (uint32(b[0])<<24 | uint32(b[1])<<16 | uint32(b[2])<<8 | uint32(b[3])) -
		(uint32(a[0])<<24 | uint32(a[1])<<16 | uint32(a[2])<<8 | uint32(a[3]))
}

// readLast returns the address handed out most recently, or nil.
func readLast(c Config) net.IP {
	b, err := os.ReadFile(c.lastPath())
	if err != nil {
		return nil
	}
	return net.ParseIP(strings.TrimSpace(string(b))).To4()
}

func writeLast(c Config, ip net.IP) error {
	if err := os.MkdirAll(c.dir(), 0o700); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(c.lastPath(), []byte(ip.String()+"\n"), 0o600)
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
