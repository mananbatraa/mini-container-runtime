package integration

import (
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/netlink"
)

// startServer runs a detached probe TCP server on port in the container
// and waits until it listens.
func startServer(t *testing.T, name string, port int, flags ...string) inspected {
	t.Helper()
	args := append([]string{"run", "-d", "--name", name, "--hostname", name, "--net", "bridge"}, flags...)
	args = append(args, probeRef, "/bin/probe", "serve", strconv.Itoa(port))
	if r := mcr(t, args...); r.code != 0 {
		t.Fatalf("run server: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", name) })
	waitFor(t, name+" listening", func() bool {
		return strings.Contains(mcr(t, "logs", name).stdout, "listening")
	})
	in := inspect(t, name)
	if in.State.Network == nil {
		t.Fatalf("%s has no network state", name)
	}
	return in
}

// hostDial connects from the host and returns the server's greeting.
func hostDial(addr string) (string, error) {
	c, err := net.DialTimeout("tcp", addr, 3*time.Second)
	if err != nil {
		return "", err
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(3 * time.Second))
	b, err := io.ReadAll(c)
	return strings.TrimSpace(string(b)), err
}

func leaseCount(t *testing.T) int {
	t.Helper()
	r := mcr(t, "network", "ls")
	if r.code != 0 {
		t.Fatalf("network ls: %+v", r)
	}
	lines := strings.Split(strings.TrimSpace(r.stdout), "\n")
	return len(lines) - 2 // the bridge line and the table header
}

func TestBridgeNetworkGivesEth0(t *testing.T) {
	requireRoot(t)
	out := mustProbe(t, []string{"--net", "bridge", "--hostname", "web"}, "addrs")
	fields := strings.Fields(out)
	if len(fields) != 3 || fields[0] != "eth0" || !strings.HasPrefix(fields[1], "10.213.7.") || !strings.HasSuffix(fields[1], "/24") {
		t.Fatalf("addrs = %q", out)
	}
	ip := strings.TrimSuffix(fields[1], "/24")
	if want := fmt.Sprintf("02:42:%02x:%02x:%02x:%02x", 10, 213, 7, net.ParseIP(ip).To4()[3]); fields[2] != want {
		t.Errorf("MAC %s, want %s (derived from the IP)", fields[2], want)
	}
	// /etc/hosts names the container; resolv.conf has a usable server.
	if got := mustProbe(t, []string{"--net", "bridge", "--hostname", "web"}, "resolve", "web"); !strings.HasPrefix(got, "10.213.7.") {
		t.Errorf("resolve web = %q", got)
	}
	resolv := mustProbe(t, []string{"--net", "bridge"}, "cat", "/etc/resolv.conf")
	if !strings.Contains(resolv, "nameserver ") || strings.Contains(resolv, "nameserver 127.") {
		t.Errorf("resolv.conf = %q", resolv)
	}
	// The default stays "none": loopback only.
	if out := mustProbe(t, nil, "addrs"); out != "" {
		t.Errorf("--net none has addresses: %q", out)
	}
	if n := leaseCount(t); n != 0 {
		t.Errorf("%d leases left after --rm containers exited", n)
	}
}

func TestBridgeContainersReachEachOther(t *testing.T) {
	requireRoot(t)
	srv := startServer(t, "netsrv", 7000)
	if srv.State.Network.Gateway != testGateway {
		t.Errorf("gateway %s", srv.State.Network.Gateway)
	}
	out := mustProbe(t, []string{"--net", "bridge"}, "dial", srv.State.Network.IP+":7000")
	// Container to container is plain bridging: the server sees the
	// client's own address, no NAT.
	if !strings.HasPrefix(out, "hello from netsrv to 10.213.7.") || strings.Contains(out, "to "+testGateway+":") {
		t.Errorf("dial = %q", out)
	}
	// The host reaches the container directly too.
	got, err := hostDial(srv.State.Network.IP + ":7000")
	if err != nil || !strings.HasPrefix(got, "hello from netsrv to "+testGateway+":") {
		t.Errorf("host dial = %q, %v", got, err)
	}
	// exec joins the same network namespace.
	if out := mustExec(t, "netsrv", nil, "addrs"); !strings.Contains(out, srv.State.Network.IP+"/24") {
		t.Errorf("exec addrs = %q", out)
	}
}

