package netlink

import (
	"errors"
	"fmt"
	"net"
	"os"
	"runtime"
	"sync"

	"golang.org/x/sys/unix"
)

// ErrNotFound is returned for a link that does not exist.
var ErrNotFound = errors.New("netlink: link not found")

// Conn is a NETLINK_ROUTE socket. A socket stays in the network namespace
// it was created in, so a Conn from DialNetns configures that namespace
// from any thread.
type Conn struct {
	mu  sync.Mutex
	fd  int
	seq uint32
}

// Dial opens a socket in the caller's network namespace.
func Dial() (*Conn, error) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, fmt.Errorf("netlink socket: %w", err)
	}
	if err := unix.Bind(fd, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("netlink bind: %w", err)
	}
	// Extended acks carry the kernel's reason; capped acks echo only the
	// request's header, so the reason follows it directly.
	_ = unix.SetsockoptInt(fd, unix.SOL_NETLINK, unix.NETLINK_EXT_ACK, 1)
	_ = unix.SetsockoptInt(fd, unix.SOL_NETLINK, unix.NETLINK_CAP_ACK, 1)
	return &Conn{fd: fd}, nil
}

// DialNetns opens a socket inside the network namespace at path (e.g.
// /proc/PID/ns/net). It switches one locked OS thread into the namespace
// just long enough to create the socket. If that thread can't be switched
// back it is left locked, so Go discards it instead of reusing it.
func DialNetns(path string) (*Conn, error) {
	target, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = target.Close() }()

	type result struct {
		c   *Conn
		err error
	}
	ch := make(chan result, 1)
	go func() {
		runtime.LockOSThread()
		self, err := os.Open(fmt.Sprintf("/proc/self/task/%d/ns/net", unix.Gettid()))
		if err != nil {
			runtime.UnlockOSThread()
			ch <- result{nil, err}
			return
		}
		defer func() { _ = self.Close() }()
		if err := unix.Setns(int(target.Fd()), unix.CLONE_NEWNET); err != nil {
			runtime.UnlockOSThread()
			ch <- result{nil, fmt.Errorf("setns %s: %w", path, err)}
			return
		}
		c, dialErr := Dial()
		if err := unix.Setns(int(self.Fd()), unix.CLONE_NEWNET); err != nil {
			// Stay locked: the goroutine exits and the thread dies with it.
			if c != nil {
				_ = c.Close()
			}
			ch <- result{nil, fmt.Errorf("return to own network namespace: %w", err)}
			return
		}
		runtime.UnlockOSThread()
		ch <- result{c, dialErr}
	}()
	r := <-ch
	return r.c, r.err
}

// Close closes the socket.
func (c *Conn) Close() error { return unix.Close(c.fd) }

// Execute sends one request and returns the payloads of the replies
// (without netlink headers), stopping at the ACK or the end of a reply.
func (c *Conn) Execute(m Message) ([][]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.seq++
	seq := c.seq
	if err := unix.Sendto(c.fd, m.Encode(seq), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return nil, fmt.Errorf("netlink send: %w", err)
	}
	var out [][]byte
	buf := make([]byte, 32*1024)
	for {
		n, _, err := unix.Recvfrom(c.fd, buf, 0)
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("netlink receive: %w", err)
		}
		msgs, err := parseMessages(buf[:n])
		if err != nil {
			return nil, err
		}
		for _, msg := range msgs {
			if msg.seq != seq {
				continue // a late reply to an earlier request
			}
			switch msg.typ {
			case unix.NLMSG_ERROR:
				return out, errorPayload(msg.data)
			case unix.NLMSG_DONE:
				return out, nil
			default:
				out = append(out, msg.data)
				if msg.flags&unix.NLM_F_MULTI == 0 && m.Flags&unix.NLM_F_ACK == 0 {
					return out, nil
				}
			}
		}
	}
}

type rawMessage struct {
	typ, flags uint16
	seq        uint32
	data       []byte
}

