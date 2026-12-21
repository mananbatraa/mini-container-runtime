package network

import (
	"errors"
	"net"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParsePorts(t *testing.T) {
	tcp := func(ip string, host, ctr uint16) Port {
		return Port{HostIP: ip, HostPort: host, ContainerPort: ctr, Proto: "tcp"}
	}
	good := map[string][]Port{
		"8080:80":             {tcp("", 8080, 80)},
		"53:53/udp":           {{HostPort: 53, ContainerPort: 53, Proto: "udp"}},
		"127.0.0.1:8080:80":   {tcp("127.0.0.1", 8080, 80)},
		"0.0.0.0:9000:90/tcp": {tcp("", 9000, 90)},
		// No host port: picked at start.
		"80":            {tcp("", 0, 80)},
		"53/udp":        {{ContainerPort: 53, Proto: "udp"}},
		"127.0.0.1::80": {tcp("127.0.0.1", 0, 80)},
		"0.0.0.0::80":   {tcp("", 0, 80)},
		// Ranges, mapped in order.
		"8000-8002:80-82":      {tcp("", 8000, 80), tcp("", 8001, 81), tcp("", 8002, 82)},
		"9000-9001":            {tcp("", 0, 9000), tcp("", 0, 9001)},
		"127.0.0.1::7000-7001": {tcp("127.0.0.1", 0, 7000), tcp("127.0.0.1", 0, 7001)},
		"5000-5000:6000-6000":  {tcp("", 5000, 6000)},
	}
	for in, want := range good {
		got, err := ParsePorts(in)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("ParsePorts(%q) = %+v, %v; want %+v", in, got, err, want)
		}
	}
	bad := []string{"", "0", "0:80", "8080:0", "70000:80", "8080:80/sctp", "::1:8080:80", "a:b", "1.2.3:80:80", "1:2:3:4",
		":80",                      // empty host port without an address
		"8000-8001:80",             // host range for one container port
		"8000:80-81",               // and the other way round
		"8000-8002:80-81",          // lengths differ
		"82-80", "8000-:80", "-80", // malformed ranges
		"1.2.3.4:x:80", "65535-65536"}
	for _, in := range bad {
		if p, err := ParsePorts(in); err == nil {
			t.Errorf("ParsePorts(%q) = %+v, want an error", in, p)
		}
	}
	// The whole port space as one range doesn't overflow the loop.
	if all, err := ParsePorts("1-65535"); err != nil || len(all) != 65535 || all[65534].ContainerPort != 65535 {
		t.Errorf("1-65535: %d ports, %v", len(all), err)
	}
}

func TestPortStrings(t *testing.T) {
	cases := map[Port]string{
		{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}:                      "0.0.0.0:8080->80/tcp",
		{HostIP: "127.0.0.1", HostPort: 5353, ContainerPort: 53, Proto: "udp"}: "127.0.0.1:5353->53/udp",
		{ContainerPort: 80, Proto: "tcp"}:                                      "80/tcp",
		{HostIP: "127.0.0.1", ContainerPort: 80, Proto: "tcp"}:                 "127.0.0.1::80/tcp",
	}
	for p, want := range cases {
		if got := p.String(); got != want {
			t.Errorf("%+v.String() = %q, want %q", p, got, want)
		}
	}
}

func TestExposedPorts(t *testing.T) {
	got, err := ExposedPorts(map[string]struct{}{
		"8080/tcp": {}, "53/udp": {}, "80": {}, "7000-7001/TCP": {}, "9/sctp": {},
	})
	want := []Port{
		{ContainerPort: 80, Proto: "tcp"}, {ContainerPort: 7000, Proto: "tcp"}, {ContainerPort: 7001, Proto: "tcp"},
		{ContainerPort: 8080, Proto: "tcp"}, {ContainerPort: 53, Proto: "udp"},
	}
	if err != nil || !reflect.DeepEqual(got, want) {
		t.Fatalf("ExposedPorts = %+v, %v; want %+v", got, err, want)
	}
	if got, err := ExposedPorts(nil); err != nil || len(got) != 0 {
		t.Errorf("no exposed ports: %+v, %v", got, err)
	}
	if _, err := ExposedPorts(map[string]struct{}{"http/tcp": {}}); err == nil {
		t.Error("a malformed key was accepted")
	}
}