func TestPublishedPorts(t *testing.T) {
	requireRoot(t)
	srv := startServer(t, "pubsrv", 7001, "-p", "127.0.0.1:17001:7001", "-p", "17002:7001")
	if r := mcr(t, "ps"); !strings.Contains(r.stdout, "127.0.0.1:17001->7001/tcp, 0.0.0.0:17002->7001/tcp") {
		t.Errorf("ps PORTS missing: %s", r.stdout)
	}
	// From the host over loopback (DNAT in output + route_localnet), and
	// via a host address (the gateway) on the wildcard mapping.
	for _, addr := range []string{"127.0.0.1:17001", "127.0.0.1:17002", testGateway + ":17002"} {
		got, err := hostDial(addr)
		if err != nil || !strings.HasPrefix(got, "hello from pubsrv") {
			t.Errorf("dial %s = %q, %v", addr, got, err)
		}
	}
	// The address-specific mapping only answers on that address.
	if got, err := hostDial(testGateway + ":17001"); err == nil {
		t.Errorf("17001 is bound to 127.0.0.1 but answered on the gateway: %q", got)
	}
	// From another container, through the host's published port.
	if out := mustProbe(t, []string{"--net", "bridge"}, "dial", testGateway+":17002"); !strings.HasPrefix(out, "hello from pubsrv") {
		t.Errorf("container -> published port = %q", out)
	}

	// A second container can't take the same host port.
	r := runProbe(t, []string{"--net", "bridge", "-p", "17002:80"}, "echo", "never")
	if r.code == 0 || !strings.Contains(r.stderr, "host port 17002/tcp is already published by container "+srv.ID[:12]) {
		t.Errorf("conflict: %+v", r)
	}
	// Conflicting mappings within one container are a usage error.
	if r := runProbe(t, []string{"--net", "bridge", "-p", "17003:1", "-p", "127.0.0.1:17003:2"}, "true"); r.code != 125 {
		t.Errorf("self conflict: %+v", r)
	}
	if r := runProbe(t, []string{"-p", "17004:80"}, "true"); r.code != 2 || !strings.Contains(r.stderr, "--net bridge") {
		t.Errorf("-p without bridge: %+v", r)
	}

	// Removing the server frees its ports for the next container.
	mcr(t, "rm", "-f", "pubsrv")
	waitFor(t, "lease released", func() bool { return leaseCount(t) == 0 })
	if _, err := hostDial("127.0.0.1:17002"); err == nil {
		t.Error("port 17002 still forwarded after rm")
	}
	if out := mustProbe(t, []string{"--net", "bridge", "-p", "17002:80"}, "echo", "reused"); out != "reused" {
		t.Errorf("reuse = %q", out)
	}
}

