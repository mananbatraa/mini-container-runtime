// Package netlink is a small rtnetlink client written against the kernel
// ABI: just enough to build a container network (create a bridge and a
// veth pair, move one end into another network namespace, assign
// addresses, bring links up and add a default route). Message encoding is
// pure and unit-tested; Conn does the socket I/O.
package netlink

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net"

	"golang.org/x/sys/unix"
)

var native = binary.NativeEndian

// align rounds n up to the netlink 4-byte alignment.
func align(n int) int { return (n + unix.NLA_ALIGNTO - 1) &^ (unix.NLA_ALIGNTO - 1) }

// Attr is one netlink attribute (type, length, value). Nested attributes
// carry their children instead of a value.
type Attr struct {
	Type     uint16
	Value    []byte
	Children []Attr
}

// Nested builds an attribute holding other attributes.
func Nested(typ uint16, children ...Attr) Attr {
	return Attr{Type: typ | unix.NLA_F_NESTED, Children: children}
}

// String builds a NUL-terminated string attribute.
func String(typ uint16, s string) Attr {
	return Attr{Type: typ, Value: append([]byte(s), 0)}
}

// Uint32 builds a native-endian u32 attribute.
func Uint32(typ uint16, v uint32) Attr {
	b := make([]byte, 4)
	native.PutUint32(b, v)
	return Attr{Type: typ, Value: b}
}

// Bytes builds an attribute with a raw value (addresses).
func Bytes(typ uint16, b []byte) Attr { return Attr{Type: typ, Value: b} }

// Len is the attribute's encoded length including padding.
func (a Attr) Len() int { return align(unix.SizeofRtAttr + a.payloadLen()) }

func (a Attr) payloadLen() int {
	if a.Children == nil {
		return len(a.Value)
	}
	n := 0
	for _, c := range a.Children {
		n += c.Len()
	}
	return n
}

// encode appends the attribute to b.
func (a Attr) encode(b []byte) []byte {
	hdr := make([]byte, unix.SizeofRtAttr)
	native.PutUint16(hdr[0:2], uint16(unix.SizeofRtAttr+a.payloadLen()))
	native.PutUint16(hdr[2:4], a.Type)
	b = append(b, hdr...)
	if a.Children == nil {
		b = append(b, a.Value...)
	} else {
		for _, c := range a.Children {
			b = c.encode(b)
		}
	}
	for len(b)%unix.NLA_ALIGNTO != 0 {
		b = append(b, 0)
	}
	return b
}

// ParseAttrs splits a buffer of attributes. Nested ones are left as values
// for the caller to parse again.
func ParseAttrs(b []byte) ([]Attr, error) {
	var out []Attr
	for len(b) >= unix.SizeofRtAttr {
		l := int(native.Uint16(b[0:2]))
		t := native.Uint16(b[2:4])
		if l < unix.SizeofRtAttr || l > len(b) {
			return nil, fmt.Errorf("netlink: bad attribute length %d", l)
		}
		out = append(out, Attr{Type: t &^ (unix.NLA_F_NESTED | unix.NLA_F_NET_BYTEORDER), Value: b[unix.SizeofRtAttr:l]})
		if align(l) >= len(b) {
			break
		}
		b = b[align(l):]
	}
	return out, nil
}

// Message is a request: a fixed header struct (ifinfomsg, ifaddrmsg,
// rtmsg) followed by attributes.
type Message struct {
	Type   uint16
	Flags  uint16
	Header []byte
	Attrs  []Attr
}

// Encode renders the message with the given sequence number.
func (m Message) Encode(seq uint32) []byte {
	b := make([]byte, unix.SizeofNlMsghdr, 256)
	b = append(b, m.Header...)
	for len(b)%unix.NLMSG_ALIGNTO != 0 {
		b = append(b, 0)
	}
	for _, a := range m.Attrs {
		b = a.encode(b)
	}
	native.PutUint32(b[0:4], uint32(len(b)))
	native.PutUint16(b[4:6], m.Type)
	native.PutUint16(b[6:8], m.Flags)
	native.PutUint32(b[8:12], seq)
	native.PutUint32(b[12:16], 0) // port id: the kernel fills it in
	return b
}

// IfInfo is struct ifinfomsg.
type IfInfo struct {
	Family uint8
	Type   uint16
	Index  int32
	Flags  uint32
	Change uint32
}