func TestPortConflicts(t *testing.T) {
	any8080 := Port{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}
	lo8080 := Port{HostIP: "127.0.0.1", HostPort: 8080, ContainerPort: 81, Proto: "tcp"}
	other8080 := Port{HostIP: "10.0.0.5", HostPort: 8080, ContainerPort: 82, Proto: "tcp"}
	udp8080 := Port{HostPort: 8080, ContainerPort: 80, Proto: "udp"}
	cases := []struct {
		a, b Port
		want bool
	}{
		{any8080, any8080, true},
		{any8080, lo8080, true}, // every address includes loopback
		{lo8080, other8080, false},
		{any8080, udp8080, false},
		{lo8080, lo8080, true},
		// A port still to be picked claims nothing yet.
		{Port{ContainerPort: 80, Proto: "tcp"}, Port{ContainerPort: 80, Proto: "tcp"}, false},
		{Port{ContainerPort: 80, Proto: "tcp"}, any8080, false},
	}
	for _, c := range cases {
		if got := c.a.Conflicts(c.b); got != c.want {
			t.Errorf("%s vs %s = %v", c.a, c.b, got)
		}
		if got := c.b.Conflicts(c.a); got != c.want {
			t.Errorf("not symmetric: %s vs %s", c.b, c.a)
		}
	}
	if err := CheckPorts([]Port{any8080, lo8080}); err == nil {
		t.Error("CheckPorts accepted a conflict")
	}
	if err := CheckPorts([]Port{lo8080, other8080, udp8080}); err != nil {
		t.Errorf("CheckPorts: %v", err)
	}
	if got := FormatPorts([]Port{any8080, lo8080}); got != "0.0.0.0:8080->80/tcp, 127.0.0.1:8080->81/tcp" {
		t.Errorf("FormatPorts = %q", got)
	}
}

func TestConfig(t *testing.T) {
	c, err := ConfigFromEnv(func(string) string { return "" })
	if err != nil {
		t.Fatal(err)
	}
	if c.Bridge != "mcr0" || c.Subnet.String() != "10.88.0.0/16" || c.Gateway.String() != "10.88.0.1" || c.Table() != "mcr_mcr0" {
		t.Fatalf("defaults = %+v", c)
	}
	if c.GatewayNet().String() != "10.88.0.1/16" {
		t.Errorf("gateway net %s", c.GatewayNet())
	}
	for _, bad := range []struct{ bridge, subnet, dir string }{
		{"0bad", "10.88.0.0/16", "/run"},
		{"waytoolongbridge0", "10.88.0.0/16", "/run"},
		{"br-x", "10.88.0.0/16", "/run"}, // nft identifiers: no dashes
		{"mcr0", "10.88.0.1/16", "/run"},
		{"mcr0", "fd00::/64", "/run"},
		{"mcr0", "10.88.0.0/30", "/run"},
		{"mcr0", "10.0.0.0/7", "/run"},
		{"mcr0", "10.88.0.0/16", "run"},
	} {
		if _, err := NewConfig(bad.bridge, bad.subnet, bad.dir); err == nil {
			t.Errorf("NewConfig(%+v) accepted", bad)
		}
	}
}

func TestMACAndVethNames(t *testing.T) {
	if got := MACFor(net.ParseIP("10.88.1.2")).String(); got != "02:42:0a:58:01:02" {
		t.Errorf("MACFor = %s", got)
	}
	c, _ := NewConfig("mcr0", "10.88.0.0/16", "/run/mcr")
	if got := c.bridgeMAC().String(); got != "02:43:0a:58:00:01" {
		t.Errorf("bridge MAC = %s", got)
	}
	name := HostVeth(strings.Repeat("ab", 32))
	if name != "mcrabababababab" || len(name) > 15 {
		t.Errorf("HostVeth = %q", name)
	}
}

