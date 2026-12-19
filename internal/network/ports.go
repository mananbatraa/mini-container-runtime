package network

import (
	"fmt"
	"net"
	"sort"
	"strconv"
	"strings"
)

// Port is one published port: traffic for HostIP:HostPort/Proto on the
// host is forwarded to ContainerPort in the container. An empty HostIP
// means every host address. A HostPort of 0 asks for a free port from the
// host's ephemeral range, picked when the container starts (Assign).
type Port struct {
	HostIP        string `json:"hostIP,omitempty"`
	HostPort      uint16 `json:"hostPort"`
	ContainerPort uint16 `json:"containerPort"`
	Proto         string `json:"proto"`
}

// String renders the mapping the way docker ps does. A port still waiting
// for its host port reads 80/tcp (or 127.0.0.1::80/tcp).
func (p Port) String() string {
	if p.HostPort == 0 {
		if p.HostIP == "" {
			return p.Private()
		}
		return fmt.Sprintf("%s::%s", p.HostIP, p.Private())
	}
	return fmt.Sprintf("%s->%s", p.Public(), p.Private())
}

// Private is the container side, 80/tcp.
func (p Port) Private() string { return fmt.Sprintf("%d/%s", p.ContainerPort, p.Proto) }

// Public is the host side, 0.0.0.0:32768.
func (p Port) Public() string {
	ip := p.HostIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	return net.JoinHostPort(ip, strconv.Itoa(int(p.HostPort)))
}

const publishSyntax = "[[HOST_IP:][HOST_PORT]:]CONTAINER_PORT[/tcp|udp]"

// ParsePorts parses one -p value:
//
//	80                     container port 80, host port picked at start
//	8080:80                host port 8080
//	127.0.0.1:8080:80      only on that host address
//	127.0.0.1::80          that address, host port picked at start
//	8000-8002:80-82        ranges of the same length, mapped in order
//	9000-9002              a range of container ports, host ports picked
//	53:53/udp              the protocol, tcp by default
//
// A range yields one mapping per port.
func ParsePorts(s string) ([]Port, error) {
	spec, proto, hasProto := strings.Cut(s, "/")
	if !hasProto {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return nil, fmt.Errorf("publish %q: protocol must be tcp or udp", s)
	}
	parts := strings.Split(spec, ":")
	var hostIP, hostSpec, ctrSpec string
	switch len(parts) {
	case 1:
		ctrSpec = parts[0]
	case 2:
		hostSpec, ctrSpec = parts[0], parts[1]
		if hostSpec == "" {
			return nil, fmt.Errorf("publish %q: empty host port (leave out the colon to have one picked)", s)
		}
	case 3:
		ip := net.ParseIP(parts[0])
		if ip == nil || ip.To4() == nil {
			return nil, fmt.Errorf("publish %q: host address %q is not an IPv4 address", s, parts[0])
		}
		if !ip.IsUnspecified() {
			hostIP = ip.To4().String()
		}
		hostSpec, ctrSpec = parts[1], parts[2]
	default:
		return nil, fmt.Errorf("publish %q: want %s", s, publishSyntax)
	}
	ctrLo, ctrHi, err := parsePortRange(ctrSpec)
	if err != nil {
		return nil, fmt.Errorf("publish %q: container port: %w", s, err)
	}
	var hostLo, hostHi uint16
	if hostSpec != "" {
		if hostLo, hostHi, err = parsePortRange(hostSpec); err != nil {
			return nil, fmt.Errorf("publish %q: host port: %w", s, err)
		}
		if hostHi-hostLo != ctrHi-ctrLo {
			return nil, fmt.Errorf("publish %q: host range has %d ports and container range %d; they must match",
				s, int(hostHi-hostLo)+1, int(ctrHi-ctrLo)+1)
		}
	}
	ports := make([]Port, 0, int(ctrHi-ctrLo)+1)
	for i := 0; i <= int(ctrHi-ctrLo); i++ {
		p := Port{HostIP: hostIP, ContainerPort: ctrLo + uint16(i), Proto: proto}
		if hostSpec != "" {
			p.HostPort = hostLo + uint16(i)
		}
		ports = append(ports, p)
	}
	return ports, nil
}

// parsePortRange parses 80 or 8000-8010.
func parsePortRange(s string) (lo, hi uint16, err error) {
	a, b, isRange := strings.Cut(s, "-")
	if lo, err = parsePortNumber(a); err != nil {
		return 0, 0, err
	}
	if !isRange {
		return lo, lo, nil
	}
	if hi, err = parsePortNumber(b); err != nil {
		return 0, 0, err
	}
	if hi < lo {
		return 0, 0, fmt.Errorf("range %q ends before it starts", s)
	}
	return lo, hi, nil
}

func parsePortNumber(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%q is not a port number (1-65535)", s)
	}
	return uint16(n), nil
}

// ExposedPorts turns an image's ExposedPorts keys (80/tcp, 53/udp, 8080,
// 7000-7002/tcp) into mappings whose host ports are picked at start, for
// run -P. Protocols mcr can't publish (sctp) are skipped. The result is
// sorted by protocol and port, so -P is deterministic.
func ExposedPorts(exposed map[string]struct{}) ([]Port, error) {
	var ports []Port
	for key := range exposed {
		spec, proto, hasProto := strings.Cut(key, "/")
		if !hasProto {
			proto = "tcp"
		}
		proto = strings.ToLower(proto)
		if proto != "tcp" && proto != "udp" {
			continue
		}
		lo, hi, err := parsePortRange(spec)
		if err != nil {
			return nil, fmt.Errorf("image exposes %q: %w", key, err)
		}
		for p := int(lo); p <= int(hi); p++ {
			ports = append(ports, Port{ContainerPort: uint16(p), Proto: proto})
		}
	}
	sort.Slice(ports, func(i, j int) bool {
		if ports[i].Proto != ports[j].Proto {
			return ports[i].Proto < ports[j].Proto
		}
		return ports[i].ContainerPort < ports[j].ContainerPort
	})
	return ports, nil
}

// Conflicts reports whether two mappings claim the same host socket: the
// same protocol and port on the same address, or on every address. A port
// still to be picked conflicts with nothing: Assign avoids the others.
func (p Port) Conflicts(q Port) bool {
	if p.HostPort == 0 || q.HostPort == 0 {
		return false
	}
	if p.Proto != q.Proto || p.HostPort != q.HostPort {
		return false
	}
	return p.HostIP == "" || q.HostIP == "" || p.HostIP == q.HostIP
}

// CheckPorts rejects mappings of one container that conflict with each
// other.
func CheckPorts(ports []Port) error {
	for i := range ports {
		for j := i + 1; j < len(ports); j++ {
			if ports[i].Conflicts(ports[j]) {
				return fmt.Errorf("ports %s and %s both claim host port %d/%s", ports[i], ports[j], ports[i].HostPort, ports[i].Proto)
			}
		}
	}
	return nil
}

// FormatPorts joins mappings for ps.
func FormatPorts(ports []Port) string {
	s := make([]string, len(ports))
	for i, p := range ports {
		s[i] = p.String()
	}
	return strings.Join(s, ", ")
}