func parseMessages(b []byte) ([]rawMessage, error) {
	var out []rawMessage
	for len(b) >= unix.SizeofNlMsghdr {
		l := int(native.Uint32(b[0:4]))
		if l < unix.SizeofNlMsghdr || l > len(b) {
			return nil, fmt.Errorf("netlink: bad message length %d", l)
		}
		out = append(out, rawMessage{
			typ: native.Uint16(b[4:6]), flags: native.Uint16(b[6:8]),
			seq: native.Uint32(b[8:12]), data: b[unix.SizeofNlMsghdr:l],
		})
		if align(l) >= len(b) {
			break
		}
		b = b[align(l):]
	}
	return out, nil
}

// errorPayload turns an NLMSG_ERROR payload into nil (an ACK) or an errno,
// with the kernel's extended-ack text when it sent one.
func errorPayload(b []byte) error {
	if len(b) < 4 {
		return errors.New("netlink: short error message")
	}
	code := int32(native.Uint32(b[0:4]))
	if code == 0 {
		return nil
	}
	errno := unix.Errno(-code)
	// struct nlmsgerr is the errno and the offending request's header;
	// extended-ack TLVs follow when NLM_F_ACK_TLVS is set.
	if len(b) >= 4+unix.SizeofNlMsghdr {
		if attrs, err := ParseAttrs(b[4+unix.SizeofNlMsghdr:]); err == nil {
			for _, a := range attrs {
				if a.Type == unix.NLMSGERR_ATTR_MSG {
					if msg := cString(a.Value); msg != "" {
						return &Error{Errno: errno, Message: msg}
					}
				}
			}
		}
	}
	return errno
}

// Error is a kernel error with its extended-ack message.
type Error struct {
	Errno   unix.Errno
	Message string
}

func (e *Error) Error() string { return e.Errno.Error() + ": " + e.Message }

// Unwrap lets errors.Is match the errno.
func (e *Error) Unwrap() error { return e.Errno }

func (c *Conn) do(m Message) error {
	_, err := c.Execute(m)
	return err
}

// LinkByName looks a link up by name.
func (c *Conn) LinkByName(name string) (Link, error) {
	replies, err := c.Execute(GetLink(name))
	if errors.Is(err, unix.ENODEV) {
		return Link{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	if err != nil {
		return Link{}, fmt.Errorf("get link %s: %w", name, err)
	}
	if len(replies) == 0 {
		return Link{}, fmt.Errorf("%w: %s", ErrNotFound, name)
	}
	return ParseLink(replies[0])
}

// AddBridge creates a bridge.
func (c *Conn) AddBridge(name string, mac net.HardwareAddr) error {
	if err := c.do(NewBridge(name, mac)); err != nil {
		return fmt.Errorf("create bridge %s: %w", name, err)
	}
	return nil
}

// AddVeth creates a veth pair whose peer lands in the namespace open at
// peerNetnsFD (-1: this one).
func (c *Conn) AddVeth(name, peer string, peerMAC net.HardwareAddr, peerNetnsFD int) error {
	if err := c.do(NewVeth(name, peer, peerMAC, peerNetnsFD)); err != nil {
		return fmt.Errorf("create veth %s/%s: %w", name, peer, err)
	}
	return nil
}

// SetUp brings a link up and, when master > 0, attaches it to that bridge.
func (c *Conn) SetUp(index, master int) error {
	if err := c.do(SetLink(index, true, master)); err != nil {
		return fmt.Errorf("set link %d up: %w", index, err)
	}
	return nil
}

// DeleteLink removes a link (for a veth, both ends).
func (c *Conn) DeleteLink(index int) error {
	if err := c.do(DelLink(index)); err != nil {
		return fmt.Errorf("delete link %d: %w", index, err)
	}
	return nil
}

// AddAddr assigns an IPv4 address. An address that is already there is
// not an error.
func (c *Conn) AddAddr(index int, addr *net.IPNet) error {
	m, err := NewAddr(index, addr)
	if err != nil {
		return err
	}
	if err := c.do(m); err != nil && !errors.Is(err, unix.EEXIST) {
		return fmt.Errorf("add address %s: %w", addr, err)
	}
	return nil
}

// AddDefaultRoute routes everything via gw.
func (c *Conn) AddDefaultRoute(gw net.IP, index int) error {
	m, err := NewDefaultRoute(gw, index)
	if err != nil {
		return err
	}
	if err := c.do(m); err != nil {
		return fmt.Errorf("add default route via %s: %w", gw, err)
	}
	return nil
}
