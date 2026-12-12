package network

import (
	"bytes"
	"errors"
	"fmt"
	"os/exec"
	"strings"
)

// Nft runs an nftables script atomically (one transaction).
type Nft func(script string) error

// ExecNft runs `nft -f -`.
func ExecNft(script string) error {
	path, err := exec.LookPath("nft")
	if err != nil {
		return errors.New("bridge networking needs the nft command (install nftables)")
	}
	cmd := exec.Command(path, "-f", "-")
	cmd.Stdin = strings.NewReader(script)
	var out bytes.Buffer
	cmd.Stdout, cmd.Stderr = &out, &out
	if err := cmd.Run(); err != nil {
		return fmt.Errorf("nft: %w: %s", err, strings.TrimSpace(out.String()))
	}
	return nil
}

// NftTableExists runs `nft list table ip NAME`.
func NftTableExists(table string) bool {
	path, err := exec.LookPath("nft")
	if err != nil {
		return false
	}
	return exec.Command(path, "list", "table", "ip", table).Run() == nil
}

// Ruleset is the script that creates or refreshes this bridge's table.
// Maps keep their elements (the published ports of running containers);
// chains are flushed and refilled, so a re-run converges on these rules
// in one transaction.
//
// Published ports are two maps from (address,) protocol and port to the
// container's address and port, so DNAT is one lookup however many ports
// are published. Traffic from the host itself to its own addresses
// (including 127.0.0.1) goes through the output hook; for loopback that
// also needs route_localnet on the bridge and masquerading, as the
// container could not answer 127.0.0.1. Containers reaching a published
// port (hairpin) are masqueraded too.
func Ruleset(c Config) string {
	t := c.Table()
	var b strings.Builder
	fmt.Fprintf(&b, "add table ip %s\n", t)
	fmt.Fprintf(&b, "add map ip %s published { type inet_proto . inet_service : ipv4_addr . inet_service ; }\n", t)
	fmt.Fprintf(&b, "add map ip %s published_addr { type ipv4_addr . inet_proto . inet_service : ipv4_addr . inet_service ; }\n", t)
	for _, ch := range []struct{ name, hook, prio string }{
		{"prerouting", "prerouting", "dstnat"},
		{"output", "output", "dstnat"},
		{"postrouting", "postrouting", "srcnat"},
	} {
		fmt.Fprintf(&b, "add chain ip %s %s { type nat hook %s priority %s ; policy accept ; }\n", t, ch.name, ch.hook, ch.prio)
		fmt.Fprintf(&b, "flush chain ip %s %s\n", t, ch.name)
	}
	for _, ch := range []string{"prerouting", "output"} {
		fmt.Fprintf(&b, "add rule ip %s %s fib daddr type local dnat ip to ip daddr . meta l4proto . th dport map @published_addr\n", t, ch)
		fmt.Fprintf(&b, "add rule ip %s %s fib daddr type local dnat ip to meta l4proto . th dport map @published\n", t, ch)
	}
	fmt.Fprintf(&b, "add rule ip %s postrouting ip saddr %s oifname != %q masquerade\n", t, c.Subnet, c.Bridge)
	fmt.Fprintf(&b, "add rule ip %s postrouting ip saddr 127.0.0.0/8 oifname %q masquerade\n", t, c.Bridge)
	// Hairpin: a container reaching another one through a published port
	// is DNAT'd back out of the bridge it came in on. The reply would go
	// straight across the bridge, past conntrack (unless br_netfilter is
	// loaded), with the wrong source; masquerading sends it via the host.
	fmt.Fprintf(&b, "add rule ip %s postrouting ip saddr %s oifname %q ct status dnat masquerade\n", t, c.Subnet, c.Bridge)
	return b.String()
}

// element renders a map element for a published port.
func element(p Port, containerIP string) (mapName, key, value string) {
	value = fmt.Sprintf("%s . %d", containerIP, p.ContainerPort)
	if p.HostIP == "" {
		return "published", fmt.Sprintf("%s . %d", p.Proto, p.HostPort), value
	}
	return "published_addr", fmt.Sprintf("%s . %s . %d", p.HostIP, p.Proto, p.HostPort), value
}

// PublishScript adds the container's ports. `create` fails the whole
// transaction if any key is already in the map, so two containers can't
// silently share a host port.
func PublishScript(c Config, ports []Port, containerIP string) string {
	var b strings.Builder
	for _, p := range ports {
		m, k, v := element(p, containerIP)
		fmt.Fprintf(&b, "create element ip %s %s { %s : %s }\n", c.Table(), m, k, v)
	}
	return b.String()
}

// UnpublishScript removes one port.
func UnpublishScript(c Config, p Port) string {
	m, k, _ := element(p, "")
	return fmt.Sprintf("delete element ip %s %s { %s }\n", c.Table(), m, k)
}

// DeleteTableScript removes the bridge's table.
func DeleteTableScript(c Config) string {
	return fmt.Sprintf("delete table ip %s\n", c.Table())
}
