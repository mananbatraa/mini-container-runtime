package netlink

import (
	"bytes"
	"errors"
	"net"
	"os"
	"runtime"
	"strconv"
	"testing"

	"golang.org/x/sys/unix"
)

func TestAttrEncodingPadsAndNests(t *testing.T) {
	a := Nested(unix.IFLA_LINKINFO, String(unix.IFLA_INFO_KIND, "veth"))
	// inner: 4 header + "veth\0" = 9, padded to 12; outer: 4 + 12 = 16.
	if got := a.Len(); got != 16 {
		t.Fatalf("Len = %d, want 16", got)
	}
	b := a.encode(nil)
	if len(b) != 16 {
		t.Fatalf("encoded %d bytes, want 16", len(b))
	}
	if l := native.Uint16(b[0:2]); l != 16 {
		t.Errorf("outer length %d", l)
	}
	if typ := native.Uint16(b[2:4]); typ != unix.IFLA_LINKINFO|unix.NLA_F_NESTED {
		t.Errorf("outer type %#x", typ)
	}
	if l := native.Uint16(b[4:6]); l != 9 { // unpadded length in the header
		t.Errorf("inner length %d", l)
	}
	attrs, err := ParseAttrs(b)
	if err != nil || len(attrs) != 1 || attrs[0].Type != unix.IFLA_LINKINFO {
		t.Fatalf("ParseAttrs = %+v, %v", attrs, err)
	}
	inner, err := ParseAttrs(attrs[0].Value)
	if err != nil || len(inner) != 1 || cString(inner[0].Value) != "veth" {
		t.Fatalf("inner = %+v, %v", inner, err)
	}
}

func TestParseAttrsRejectsBadLength(t *testing.T) {
	b := []byte{2, 0, 1, 0} // length 2 < header size
	if _, err := ParseAttrs(b); err == nil {
		t.Fatal("expected an error")
	}
	b = []byte{40, 0, 1, 0, 0, 0, 0, 0} // longer than the buffer
	if _, err := ParseAttrs(b); err == nil {
		t.Fatal("expected an error")
	}
}

func TestMessageHeader(t *testing.T) {
	m := DelLink(7)
	b := m.Encode(42)
	if len(b) != unix.SizeofNlMsghdr+unix.SizeofIfInfomsg {
		t.Fatalf("len %d", len(b))
	}
	if native.Uint32(b[0:4]) != uint32(len(b)) || native.Uint16(b[4:6]) != unix.RTM_DELLINK ||
		native.Uint32(b[8:12]) != 42 {
		t.Fatalf("bad header % x", b[:16])
	}
	info, err := parseIfInfo(b[unix.SizeofNlMsghdr:])
	if err != nil || info.Index != 7 {
		t.Fatalf("ifinfo %+v %v", info, err)
	}
}

func TestNewVethPeerCarriesNamespaceAndMAC(t *testing.T) {
	mac := net.HardwareAddr{0x02, 0x42, 10, 88, 0, 2}
	m := NewVeth("mcrabc", "eth0", mac, 9)
	attrs, err := ParseAttrs(m.Encode(1)[unix.SizeofNlMsghdr+unix.SizeofIfInfomsg:])
	if err != nil {
		t.Fatal(err)
	}
	var data []byte
	for _, a := range attrs {
		if a.Type == unix.IFLA_LINKINFO {
			inner, _ := ParseAttrs(a.Value)
			for _, ia := range inner {
				if ia.Type == unix.IFLA_INFO_DATA {
					peer, _ := ParseAttrs(ia.Value)
					data = peer[0].Value
				}
			}
		}
	}
	if data == nil {
		t.Fatal("no VETH_INFO_PEER")
	}
	link, err := ParseLink(data)
	if err != nil {
		t.Fatal(err)
	}
	if link.Name != "eth0" || !bytes.Equal(link.MAC, mac) {
		t.Fatalf("peer = %+v", link)
	}
	peerAttrs, _ := ParseAttrs(data[unix.SizeofIfInfomsg:])
	found := false
	for _, a := range peerAttrs {
		if a.Type == unix.IFLA_NET_NS_FD && native.Uint32(a.Value) == 9 {
			found = true
		}
	}
	if !found {
		t.Fatal("peer has no IFLA_NET_NS_FD 9")
	}
}

func TestNewAddrBroadcastAndPrefix(t *testing.T) {
	_, n, _ := net.ParseCIDR("10.88.0.0/16")
	n.IP = net.ParseIP("10.88.3.4")
	m, err := NewAddr(5, n)
	if err != nil {
		t.Fatal(err)
	}
	b := m.Encode(1)[unix.SizeofNlMsghdr:]
	if b[0] != unix.AF_INET || b[1] != 16 || native.Uint32(b[4:8]) != 5 {
		t.Fatalf("ifaddrmsg % x", b[:8])
	}
	attrs, _ := ParseAttrs(b[unix.SizeofIfAddrmsg:])
	got := map[uint16]string{}
	for _, a := range attrs {
		got[a.Type] = net.IP(a.Value).String()
	}
	if got[unix.IFA_LOCAL] != "10.88.3.4" || got[unix.IFA_BROADCAST] != "10.88.255.255" {
		t.Fatalf("attrs %v", got)
	}
	if _, err := NewAddr(1, &net.IPNet{IP: net.ParseIP("fd00::1"), Mask: net.CIDRMask(64, 128)}); err == nil {
		t.Fatal("IPv6 accepted")
	}
}