// Bytes encodes the struct.
func (i IfInfo) Bytes() []byte {
	b := make([]byte, unix.SizeofIfInfomsg)
	b[0] = i.Family
	native.PutUint16(b[2:4], i.Type)
	native.PutUint32(b[4:8], uint32(i.Index))
	native.PutUint32(b[8:12], i.Flags)
	native.PutUint32(b[12:16], i.Change)
	return b
}

func parseIfInfo(b []byte) (IfInfo, error) {
	if len(b) < unix.SizeofIfInfomsg {
		return IfInfo{}, errors.New("netlink: short ifinfomsg")
	}
	return IfInfo{
		Family: b[0], Type: native.Uint16(b[2:4]), Index: int32(native.Uint32(b[4:8])),
		Flags: native.Uint32(b[8:12]), Change: native.Uint32(b[12:16]),
	}, nil
}

// ifAddr encodes struct ifaddrmsg.
func ifAddr(family uint8, prefixLen int, index int) []byte {
	b := make([]byte, unix.SizeofIfAddrmsg)
	b[0] = family
	b[1] = uint8(prefixLen)
	native.PutUint32(b[4:8], uint32(index))
	return b
}

// rtMsg encodes struct rtmsg for a unicast route in the main table.
func rtMsg(family uint8, dstLen int) []byte {
	b := make([]byte, unix.SizeofRtMsg)
	b[0] = family
	b[1] = uint8(dstLen)
	b[4] = unix.RT_TABLE_MAIN
	b[5] = unix.RTPROT_BOOT
	b[6] = unix.RT_SCOPE_UNIVERSE
	b[7] = unix.RTN_UNICAST
	return b
}

// NewBridge is RTM_NEWLINK creating a bridge with a fixed MAC (so the
// bridge's address doesn't change as ports come and go).
func NewBridge(name string, mac net.HardwareAddr) Message {
	attrs := []Attr{
		String(unix.IFLA_IFNAME, name),
		Nested(unix.IFLA_LINKINFO, String(unix.IFLA_INFO_KIND, "bridge")),
	}
	if mac != nil {
		attrs = append(attrs, Bytes(unix.IFLA_ADDRESS, mac))
	}
	return Message{
		Type: unix.RTM_NEWLINK, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK | unix.NLM_F_CREATE | unix.NLM_F_EXCL,
		Header: IfInfo{Family: unix.AF_UNSPEC}.Bytes(), Attrs: attrs,
	}
}

// vethInfoPeer is VETH_INFO_PEER from linux/veth.h (not in x/sys/unix).
const vethInfoPeer = 1

// NewVeth is RTM_NEWLINK creating a veth pair. The peer gets peerMAC and
// is created directly in the network namespace open at peerNetnsFD (or
// in ours when it is negative).
func NewVeth(name, peer string, peerMAC net.HardwareAddr, peerNetnsFD int) Message {
	peerAttrs := []Attr{String(unix.IFLA_IFNAME, peer)}
	if peerMAC != nil {
		peerAttrs = append(peerAttrs, Bytes(unix.IFLA_ADDRESS, peerMAC))
	}
	if peerNetnsFD >= 0 {
		peerAttrs = append(peerAttrs, Uint32(unix.IFLA_NET_NS_FD, uint32(peerNetnsFD)))
	}
	// VETH_INFO_PEER's value is a struct ifinfomsg followed by the peer's
	// attributes.
	peerValue := IfInfo{Family: unix.AF_UNSPEC}.Bytes()
	for _, a := range peerAttrs {
		peerValue = a.encode(peerValue)
	}
	return Message{
		Type: unix.RTM_NEWLINK, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK | unix.NLM_F_CREATE | unix.NLM_F_EXCL,
		Header: IfInfo{Family: unix.AF_UNSPEC}.Bytes(),
		Attrs: []Attr{
			String(unix.IFLA_IFNAME, name),
			Nested(unix.IFLA_LINKINFO,
				String(unix.IFLA_INFO_KIND, "veth"),
				Nested(unix.IFLA_INFO_DATA, Bytes(vethInfoPeer, peerValue)),
			),
		},
	}
}

// SetLink is RTM_NEWLINK changing an existing link: up (when up), and its
// master bridge (when master > 0).
func SetLink(index int, up bool, master int) Message {
	info := IfInfo{Family: unix.AF_UNSPEC, Index: int32(index)}
	if up {
		info.Flags, info.Change = unix.IFF_UP, unix.IFF_UP
	}
	var attrs []Attr
	if master > 0 {
		attrs = append(attrs, Uint32(unix.IFLA_MASTER, uint32(master)))
	}
	return Message{Type: unix.RTM_NEWLINK, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK, Header: info.Bytes(), Attrs: attrs}
}

