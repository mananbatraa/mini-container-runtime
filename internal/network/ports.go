package network

import (
	"fmt"
	"net"
	"strconv"
	"strings"
)

// Port is one published port: traffic for HostIP:HostPort/Proto on the
// host is forwarded to ContainerPort in the container. An empty HostIP
// means every host address.
type Port struct {
	HostIP        string `json:"hostIP,omitempty"`
	HostPort      uint16 `json:"hostPort"`
	ContainerPort uint16 `json:"containerPort"`
	Proto         string `json:"proto"`
}

// String renders the mapping the way docker ps does.
func (p Port) String() string {
	ip := p.HostIP
	if ip == "" {
		ip = "0.0.0.0"
	}
	return fmt.Sprintf("%s:%d->%d/%s", ip, p.HostPort, p.ContainerPort, p.Proto)
}

// ParsePort parses -p [HOST_IP:]HOST_PORT:CONTAINER_PORT[/tcp|/udp].
// Unlike Docker there is no random host port: both ports are required.
func ParsePort(s string) (Port, error) {
	spec, proto, hasProto := strings.Cut(s, "/")
	if !hasProto {
		proto = "tcp"
	}
	if proto != "tcp" && proto != "udp" {
		return Port{}, fmt.Errorf("publish %q: protocol must be tcp or udp", s)
	}
	parts := strings.Split(spec, ":")
	var p Port
	p.Proto = proto
	switch len(parts) {
	case 2:
	case 3:
		ip := net.ParseIP(parts[0])
		if ip == nil || ip.To4() == nil {
			return Port{}, fmt.Errorf("publish %q: host address %q is not an IPv4 address", s, parts[0])
		}
		if !ip.IsUnspecified() {
			p.HostIP = ip.To4().String()
		}
		parts = parts[1:]
	default:
		return Port{}, fmt.Errorf("publish %q: want [HOST_IP:]HOST_PORT:CONTAINER_PORT[/PROTO]", s)
	}
	var err error
	if p.HostPort, err = parsePortNumber(parts[0]); err != nil {
		return Port{}, fmt.Errorf("publish %q: host port: %w", s, err)
	}
	if p.ContainerPort, err = parsePortNumber(parts[1]); err != nil {
		return Port{}, fmt.Errorf("publish %q: container port: %w", s, err)
	}
	return p, nil
}

func parsePortNumber(s string) (uint16, error) {
	n, err := strconv.ParseUint(s, 10, 16)
	if err != nil || n == 0 {
		return 0, fmt.Errorf("%q is not a port number (1-65535)", s)
	}
	return uint16(n), nil
}

// Conflicts reports whether two mappings claim the same host socket: the
// same protocol and port on the same address, or on every address.
func (p Port) Conflicts(q Port) bool {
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
