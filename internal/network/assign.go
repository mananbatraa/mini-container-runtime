package network

import (
	"fmt"
	"math/rand/v2"
	"net"
	"os"
	"strconv"
	"strings"
)

// Linux's default net.ipv4.ip_local_port_range, used when it can't be read.
const (
	defaultEphemeralLo = 32768
	defaultEphemeralHi = 60999
)

// EphemeralRange reads the host's ephemeral port range (the
// net.ipv4.ip_local_port_range sysctl), the pool Docker also picks
// published ports from. A missing or malformed file gives Linux's default.
func EphemeralRange(read func(string) ([]byte, error)) (lo, hi uint16) {
	b, err := read("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		return defaultEphemeralLo, defaultEphemeralHi
	}
	f := strings.Fields(string(b))
	if len(f) != 2 {
		return defaultEphemeralLo, defaultEphemeralHi
	}
	a, errA := strconv.ParseUint(f[0], 10, 16)
	z, errZ := strconv.ParseUint(f[1], 10, 16)
	if errA != nil || errZ != nil || a == 0 || z < a {
		return defaultEphemeralLo, defaultEphemeralHi
	}
	return uint16(a), uint16(z)
}

// HostPortFree reports whether a host socket for p could be bound now, so
// a picked port doesn't shadow a host service: published ports are DNAT'd
// before a local listener would see the traffic. Binding 0.0.0.0 also
// fails while any single address holds the port.
func HostPortFree(p Port) bool {
	addr := p.Public()
	if p.Proto == "udp" {
		c, err := net.ListenPacket("udp4", addr)
		if err != nil {
			return false
		}
		_ = c.Close()
		return true
	}
	l, err := net.Listen("tcp4", addr)
	if err != nil {
		return false
	}
	_ = l.Close()
	return true
}

// Assign returns a copy of ports in which every HostPort 0 is replaced by
// a port from [lo, hi] that no held mapping (other containers' leases) or
// earlier mapping of the same request claims and that free accepts. The
// scan starts at lo+start and wraps around, so it visits each port once.
func Assign(ports, held []Port, lo, hi uint16, start int, free func(Port) bool) ([]Port, error) {
	out := make([]Port, len(ports))
	copy(out, ports)
	taken := append([]Port(nil), held...)
	for _, p := range out {
		if p.HostPort != 0 {
			taken = append(taken, p)
		}
	}
	size := int(hi) - int(lo) + 1
	for i := range out {
		if out[i].HostPort != 0 {
			continue
		}
		picked := false
		for n := range size {
			cand := out[i]
			cand.HostPort = uint16(int(lo) + (start+n)%size)
			if claimed(cand, taken) || !free(cand) {
				continue
			}
			out[i], picked = cand, true
			taken = append(taken, cand)
			break
		}
		if !picked {
			return nil, fmt.Errorf("publish %s: no free host port in %d-%d", out[i], lo, hi)
		}
	}
	return out, nil
}

func claimed(p Port, taken []Port) bool {
	for _, q := range taken {
		if p.Conflicts(q) {
			return true
		}
	}
	return false
}

// assignHostPorts picks the host ports the request leaves open, avoiding
// those the live leases publish. The caller holds the lock, so two mcr
// processes can't pick the same port.
func (m *Manager) assignHostPorts(leases []Lease, ports []Port) ([]Port, error) {
	open := false
	for _, p := range ports {
		open = open || p.HostPort == 0
	}
	if !open {
		return ports, nil
	}
	var held []Port
	for _, l := range leases {
		held = append(held, l.Ports...)
	}
	rangeOf, free, intn := m.PortRange, m.PortFree, m.Intn
	if rangeOf == nil {
		rangeOf = func() (uint16, uint16) { return EphemeralRange(os.ReadFile) }
	}
	if free == nil {
		free = HostPortFree
	}
	if intn == nil {
		intn = rand.IntN
	}
	lo, hi := rangeOf()
	return Assign(ports, held, lo, hi, intn(int(hi)-int(lo)+1), free)
}
