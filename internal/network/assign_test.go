package network

import (
	"errors"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
)

func TestEphemeralRange(t *testing.T) {
	read := func(content string, err error) func(string) ([]byte, error) {
		return func(path string) ([]byte, error) {
			if path != "/proc/sys/net/ipv4/ip_local_port_range" {
				t.Errorf("read %s", path)
			}
			return []byte(content), err
		}
	}
	cases := []struct {
		content string
		err     error
		lo, hi  uint16
	}{
		{"32768\t60999\n", nil, 32768, 60999},
		{"40000 40010", nil, 40000, 40010},
		{"", os.ErrNotExist, defaultEphemeralLo, defaultEphemeralHi},
		{"1", nil, defaultEphemeralLo, defaultEphemeralHi},
		{"50000 40000", nil, defaultEphemeralLo, defaultEphemeralHi},
		{"0 10", nil, defaultEphemeralLo, defaultEphemeralHi},
		{"x 10", nil, defaultEphemeralLo, defaultEphemeralHi},
		{"1 70000", nil, defaultEphemeralLo, defaultEphemeralHi},
	}
	for _, c := range cases {
		if lo, hi := EphemeralRange(read(c.content, c.err)); lo != c.lo || hi != c.hi {
			t.Errorf("%q: %d-%d, want %d-%d", c.content, lo, hi, c.lo, c.hi)
		}
	}
	// The real sysctl, where there is one, parses.
	if _, err := os.Stat("/proc/sys/net/ipv4/ip_local_port_range"); err == nil {
		if lo, hi := EphemeralRange(os.ReadFile); lo == 0 || hi < lo {
			t.Errorf("host range %d-%d", lo, hi)
		}
	}
}

func TestAssignPicksFreePorts(t *testing.T) {
	always := func(Port) bool { return true }
	open := func(ctr uint16) Port { return Port{ContainerPort: ctr, Proto: "tcp"} }

	// Fixed ports stay; open ones get the next unclaimed port from start,
	// skipping held ones, the request's own fixed ones and each other.
	held := []Port{{HostPort: 40001, ContainerPort: 1, Proto: "tcp"}}
	req := []Port{open(80), {HostPort: 40002, ContainerPort: 81, Proto: "tcp"}, open(82)}
	got, err := Assign(req, held, 40000, 40010, 1, always)
	if err != nil {
		t.Fatal(err)
	}
	if got[0].HostPort != 40003 || got[1].HostPort != 40002 || got[2].HostPort != 40004 {
		t.Fatalf("assigned %v", got)
	}
	if req[0].HostPort != 0 {
		t.Error("Assign changed its input")
	}

	// The scan wraps around the end of the range.
	if got, _ := Assign([]Port{open(80)}, nil, 40000, 40002, 2, always); got[0].HostPort != 40002 {
		t.Errorf("start at the end: %v", got)
	}
	if got, _ := Assign([]Port{open(80)}, []Port{{HostPort: 40002, Proto: "tcp"}}, 40000, 40002, 2, always); got[0].HostPort != 40000 {
		t.Errorf("wrap: %v", got)
	}

	// A held port on another protocol or on another single address doesn't
	// block; one on every address does.
	udpHeld := []Port{{HostPort: 40000, Proto: "udp"}}
	if got, _ := Assign([]Port{open(80)}, udpHeld, 40000, 40001, 0, always); got[0].HostPort != 40000 {
		t.Errorf("udp held, tcp wanted: %v", got)
	}
	lo := Port{HostIP: "127.0.0.1", ContainerPort: 80, Proto: "tcp"}
	if got, _ := Assign([]Port{lo}, []Port{{HostIP: "10.0.0.1", HostPort: 40000, Proto: "tcp"}}, 40000, 40001, 0, always); got[0].HostPort != 40000 {
		t.Errorf("other address held: %v", got)
	}
	if got, _ := Assign([]Port{lo}, []Port{{HostPort: 40000, Proto: "tcp"}}, 40000, 40001, 0, always); got[0].HostPort != 40001 {
		t.Errorf("every address held: %v", got)
	}

	// Ports the host already uses are skipped.
	busy := func(p Port) bool { return p.HostPort != 40000 }
	if got, _ := Assign([]Port{open(80)}, nil, 40000, 40001, 0, busy); got[0].HostPort != 40001 {
		t.Errorf("busy host port: %v", got)
	}

	// An exhausted range is an error naming the mapping and the range.
	_, err = Assign([]Port{open(80), open(81)}, nil, 40000, 40000, 0, always)
	if err == nil || !strings.Contains(err.Error(), "81/tcp") || !strings.Contains(err.Error(), "40000-40000") {
		t.Errorf("exhausted: %v", err)
	}
	// A one-port range at the very top of the port space.
	if got, err := Assign([]Port{open(80)}, nil, 65535, 65535, 7, always); err != nil || got[0].HostPort != 65535 {
		t.Errorf("top of range: %v, %v", got, err)
	}
}