func TestPublishedPortsPickedAtStart(t *testing.T) {
	requireRoot(t)
	lo, hi := ephemeralRange(t)
	// -p IP::CTR and -p CTR: the host port comes from the ephemeral range.
	a := startServer(t, "randsrv", 7004, "-p", "127.0.0.1::7004", "-p", "7104")
	b := startServer(t, "randsrv2", 7004, "-p", "127.0.0.1::7004")
	if len(a.State.Network.Ports) != 2 || len(b.State.Network.Ports) != 1 {
		t.Fatalf("ports: %+v / %+v", a.State.Network.Ports, b.State.Network.Ports)
	}
	pa, pb := a.State.Network.Ports[0], b.State.Network.Ports[0]
	for _, p := range append(a.State.Network.Ports, pb) {
		if p.HostPort < lo || p.HostPort > hi {
			t.Errorf("host port %d outside the ephemeral range %d-%d", p.HostPort, lo, hi)
		}
	}
	if pa.HostIP != "127.0.0.1" || pa.ContainerPort != 7004 || a.State.Network.Ports[1].HostIP != "" {
		t.Errorf("mapping: %+v", a.State.Network.Ports)
	}
	if pa.HostPort == pb.HostPort || pa.HostPort == a.State.Network.Ports[1].HostPort {
		t.Errorf("two mappings got host port %d", pa.HostPort)
	}
	for name, p := range map[string]int{"randsrv": pa.HostPort, "randsrv2": pb.HostPort} {
		got, err := hostDial(fmt.Sprintf("127.0.0.1:%d", p))
		if err != nil || !strings.HasPrefix(got, "hello from "+name) {
			t.Errorf("dial %s on %d = %q, %v", name, p, got, err)
		}
	}

	// mcr port and ps show the picked ports; the config keeps "pick one",
	// so a restart could pick again, as with Docker.
	want := fmt.Sprintf("127.0.0.1:%d", pa.HostPort)
	if r := mcr(t, "port", "randsrv", "7004"); r.code != 0 || strings.TrimSpace(r.stdout) != want {
		t.Errorf("port randsrv 7004 = %+v, want %s", r, want)
	}
	all := mcr(t, "port", "randsrv")
	wantAll := fmt.Sprintf("7004/tcp -> %s\n7104/tcp -> 0.0.0.0:%d\n", want, a.State.Network.Ports[1].HostPort)
	if all.code != 0 || all.stdout != wantAll {
		t.Errorf("port randsrv = %q, want %q", all.stdout, wantAll)
	}
	if r := mcr(t, "port", "randsrv", "7004/udp"); r.code != 125 || !strings.Contains(r.stderr, "no public port 7004/udp") {
		t.Errorf("port 7004/udp: %+v", r)
	}
	if r := mcr(t, "ps"); !strings.Contains(r.stdout, fmt.Sprintf("127.0.0.1:%d->7004/tcp", pa.HostPort)) {
		t.Errorf("ps: %s", r.stdout)
	}
	if r := mcr(t, "network", "ls"); !strings.Contains(r.stdout, fmt.Sprintf("127.0.0.1:%d->7004/tcp", pb.HostPort)) {
		t.Errorf("network ls: %s", r.stdout)
	}
	if in := inspectConfigPorts(t, "randsrv"); in != "0,0" {
		t.Errorf("configured host ports = %s, want 0,0 (picked at start)", in)
	}

	// -P publishes what the image exposes: 7005/tcp and 7006/udp.
	c := startServer(t, "pallsrv", 7005, "-P")
	if n := len(c.State.Network.Ports); n != 2 {
		t.Fatalf("-P published %+v", c.State.Network.Ports)
	}
	tcp := c.State.Network.Ports[0]
	if tcp.ContainerPort != 7005 || tcp.Proto != "tcp" || c.State.Network.Ports[1].Proto != "udp" {
		t.Fatalf("-P order: %+v", c.State.Network.Ports)
	}
	if got, err := hostDial(fmt.Sprintf("127.0.0.1:%d", tcp.HostPort)); err != nil || !strings.HasPrefix(got, "hello from pallsrv") {
		t.Errorf("dial -P port %d = %q, %v", tcp.HostPort, got, err)
	}
	if r := runProbe(t, []string{"-P"}, "true"); r.code != 2 || !strings.Contains(r.stderr, "-P needs --net bridge") {
		t.Errorf("-P without bridge: %+v", r)
	}

	// Once the container is gone, its picked port is no longer forwarded
	// and mcr port refuses a container that isn't running.
	mcr(t, "rm", "-f", "randsrv2")
	waitFor(t, "randsrv2 lease released", func() bool {
		return !strings.Contains(mcr(t, "network", "ls").stdout, fmt.Sprintf(":%d->", pb.HostPort))
	})
	if _, err := hostDial(fmt.Sprintf("127.0.0.1:%d", pb.HostPort)); err == nil {
		t.Error("picked port still forwarded after rm")
	}
	if r := mcr(t, "run", "--name", "stoppedsrv", "--net", "bridge", "-p", "80", probeRef, "/bin/probe", "echo", "done"); r.code != 0 {
		t.Fatalf("run: %+v", r)
	}
	t.Cleanup(func() { mcr(t, "rm", "-f", "stoppedsrv") })
	if r := mcr(t, "port", "stoppedsrv"); r.code != 125 || !strings.Contains(r.stderr, "not running") {
		t.Errorf("port on a stopped container: %+v", r)
	}
}

// ephemeralRange reads the host's ip_local_port_range.
func ephemeralRange(t *testing.T) (lo, hi int) {
	t.Helper()
	b, err := os.ReadFile("/proc/sys/net/ipv4/ip_local_port_range")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := fmt.Sscan(string(b), &lo, &hi); err != nil {
		t.Fatal(err)
	}
	return lo, hi
}

// inspectConfigPorts lists the configured host ports, comma-separated.
func inspectConfigPorts(t *testing.T, name string) string {
	t.Helper()
	r := mcr(t, "inspect", name)
	var in struct {
		Ports []struct {
			HostPort int `json:"hostPort"`
		} `json:"ports"`
	}
	if err := json.Unmarshal([]byte(r.stdout), &in); err != nil {
		t.Fatalf("inspect %s: %v", name, err)
	}
	s := make([]string, len(in.Ports))
	for i, p := range in.Ports {
		s[i] = strconv.Itoa(p.HostPort)
	}
	return strings.Join(s, ",")
}

