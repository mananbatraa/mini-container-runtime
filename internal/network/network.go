package network

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"strings"

	"github.com/mananbatraa/mini-container-runtime/internal/fsutil"
	"github.com/mananbatraa/mini-container-runtime/internal/netlink"
	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
)

// Manager attaches containers to the bridge and detaches them. Every
// change happens under one host-wide lock file, so concurrent mcr
// processes (and different state roots) share the address pool and the
// published ports safely.
type Manager struct {
	Config Config
	// Nft runs nftables scripts (ExecNft by default).
	Nft Nft
	// Alive checks a lease's process (procfs by default).
	Alive Liveness
	// ProcNetns is the path of a pid's network namespace (default
	// /proc/PID/ns/net).
	ProcNetns func(pid int) string
	// Sysctl writes a /proc/sys file (default: os.WriteFile).
	Sysctl func(path, value string) error
	// TableExists reports whether an nftables table (family ip) exists.
	TableExists func(table string) bool
	// PortRange is the pool for host ports left to pick (default: the
	// host's ephemeral range), PortFree checks one can be bound (default
	// HostPortFree) and Intn picks where the scan starts (math/rand).
	PortRange func() (lo, hi uint16)
	PortFree  func(Port) bool
	Intn      func(n int) int
}

// NewManager returns a manager with the real system hooks.
func NewManager(c Config) *Manager {
	return &Manager{
		Config:    c,
		Nft:       ExecNft,
		Alive:     procfs.Running,
		ProcNetns: func(pid int) string { return "/proc/" + strconv.Itoa(pid) + "/ns/net" },
		Sysctl: func(path, value string) error {
			return os.WriteFile(path, []byte(value), 0o644)
		},
		TableExists: NftTableExists,
		PortRange:   func() (uint16, uint16) { return EphemeralRange(os.ReadFile) },
		PortFree:    HostPortFree,
	}
}

// Attachment is a container's place on the bridge, kept in its state.
type Attachment struct {
	Bridge    string `json:"bridge"`
	IP        string `json:"ip"`
	PrefixLen int    `json:"prefixLen"`
	Gateway   string `json:"gateway"`
	MAC       string `json:"mac"`
	HostVeth  string `json:"hostVeth"`
	Ports     []Port `json:"ports,omitempty"`
}

// AttachRequest names the container and its running init process.
type AttachRequest struct {
	ContainerID string
	Pid         int
	PidStart    uint64
	Ports       []Port
}

func (m *Manager) lock() (*fsutil.Lock, error) {
	if err := os.MkdirAll(m.Config.dir(), 0o700); err != nil {
		return nil, err
	}
	return fsutil.LockFile(m.Config.lockPath())
}