func TestAllocateGoesRound(t *testing.T) {
	c, _ := NewConfig("mcr0", "10.88.0.0/29", "/run/mcr") // hosts .1-.6, .1 is the gateway
	var leases []Lease
	var last net.IP
	for _, want := range []string{"10.88.0.2", "10.88.0.3", "10.88.0.4", "10.88.0.5", "10.88.0.6"} {
		ip, err := Allocate(c, leases, last)
		if err != nil || ip.String() != want {
			t.Fatalf("Allocate = %v, %v; want %s", ip, err, want)
		}
		leases = append(leases, Lease{IP: ip.String()})
		last = ip
	}
	if _, err := Allocate(c, leases, last); err == nil {
		t.Fatal("allocated past the broadcast address")
	}
	// Freeing .3 and then .5: the next allocation wraps past the network
	// address and the gateway to .3, then .5 (not the just-freed one
	// first).
	leases = []Lease{{IP: "10.88.0.2"}, {IP: "10.88.0.4"}, {IP: "10.88.0.6"}}
	ip, _ := Allocate(c, leases, last)
	if ip.String() != "10.88.0.3" {
		t.Fatalf("after wrap: %v", ip)
	}
	leases = append(leases, Lease{IP: ip.String()})
	if ip, _ := Allocate(c, leases, ip); ip.String() != "10.88.0.5" {
		t.Fatalf("next: %v", ip)
	}
	// A just-released address is not handed out again while others are
	// free.
	if ip, _ := Allocate(c, nil, net.ParseIP("10.88.0.2")); ip.String() != "10.88.0.3" {
		t.Errorf("after releasing .2: %v", ip)
	}
	// A last address outside the subnet (the subnet was changed) starts
	// from the bottom.
	if ip, _ := Allocate(c, nil, net.ParseIP("192.168.0.9")); ip.String() != "10.88.0.2" {
		t.Errorf("foreign last: %v", ip)
	}
}

func TestLastAddressPersists(t *testing.T) {
	c, _ := NewConfig("mcrt9", "10.88.0.0/24", t.TempDir())
	if readLast(c) != nil {
		t.Fatal("last address before any allocation")
	}
	if err := writeLast(c, net.ParseIP("10.88.0.7")); err != nil {
		t.Fatal(err)
	}
	if got := readLast(c); got.String() != "10.88.0.7" {
		t.Errorf("readLast = %v", got)
	}
	if leases, err := readLeases(c); err != nil || len(leases) != 0 {
		t.Errorf("last-ip file read as a lease: %v %v", leases, err)
	}
}

func TestRuleset(t *testing.T) {
	c, _ := NewConfig("mcr0", "10.88.0.0/16", "/run/mcr")
	r := Ruleset(c)
	for _, want := range []string{
		"add table ip mcr_mcr0\n",
		"flush chain ip mcr_mcr0 prerouting\n",
		"add rule ip mcr_mcr0 output fib daddr type local dnat ip to meta l4proto . th dport map @published\n",
		"add rule ip mcr_mcr0 postrouting ip saddr 10.88.0.0/16 oifname != \"mcr0\" masquerade\n",
		"add rule ip mcr_mcr0 postrouting ip saddr 127.0.0.0/8 oifname \"mcr0\" masquerade\n",
		"add rule ip mcr_mcr0 postrouting ip saddr 10.88.0.0/16 oifname \"mcr0\" ct status dnat masquerade\n",
	} {
		if !strings.Contains(r, want) {
			t.Errorf("ruleset lacks %q:\n%s", want, r)
		}
	}
	// Address-specific mappings are looked up before the wildcard ones.
	if strings.Index(r, "@published_addr") > strings.Index(r, "@published\n") {
		t.Error("published_addr rule must come first")
	}
	ports := []Port{
		{HostPort: 8080, ContainerPort: 80, Proto: "tcp"},
		{HostIP: "127.0.0.1", HostPort: 5353, ContainerPort: 53, Proto: "udp"},
	}
	want := "create element ip mcr_mcr0 published { tcp . 8080 : 10.88.0.2 . 80 }\n" +
		"create element ip mcr_mcr0 published_addr { 127.0.0.1 . udp . 5353 : 10.88.0.2 . 53 }\n"
	if got := PublishScript(c, ports, "10.88.0.2"); got != want {
		t.Errorf("PublishScript =\n%s\nwant\n%s", got, want)
	}
	if got := UnpublishScript(c, ports[1]); got != "delete element ip mcr_mcr0 published_addr { 127.0.0.1 . udp . 5353 }\n" {
		t.Errorf("UnpublishScript = %q", got)
	}
}

func TestResolvConf(t *testing.T) {
	host := `# managed by systemd-resolved
nameserver 127.0.0.53
nameserver 1.1.1.1
nameserver fe80::1%eth0
search corp.example
options edns0 trust-ad
sortlist 10.0.0.0
`
	got := string(ResolvConf([]byte(host)))
	want := "nameserver 1.1.1.1\nsearch corp.example\noptions edns0 trust-ad\n"
	if got != want {
		t.Errorf("ResolvConf =\n%s\nwant\n%s", got, want)
	}
	if got := string(ResolvConf([]byte("nameserver 127.0.0.53\n"))); got != "nameserver 8.8.8.8\nnameserver 8.8.4.4\n" {
		t.Errorf("loopback only = %q", got)
	}
}