// DelLink is RTM_DELLINK.
func DelLink(index int) Message {
	return Message{
		Type: unix.RTM_DELLINK, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK,
		Header: IfInfo{Family: unix.AF_UNSPEC, Index: int32(index)}.Bytes(),
	}
}

// GetLink is RTM_GETLINK for one link by name.
func GetLink(name string) Message {
	return Message{
		Type: unix.RTM_GETLINK, Flags: unix.NLM_F_REQUEST,
		Header: IfInfo{Family: unix.AF_UNSPEC}.Bytes(),
		Attrs:  []Attr{String(unix.IFLA_IFNAME, name)},
	}
}

// NewAddr is RTM_NEWADDR assigning an IPv4 address with its prefix.
func NewAddr(index int, addr *net.IPNet) (Message, error) {
	ip4 := addr.IP.To4()
	if ip4 == nil {
		return Message{}, fmt.Errorf("netlink: %s is not IPv4", addr.IP)
	}
	ones, _ := addr.Mask.Size()
	attrs := []Attr{Bytes(unix.IFA_LOCAL, ip4), Bytes(unix.IFA_ADDRESS, ip4)}
	if bcast := broadcast(addr); bcast != nil {
		attrs = append(attrs, Bytes(unix.IFA_BROADCAST, bcast))
	}
	return Message{
		Type: unix.RTM_NEWADDR, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK | unix.NLM_F_CREATE | unix.NLM_F_EXCL,
		Header: ifAddr(unix.AF_INET, ones, index), Attrs: attrs,
	}, nil
}

func broadcast(n *net.IPNet) net.IP {
	ip4, mask := n.IP.To4(), n.Mask
	if ip4 == nil || len(mask) != 4 {
		return nil
	}
	out := make(net.IP, 4)
	for i := range out {
		out[i] = ip4[i] | ^mask[i]
	}
	return out
}

// NewDefaultRoute is RTM_NEWROUTE for 0.0.0.0/0 via gw out of index.
func NewDefaultRoute(gw net.IP, index int) (Message, error) {
	gw4 := gw.To4()
	if gw4 == nil {
		return Message{}, fmt.Errorf("netlink: gateway %s is not IPv4", gw)
	}
	return Message{
		Type: unix.RTM_NEWROUTE, Flags: unix.NLM_F_REQUEST | unix.NLM_F_ACK | unix.NLM_F_CREATE | unix.NLM_F_EXCL,
		Header: rtMsg(unix.AF_INET, 0),
		Attrs:  []Attr{Bytes(unix.RTA_GATEWAY, gw4), Uint32(unix.RTA_OIF, uint32(index))},
	}, nil
}

// Link is what GetLink returns.
type Link struct {
	Index int
	Name  string
	Flags uint32
	MTU   int
	MAC   net.HardwareAddr
	// Master is the bridge's index, 0 when the link is not enslaved.
	Master int
	Kind   string
}

// Up reports IFF_UP.
func (l Link) Up() bool { return l.Flags&unix.IFF_UP != 0 }

// ParseLink decodes an RTM_NEWLINK payload (ifinfomsg + attributes).
func ParseLink(b []byte) (Link, error) {
	info, err := parseIfInfo(b)
	if err != nil {
		return Link{}, err
	}
	attrs, err := ParseAttrs(b[unix.SizeofIfInfomsg:])
	if err != nil {
		return Link{}, err
	}
	l := Link{Index: int(info.Index), Flags: info.Flags}
	for _, a := range attrs {
		switch a.Type {
		case unix.IFLA_IFNAME:
			l.Name = cString(a.Value)
		case unix.IFLA_MTU:
			if len(a.Value) >= 4 {
				l.MTU = int(native.Uint32(a.Value))
			}
		case unix.IFLA_ADDRESS:
			l.MAC = append(net.HardwareAddr{}, a.Value...)
		case unix.IFLA_MASTER:
			if len(a.Value) >= 4 {
				l.Master = int(native.Uint32(a.Value))
			}
		case unix.IFLA_LINKINFO:
			inner, err := ParseAttrs(a.Value)
			if err != nil {
				return Link{}, err
			}
			for _, ia := range inner {
				if ia.Type == unix.IFLA_INFO_KIND {
					l.Kind = cString(ia.Value)
				}
			}
		}
	}
	return l, nil
}

func cString(b []byte) string {
	for i, c := range b {
		if c == 0 {
			return string(b[:i])
		}
	}
	return string(b)
}