// Attach connects the container's network namespace (that of req.Pid) to
// the bridge: it allocates an address, creates the veth pair with its
// container end as eth0, configures eth0 and the default route from the
// host (so it works the same with a user namespace, whose root could not
// touch the host), and publishes the ports, picking a free host port for
// each that leaves it open (the attachment has the ports as published).
// On failure nothing is left behind.
func (m *Manager) Attach(req AttachRequest) (_ *Attachment, err error) {
	if err := CheckPorts(req.Ports); err != nil {
		return nil, err
	}
	l, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Unlock() }()

	leases, err := m.reclaim()
	if err != nil {
		return nil, err
	}
	if err := portConflict(leases, req.Ports); err != nil {
		return nil, err
	}
	ports, err := m.assignHostPorts(leases, req.Ports)
	if err != nil {
		return nil, err
	}
	host, err := netlink.Dial()
	if err != nil {
		return nil, err
	}
	defer func() { _ = host.Close() }()
	bridge, err := m.ensureBridge(host)
	if err != nil {
		return nil, err
	}
	ip, err := Allocate(m.Config, leases, readLast(m.Config))
	if err != nil {
		return nil, err
	}
	if err := writeLast(m.Config, ip); err != nil {
		return nil, err
	}
	a := &Attachment{
		Bridge: m.Config.Bridge, IP: ip.String(), Gateway: m.Config.Gateway.String(),
		MAC: MACFor(ip).String(), HostVeth: HostVeth(req.ContainerID), Ports: ports,
	}
	a.PrefixLen, _ = m.Config.Subnet.Mask.Size()

	nsPath := m.ProcNetns(req.Pid)
	ns, err := os.Open(nsPath)
	if err != nil {
		return nil, fmt.Errorf("container network namespace: %w", err)
	}
	defer func() { _ = ns.Close() }()
	if err := host.AddVeth(a.HostVeth, "eth0", MACFor(ip), int(ns.Fd())); err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			m.deleteVeth(host, a.HostVeth)
		}
	}()
	veth, err := host.LinkByName(a.HostVeth)
	if err != nil {
		return nil, err
	}
	if err := host.SetUp(veth.Index, bridge.Index); err != nil {
		return nil, err
	}
	if err := configureContainerEnd(nsPath, &net.IPNet{IP: ip, Mask: m.Config.Subnet.Mask}, m.Config.Gateway); err != nil {
		return nil, err
	}
	if len(ports) > 0 {
		if err := m.Nft(PublishScript(m.Config, ports, a.IP)); err != nil {
			return nil, fmt.Errorf("publish ports: %w", err)
		}
		defer func() {
			if err != nil {
				m.unpublish(ports)
			}
		}()
	}
	if err := writeLease(m.Config, Lease{
		IP: a.IP, ContainerID: req.ContainerID, Pid: req.Pid, PidStart: req.PidStart,
		HostVeth: a.HostVeth, Ports: ports,
	}); err != nil {
		return nil, fmt.Errorf("record lease: %w", err)
	}
	return a, nil
}

// configureContainerEnd brings up lo and eth0 inside the namespace,
// assigns the address and routes everything via the gateway.
func configureContainerEnd(nsPath string, addr *net.IPNet, gw net.IP) error {
	c, err := netlink.DialNetns(nsPath)
	if err != nil {
		return err
	}
	defer func() { _ = c.Close() }()
	for _, name := range []string{"lo", "eth0"} {
		link, err := c.LinkByName(name)
		if err != nil {
			return err
		}
		if name == "eth0" {
			if err := c.AddAddr(link.Index, addr); err != nil {
				return err
			}
		}
		if err := c.SetUp(link.Index, 0); err != nil {
			return err
		}
		if name == "eth0" {
			return c.AddDefaultRoute(gw, link.Index)
		}
	}
	return nil
}

// ensureBridge creates the bridge if needed, gives it the gateway address,
// brings it up, and (re)applies the sysctls and the nftables table.
func (m *Manager) ensureBridge(host *netlink.Conn) (netlink.Link, error) {
	c := m.Config
	br, err := host.LinkByName(c.Bridge)
	if errors.Is(err, netlink.ErrNotFound) {
		if err = host.AddBridge(c.Bridge, c.bridgeMAC()); err == nil {
			br, err = host.LinkByName(c.Bridge)
		}
	}
	if err != nil {
		return br, err
	}
	if br.Kind != "bridge" {
		return br, fmt.Errorf("%s exists and is a %q link, not a bridge", c.Bridge, br.Kind)
	}
	if err := host.AddAddr(br.Index, c.GatewayNet()); err != nil {
		return br, err
	}
	if err := host.SetUp(br.Index, 0); err != nil {
		return br, err
	}
	for path, value := range map[string]string{
		"/proc/sys/net/ipv4/ip_forward": "1",
		// Lets published ports answer on 127.0.0.1 (DNAT'd out of the bridge).
		"/proc/sys/net/ipv4/conf/" + c.Bridge + "/route_localnet": "1",
	} {
		if err := m.Sysctl(path, value); err != nil {
			return br, fmt.Errorf("sysctl %s: %w", strings.TrimPrefix(path, "/proc/sys/"), err)
		}
	}
	if err := m.ensureRuleset(); err != nil {
		return br, fmt.Errorf("nftables rules: %w", err)
	}
	return br, nil
}