func TestErrorPayload(t *testing.T) {
	ack := make([]byte, 4+unix.SizeofNlMsghdr)
	if err := errorPayload(ack); err != nil {
		t.Fatalf("ack = %v", err)
	}
	e := make([]byte, 4+unix.SizeofNlMsghdr)
	code := -int32(unix.EEXIST)
	native.PutUint32(e[0:4], uint32(code))
	e = String(unix.NLMSGERR_ATTR_MSG, "File exists here").encode(e)
	err := errorPayload(e)
	var ne *Error
	if !errors.As(err, &ne) || !errors.Is(err, unix.EEXIST) || ne.Message != "File exists here" {
		t.Fatalf("err = %v", err)
	}
}

// inNewNetns runs fn on a thread in a fresh network namespace. The thread
// is never unlocked, so it is thrown away afterwards.
func inNewNetns(t *testing.T, fn func(t *testing.T)) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runtime.LockOSThread()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			t.Errorf("unshare: %v", err)
			return
		}
		fn(t)
	}()
	<-done
}

func TestBridgeVethAndRoutesInANewNetns(t *testing.T) {
	inNewNetns(t, func(t *testing.T) {
		c, err := Dial()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		if _, err := c.LinkByName("nope0"); !errors.Is(err, ErrNotFound) {
			t.Errorf("missing link: %v", err)
		}
		mac := net.HardwareAddr{0x02, 0x42, 0, 0, 0, 1}
		if err := c.AddBridge("br-test", mac); err != nil {
			t.Error(err)
			return
		}
		if err := c.AddBridge("br-test", mac); !errors.Is(err, unix.EEXIST) {
			t.Errorf("second create: %v", err)
		}
		br, err := c.LinkByName("br-test")
		if err != nil || br.Kind != "bridge" || !bytes.Equal(br.MAC, mac) {
			t.Errorf("bridge = %+v, %v", br, err)
			return
		}
		gw := &net.IPNet{IP: net.ParseIP("10.99.0.1"), Mask: net.CIDRMask(24, 32)}
		if err := c.AddAddr(br.Index, gw); err != nil {
			t.Error(err)
		}
		if err := c.AddAddr(br.Index, gw); err != nil {
			t.Errorf("re-adding an address: %v", err)
		}
		if err := c.SetUp(br.Index, 0); err != nil {
			t.Error(err)
		}

		peerMAC := net.HardwareAddr{0x02, 0x42, 10, 99, 0, 2}
		if err := c.AddVeth("vtest0", "vtest1", peerMAC, -1); err != nil {
			t.Error(err)
			return
		}
		host, err := c.LinkByName("vtest0")
		if err != nil || host.Kind != "veth" {
			t.Errorf("veth = %+v, %v", host, err)
			return
		}
		if err := c.SetUp(host.Index, br.Index); err != nil {
			t.Error(err)
		}
		host, _ = c.LinkByName("vtest0")
		if host.Master != br.Index || !host.Up() {
			t.Errorf("veth not enslaved/up: %+v", host)
		}
		peer, err := c.LinkByName("vtest1")
		if err != nil || !bytes.Equal(peer.MAC, peerMAC) {
			t.Errorf("peer = %+v, %v", peer, err)
		}
		if err := c.SetUp(peer.Index, 0); err != nil {
			t.Error(err)
		}
		if err := c.AddDefaultRoute(net.ParseIP("10.99.0.1"), br.Index); err != nil {
			t.Error(err)
		}
		if err := c.AddDefaultRoute(net.ParseIP("10.99.0.1"), br.Index); !errors.Is(err, unix.EEXIST) {
			t.Errorf("duplicate route: %v", err)
		}
		if err := c.DeleteLink(peer.Index); err != nil {
			t.Error(err)
		}
		if _, err := c.LinkByName("vtest0"); !errors.Is(err, ErrNotFound) {
			t.Errorf("deleting one end should remove both: %v", err)
		}
	})
}

func TestVethPeerIntoAnotherNamespace(t *testing.T) {
	inNewNetns(t, func(t *testing.T) {
		// A second namespace, held open by fd, as a container's would be.
		self, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = self.Close() }()
		if err := unix.Unshare(unix.CLONE_NEWNET); err != nil {
			t.Error(err)
			return
		}
		other, err := os.Open("/proc/thread-self/ns/net")
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = other.Close() }()
		if err := unix.Setns(int(self.Fd()), unix.CLONE_NEWNET); err != nil {
			t.Error(err)
			return
		}

		c, err := Dial()
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = c.Close() }()
		if err := c.AddVeth("vhost0", "eth0", nil, int(other.Fd())); err != nil {
			t.Error(err)
			return
		}
		if _, err := c.LinkByName("eth0"); !errors.Is(err, ErrNotFound) {
			t.Errorf("peer should not be here: %v", err)
		}
		// /proc/thread-self resolves per thread, so name the open fd.
		inner, err := DialNetns("/proc/self/fd/" + strconv.Itoa(int(other.Fd())))
		if err != nil {
			t.Error(err)
			return
		}
		defer func() { _ = inner.Close() }()
		eth0, err := inner.LinkByName("eth0")
		if err != nil || eth0.Kind != "veth" {
			t.Errorf("eth0 in other ns = %+v, %v", eth0, err)
		}
		addr := &net.IPNet{IP: net.ParseIP("10.98.0.2"), Mask: net.CIDRMask(16, 32)}
		if err := inner.AddAddr(eth0.Index, addr); err != nil {
			t.Error(err)
		}
	})
}