func TestHostPortFree(t *testing.T) {
	l, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Skipf("no loopback: %v", err)
	}
	defer func() { _ = l.Close() }()
	port := uint16(l.Addr().(*net.TCPAddr).Port)
	if HostPortFree(Port{HostIP: "127.0.0.1", HostPort: port, Proto: "tcp"}) {
		t.Error("a listening port reads as free")
	}
	if HostPortFree(Port{HostPort: port, Proto: "tcp"}) {
		t.Error("0.0.0.0 reads as free while 127.0.0.1 holds the port")
	}
	u, err := net.ListenPacket("udp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	uport := uint16(u.LocalAddr().(*net.UDPAddr).Port)
	if HostPortFree(Port{HostIP: "127.0.0.1", HostPort: uport, Proto: "udp"}) {
		t.Error("a bound udp port reads as free")
	}
	_ = u.Close()
	if !HostPortFree(Port{HostIP: "127.0.0.1", HostPort: uport, Proto: "udp"}) {
		t.Error("a released udp port reads as busy")
	}
	// HostPortFree leaves nothing bound behind.
	_ = l.Close()
	addr := net.JoinHostPort("127.0.0.1", strconv.Itoa(int(port)))
	if !HostPortFree(Port{HostIP: "127.0.0.1", HostPort: port, Proto: "tcp"}) {
		t.Fatalf("%s busy after close", addr)
	}
	l2, err := net.Listen("tcp4", addr)
	if err != nil {
		t.Fatalf("port still held after the check: %v", err)
	}
	_ = l2.Close()
}

func TestManagerAssignsAroundLeases(t *testing.T) {
	m, _ := fakeManager(t, nil)
	m.PortRange = func() (uint16, uint16) { return 41000, 41003 }
	m.PortFree = func(p Port) bool { return p.HostPort != 41001 } // host service
	var asked int
	m.Intn = func(n int) int { asked = n; return 0 }
	leases := []Lease{{ContainerID: "other", Ports: []Port{{HostPort: 41000, ContainerPort: 80, Proto: "tcp"}}}}

	fixed := []Port{{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}}
	got, err := m.assignHostPorts(leases, fixed)
	if err != nil || &got[0] != &fixed[0] || asked != 0 {
		t.Fatalf("fixed ports only: %v, %v (range consulted: %v)", got, err, asked != 0)
	}
	got, err = m.assignHostPorts(leases, []Port{{ContainerPort: 80, Proto: "tcp"}, {ContainerPort: 81, Proto: "tcp"}})
	if err != nil || got[0].HostPort != 41002 || got[1].HostPort != 41003 {
		t.Fatalf("assigned %v, %v", got, err)
	}
	if asked != 4 {
		t.Errorf("start drawn from %d ports, want the range's 4", asked)
	}
	_, err = m.assignHostPorts(leases, []Port{{ContainerPort: 1, Proto: "tcp"}, {ContainerPort: 2, Proto: "tcp"}, {ContainerPort: 3, Proto: "tcp"}})
	if err == nil || !strings.Contains(err.Error(), "no free host port") {
		t.Errorf("exhausted: %v", err)
	}

	// A bare Manager (no hooks) falls back to the real ones.
	bare := &Manager{}
	got, err = bare.assignHostPorts(nil, []Port{{HostIP: "127.0.0.1", ContainerPort: 80, Proto: "tcp"}})
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			t.Skip(err)
		}
		t.Fatal(err)
	}
	if lo, hi := EphemeralRange(os.ReadFile); got[0].HostPort < lo || got[0].HostPort > hi {
		t.Errorf("picked %d outside %d-%d", got[0].HostPort, lo, hi)
	}
}
