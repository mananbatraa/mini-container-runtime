package network

import (
	"bufio"
	"bytes"
	"fmt"
	"net"
	"strings"
)

// FallbackNameservers are used when the host only lists loopback
// resolvers (e.g. systemd-resolved's 127.0.0.53), which a container in its
// own network namespace can't reach. Docker does the same.
var FallbackNameservers = []string{"8.8.8.8", "8.8.4.4"}

// ResolvConf derives a container's resolv.conf from the host's: loopback
// nameservers are dropped (falling back to public resolvers when none is
// left), search and options lines are kept.
func ResolvConf(host []byte) []byte {
	var out bytes.Buffer
	servers := 0
	sc := bufio.NewScanner(bytes.NewReader(host))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || strings.HasPrefix(fields[0], "#") || strings.HasPrefix(fields[0], ";") {
			continue
		}
		switch fields[0] {
		case "nameserver":
			if !usableNameserver(fields) {
				continue // loopback is the host's; IPv6 isn't routed here
			}
			servers++
		case "search", "domain", "options":
		default:
			continue
		}
		out.WriteString(strings.Join(fields, " "))
		out.WriteByte('\n')
	}
	if servers == 0 {
		for _, s := range FallbackNameservers {
			fmt.Fprintf(&out, "nameserver %s\n", s)
		}
	}
	return out.Bytes()
}

// HostResolvConf picks the host file to derive from: systemd-resolved's
// list of real upstream servers when /etc/resolv.conf only names the stub.
func HostResolvConf(read func(string) ([]byte, error)) []byte {
	etc, err := read("/etc/resolv.conf")
	if err == nil && hasUsableNameserver(etc) {
		return etc
	}
	if upstream, uerr := read("/run/systemd/resolve/resolv.conf"); uerr == nil && hasUsableNameserver(upstream) {
		return upstream
	}
	return etc
}

func hasUsableNameserver(b []byte) bool {
	sc := bufio.NewScanner(bytes.NewReader(b))
	for sc.Scan() {
		if usableNameserver(strings.Fields(sc.Text())) {
			return true
		}
	}
	return false
}

// usableNameserver reports whether a resolv.conf line names an IPv4,
// non-loopback server a container can reach.
func usableNameserver(fields []string) bool {
	if len(fields) < 2 || fields[0] != "nameserver" {
		return false
	}
	ip := net.ParseIP(strings.SplitN(fields[1], "%", 2)[0])
	return ip != nil && !ip.IsLoopback() && ip.To4() != nil
}

// Hosts is the container's /etc/hosts.
func Hosts(ip net.IP, hostname string) []byte {
	var b bytes.Buffer
	b.WriteString("127.0.0.1\tlocalhost\n")
	b.WriteString("::1\tlocalhost ip6-localhost ip6-loopback\n")
	if ip != nil {
		fmt.Fprintf(&b, "%s\t%s\n", ip, hostname)
	}
	return b.Bytes()
}
