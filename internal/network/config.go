// Package network gives containers a bridged network: a host bridge with
// the subnet's gateway address, a veth pair per container (the container
// end becomes its eth0), addresses from a lease-based IPAM shared by every
// mcr state root on the host, masquerading for outbound traffic and
// published ports through an nftables map.
package network

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"regexp"
	"strings"
)

// Defaults for the bridge network.
const (
	DefaultBridge = "mcr0"
	DefaultSubnet = "10.88.0.0/16"
	DefaultRunDir = "/run/mcr"
)

// Config describes the bridge network. One bridge per host: every mcr
// process that uses it must agree on the subnet.
type Config struct {
	Bridge string
	Subnet *net.IPNet
	// Gateway is the bridge's address: the subnet's first host.
	Gateway net.IP
	// RunDir holds the lease files and the lock (tmpfs: leases die with
	// the boot, as the containers do).
	RunDir string
}

// Getenv reads one environment variable.
type Getenv func(string) string

var bridgeNameRe = regexp.MustCompile(`^[a-zA-Z][a-zA-Z0-9_]{0,14}$`)

// ConfigFromEnv reads MCR_BRIDGE, MCR_BRIDGE_SUBNET and MCR_RUN_DIR.
func ConfigFromEnv(getenv Getenv) (Config, error) {
	bridge := getenv("MCR_BRIDGE")
	if bridge == "" {
		bridge = DefaultBridge
	}
	subnet := getenv("MCR_BRIDGE_SUBNET")
	if subnet == "" {
		subnet = DefaultSubnet
	}
	runDir := getenv("MCR_RUN_DIR")
	if runDir == "" {
		runDir = DefaultRunDir
	}
	return NewConfig(bridge, subnet, runDir)
}

// NewConfig validates a bridge name and an IPv4 subnet.
func NewConfig(bridge, subnet, runDir string) (Config, error) {
	if !bridgeNameRe.MatchString(bridge) {
		return Config{}, fmt.Errorf("bridge name %q: use 1-15 of [a-zA-Z0-9_], starting with a letter", bridge)
	}
	ip, n, err := net.ParseCIDR(subnet)
	if err != nil {
		return Config{}, fmt.Errorf("bridge subnet: %w", err)
	}
	if ip.To4() == nil {
		return Config{}, fmt.Errorf("bridge subnet %s: only IPv4 is supported", subnet)
	}
	if !ip.Equal(n.IP) {
		return Config{}, fmt.Errorf("bridge subnet %s has host bits set (did you mean %s?)", subnet, n)
	}
	if ones, _ := n.Mask.Size(); ones > 29 || ones < 8 {
		return Config{}, fmt.Errorf("bridge subnet %s: prefix must be /8 to /29", subnet)
	}
	if !filepath.IsAbs(runDir) {
		return Config{}, errors.New("MCR_RUN_DIR must be absolute")
	}
	n.IP = n.IP.To4()
	return Config{Bridge: bridge, Subnet: n, Gateway: nthHost(n, 1), RunDir: runDir}, nil
}

// Table is the nftables table (family ip) holding this bridge's rules.
func (c Config) Table() string { return "mcr_" + strings.ToLower(c.Bridge) }

// GatewayNet is the gateway address with the subnet's prefix, as assigned
// to the bridge.
func (c Config) GatewayNet() *net.IPNet { return &net.IPNet{IP: c.Gateway, Mask: c.Subnet.Mask} }

func (c Config) dir() string          { return filepath.Join(c.RunDir, "net", c.Bridge) }
func (c Config) leaseDir() string     { return filepath.Join(c.dir(), "leases") }
func (c Config) lockPath() string     { return filepath.Join(c.dir(), "lock") }
func (c Config) lastPath() string     { return filepath.Join(c.dir(), "last-ip") }
func (c Config) rulesetStamp() string { return filepath.Join(c.dir(), "ruleset.sha256") }
func (c Config) leasePath(ip net.IP) string {
	return filepath.Join(c.leaseDir(), ip.String())
}

// nthHost returns the subnet's address plus n.
func nthHost(n *net.IPNet, i uint32) net.IP {
	base := n.IP.To4()
	v := uint32(base[0])<<24 | uint32(base[1])<<16 | uint32(base[2])<<8 | uint32(base[3])
	v += i
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)).To4()
}

// hostCount is the number of addresses in the subnet.
func hostCount(n *net.IPNet) uint32 {
	ones, bits := n.Mask.Size()
	return 1 << uint(bits-ones)
}

// MACFor derives a container's MAC from its IPv4 address (locally
// administered, like Docker's 02:42 prefix). The same address always gets
// the same MAC, so a neighbour cache entry left by a previous container
// with that address stays right.
func MACFor(ip net.IP) net.HardwareAddr {
	ip4 := ip.To4()
	return net.HardwareAddr{0x02, 0x42, ip4[0], ip4[1], ip4[2], ip4[3]}
}

// bridgeMAC is fixed so the bridge keeps its address as ports come and go
// (by default it takes the lowest MAC of its ports).
func (c Config) bridgeMAC() net.HardwareAddr {
	mac := MACFor(c.Gateway)
	mac[1] = 0x43
	return mac
}

// HostVeth names the host end of a container's veth pair.
func HostVeth(containerID string) string {
	if len(containerID) > 12 {
		containerID = containerID[:12]
	}
	return "mcr" + containerID
}