// ensureRuleset applies the table unless the last applied version (a
// digest in the run directory) is current and the table still exists.
// Re-applying flushes and refills chains, a 30 ms kernel commit that
// would otherwise be paid by every container start.
func (m *Manager) ensureRuleset() error {
	want := Ruleset(m.Config)
	sum := sha256.Sum256([]byte(want))
	digest := hex.EncodeToString(sum[:])
	if b, err := os.ReadFile(m.Config.rulesetStamp()); err == nil && string(b) == digest && m.TableExists(m.Config.Table()) {
		return nil
	}
	if err := m.Nft(want); err != nil {
		return err
	}
	return os.WriteFile(m.Config.rulesetStamp(), []byte(digest), 0o600)
}

func (m *Manager) deleteVeth(host *netlink.Conn, name string) {
	if link, err := host.LinkByName(name); err == nil {
		_ = host.DeleteLink(link.Index)
	}
}

func (m *Manager) unpublish(ports []Port) {
	for _, p := range ports {
		_ = m.Nft(UnpublishScript(m.Config, p)) // missing is fine
	}
}

// release undoes a lease: its published ports and the lease file. The
// veth pair is left to the kernel, which deletes it with the container's
// network namespace once the last process in it is gone; deleting it here
// would only wait for an RCU grace period (20-70 ms) on every exit.
func (m *Manager) release(l Lease) error {
	m.unpublish(l.Ports)
	return removeLease(m.Config, l.IP)
}

// reclaim releases leases whose process is gone and returns the live ones.
// The caller holds the lock.
func (m *Manager) reclaim() ([]Lease, error) {
	all, err := readLeases(m.Config)
	if err != nil {
		return nil, err
	}
	live := all[:0]
	for _, l := range all {
		if m.Alive(l.Pid, l.PidStart) {
			live = append(live, l)
			continue
		}
		if err := m.release(l); err != nil {
			return nil, fmt.Errorf("reclaim lease %s: %w", l.IP, err)
		}
	}
	return live, nil
}

// Detach releases every lease of the container. Detaching a container that
// holds none is not an error, so every exit path can call it.
func (m *Manager) Detach(containerID string) error {
	if _, err := os.Stat(m.Config.leaseDir()); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	l, err := m.lock()
	if err != nil {
		return err
	}
	defer func() { _ = l.Unlock() }()
	leases, err := readLeases(m.Config)
	if err != nil {
		return err
	}
	for _, lease := range leases {
		if lease.ContainerID == containerID {
			if err := m.release(lease); err != nil {
				return err
			}
		}
	}
	return nil
}

// Leases lists the live leases (reclaiming stale ones first).
func (m *Manager) Leases() ([]Lease, error) {
	l, err := m.lock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Unlock() }()
	return m.reclaim()
}

// Prune removes the bridge and its nftables table when no container uses
// them. It reports whether anything was removed.
func (m *Manager) Prune() (bool, error) {
	l, err := m.lock()
	if err != nil {
		return false, err
	}
	defer func() { _ = l.Unlock() }()
	live, err := m.reclaim()
	if err != nil {
		return false, err
	}
	if len(live) > 0 {
		return false, fmt.Errorf("bridge %s is in use by %d container(s)", m.Config.Bridge, len(live))
	}
	removed := false
	host, err := netlink.Dial()
	if err != nil {
		return false, err
	}
	defer func() { _ = host.Close() }()
	if br, err := host.LinkByName(m.Config.Bridge); err == nil {
		if err := host.DeleteLink(br.Index); err != nil {
			return false, err
		}
		removed = true
	} else if !errors.Is(err, netlink.ErrNotFound) {
		return false, err
	}
	if err := m.Nft(DeleteTableScript(m.Config)); err == nil {
		removed = true
	}
	_ = os.Remove(m.Config.leaseDir()) // empty now; the lock file stays
	_ = os.Remove(m.Config.rulesetStamp())
	return removed, nil
}