func TestHostResolvConfPrefersUpstreamOverStub(t *testing.T) {
	files := map[string]string{
		"/etc/resolv.conf":                 "nameserver 127.0.0.53\nsearch lan\n",
		"/run/systemd/resolve/resolv.conf": "nameserver 192.168.1.1\nsearch lan\n",
	}
	read := func(p string) ([]byte, error) {
		if s, ok := files[p]; ok {
			return []byte(s), nil
		}
		return nil, os.ErrNotExist
	}
	if got := string(HostResolvConf(read)); !strings.Contains(got, "192.168.1.1") {
		t.Errorf("got %q", got)
	}
	files["/etc/resolv.conf"] = "nameserver 10.0.0.2\n"
	if got := string(HostResolvConf(read)); got != "nameserver 10.0.0.2\n" {
		t.Errorf("got %q", got)
	}
}

func TestHosts(t *testing.T) {
	got := string(Hosts(net.ParseIP("10.88.0.2"), "web"))
	if !strings.HasPrefix(got, "127.0.0.1\tlocalhost\n") || !strings.HasSuffix(got, "10.88.0.2\tweb\n") {
		t.Errorf("Hosts = %q", got)
	}
}

// fakeManager has no kernel side: leases only.
func fakeManager(t *testing.T, alive map[int]bool) (*Manager, *[]string) {
	t.Helper()
	c, err := NewConfig("mcrt0", "10.77.0.0/24", t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	var scripts []string
	m := &Manager{
		Config: c,
		Nft:    func(s string) error { scripts = append(scripts, s); return nil },
		Alive:  func(pid int, _ uint64) bool { return alive[pid] },
	}
	return m, &scripts
}

func TestReclaimReleasesDeadLeases(t *testing.T) {
	m, scripts := fakeManager(t, map[int]bool{100: true})
	live := Lease{IP: "10.77.0.2", ContainerID: "live", Pid: 100, HostVeth: "mcrlive"}
	dead := Lease{IP: "10.77.0.3", ContainerID: "dead", Pid: 200, HostVeth: "mcrdead",
		Ports: []Port{{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}}}
	for _, l := range []Lease{live, dead} {
		if err := writeLease(m.Config, l); err != nil {
			t.Fatal(err)
		}
	}
	got, err := m.Leases()
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 1 || got[0].ContainerID != "live" {
		t.Fatalf("live leases = %+v", got)
	}
	if _, err := os.Stat(filepath.Join(m.Config.leaseDir(), "10.77.0.3")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("dead lease file still there: %v", err)
	}
	if len(*scripts) != 1 || !strings.Contains((*scripts)[0], "delete element ip mcr_mcrt0 published { tcp . 8080 }") {
		t.Errorf("dead lease's port not unpublished: %q", *scripts)
	}
	// Its address is free again; the live one's is not.
	ip, err := Allocate(m.Config, got, nil)
	if err != nil || ip.String() != "10.77.0.3" {
		t.Errorf("Allocate = %v, %v", ip, err)
	}
	// A published port held by a live lease conflicts.
	live.Ports = []Port{{HostIP: "127.0.0.1", HostPort: 9000, ContainerPort: 90, Proto: "tcp"}}
	if err := portConflict([]Lease{live}, []Port{{HostPort: 9000, ContainerPort: 1, Proto: "tcp"}}); err == nil ||
		!strings.Contains(err.Error(), "already published by container live") {
		t.Errorf("portConflict = %v", err)
	}
}

func TestDetachOnlyTouchesItsContainer(t *testing.T) {
	m, _ := fakeManager(t, map[int]bool{1: true, 2: true})
	if err := m.Detach("nothing-yet"); err != nil { // no lease dir at all
		t.Fatal(err)
	}
	for i, id := range []string{"a", "b"} {
		if err := writeLease(m.Config, Lease{IP: nthHost(m.Config.Subnet, uint32(2+i)).String(), ContainerID: id, Pid: i + 1}); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Detach("a"); err != nil {
		t.Fatal(err)
	}
	if err := m.Detach("a"); err != nil {
		t.Fatalf("second detach: %v", err)
	}
	got, err := readLeases(m.Config)
	if err != nil || len(got) != 1 || got[0].ContainerID != "b" {
		t.Fatalf("leases = %+v, %v", got, err)
	}
}