// outsideWorld builds a network namespace standing in for the internet:
// a veth pair, host end 198.51.100.1/30, far end 198.51.100.2/30, and a
// TCP server there that reports the source address it sees.
func outsideWorld(t *testing.T) string {
	t.Helper()
	type made struct {
		ln  net.Listener
		ns  *os.File
		err error
	}
	ch := make(chan made, 1)
	go func() {
		runtime.LockOSThread()
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			ch <- made{err: err}
			return
		}
		defer func() { _ = self.Close() }()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			ch <- made{err: err}
			return
		}
		ns, err := os.Open("/proc/thread-self/ns/net")
		var ln net.Listener
		if err == nil {
			ln, err = net.Listen("tcp4", ":7100") // the socket stays in this namespace
		}
		if serr := unix.Setns(int(self.Fd()), unix.CLONE_NEWNET); serr != nil {
			ch <- made{err: serr} // the thread stays locked and dies
			return
		}
		runtime.UnlockOSThread()
		ch <- made{ln, ns, err}
	}()
	m := <-ch
	if m.err != nil {
		t.Fatalf("outside namespace: %v", m.err)
	}
	t.Cleanup(func() { _ = m.ln.Close(); _ = m.ns.Close() })

	host, err := netlink.Dial()
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = host.Close() }()
	if err := host.AddVeth("mcrtout0", "out0", nil, int(m.ns.Fd())); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if c, err := netlink.Dial(); err == nil {
			if l, err := c.LinkByName("mcrtout0"); err == nil {
				_ = c.DeleteLink(l.Index)
			}
			_ = c.Close()
		}
	})
	l, err := host.LinkByName("mcrtout0")
	if err != nil {
		t.Fatal(err)
	}
	if err := host.AddAddr(l.Index, &net.IPNet{IP: net.ParseIP("198.51.100.1"), Mask: net.CIDRMask(30, 32)}); err != nil {
		t.Fatal(err)
	}
	if err := host.SetUp(l.Index, 0); err != nil {
		t.Fatal(err)
	}
	far, err := netlink.DialNetns("/proc/self/fd/" + strconv.Itoa(int(m.ns.Fd())))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = far.Close() }()
	out0, err := far.LinkByName("out0")
	if err != nil {
		t.Fatal(err)
	}
	if err := far.AddAddr(out0.Index, &net.IPNet{IP: net.ParseIP("198.51.100.2"), Mask: net.CIDRMask(30, 32)}); err != nil {
		t.Fatal(err)
	}
	if err := far.SetUp(out0.Index, 0); err != nil {
		t.Fatal(err)
	}
	go func() {
		for {
			c, err := m.ln.Accept()
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(c, "outside sees %s\n", c.RemoteAddr())
			_ = c.Close()
		}
	}()
	return "198.51.100.2:7100"
}

func TestBridgeEgressIsMasqueraded(t *testing.T) {
	requireRoot(t)
	addr := outsideWorld(t)
	out := mustProbe(t, []string{"--net", "bridge"}, "dial", addr)
	// Forwarded out of the host and source-NATed to the host's address on
	// that link: the outside never sees 10.213.7.x.
	if !strings.HasPrefix(out, "outside sees 198.51.100.1:") {
		t.Errorf("dial outside = %q", out)
	}
}

func TestBridgeWithUserNamespace(t *testing.T) {
	requireRoot(t)
	srv := startServer(t, "usernssrv", 7002, "--userns", "auto", "-p", "127.0.0.1:17010:7002")
	got, err := hostDial("127.0.0.1:17010")
	if err != nil || !strings.HasPrefix(got, "hello from usernssrv") {
		t.Errorf("dial = %q, %v", got, err)
	}
	if out := mustExec(t, "usernssrv", nil, "addrs"); !strings.Contains(out, srv.State.Network.IP) {
		t.Errorf("exec addrs = %q", out)
	}
	// The generated files belong to the container's root.
	if out := mustExec(t, "usernssrv", nil, "stat", "/etc/hosts"); out != "0 0" {
		t.Errorf("stat /etc/hosts = %q", out)
	}
	if out := mustExec(t, "usernssrv", nil, "write", "/etc/hosts", "127.0.0.1 localhost\n"); out != "written" {
		t.Errorf("write /etc/hosts = %q", out)
	}
}

func TestStaleLeaseIsReclaimed(t *testing.T) {
	requireRoot(t)
	srv := startServer(t, "crashsrv", 7003, "-p", "17020:7003")
	monitor := inspect(t, "crashsrv").State.MonitorPid
	// Kill the monitor and the container without letting either clean up.
	_ = unix.Kill(monitor, unix.SIGKILL)
	_ = unix.Kill(srv.State.Pid, unix.SIGKILL)
	waitFor(t, "container dead", func() bool { return unix.Kill(srv.State.Pid, 0) != nil || isZombie(srv.State.Pid) })
	// The next attach finds the lease's process gone and frees its port.
	if out := mustProbe(t, []string{"--net", "bridge", "-p", "17020:80"}, "echo", "took over"); out != "took over" {
		t.Errorf("run = %q", out)
	}
	if n := leaseCount(t); n != 0 {
		t.Errorf("%d leases left", n)
	}
}

func isZombie(pid int) bool {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return true
	}
	s := string(b)
	i := strings.LastIndexByte(s, ')')
	return i >= 0 && len(s) > i+2 && s[i+2] == 'Z'
}
