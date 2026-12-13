// Package pty allocates pseudo-terminals for containers and relays a
// terminal session between the caller and a container.
//
// A container's terminal comes from the container's own devpts instance
// (mounted with newinstance by init), as runc does it, so that inside the
// container `tty` names a /dev/pts entry that exists there and the slave's
// owner is a user the container knows. The host only ever holds the
// master side.
//
//   - mcr run -t: init opens /dev/ptmx after pivot_root, takes the slave
//     as its stdin/stdout/stderr and controlling terminal, and sends the
//     master to the host over a unix socket (SCM_RIGHTS).
//   - mcr exec -t: the host opens the master through /proc/<pid>/root of
//     the running container with openat2(RESOLVE_IN_ROOT), checks that it
//     really is a devpts multiplexer, and gets the slave with TIOCGPTPEER,
//     which needs no path lookup inside a filesystem the container
//     controls.
package pty

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// devptsMagic is DEVPTS_SUPER_MAGIC from <linux/magic.h>.
const devptsMagic = 0x1cd1

// OpenMasterFD opens the multiplexer at path (normally /dev/ptmx) and
// unlocks its slave. The fd is close-on-exec and never becomes a
// controlling terminal.
func OpenMasterFD(path string) (int, error) {
	fd, err := unix.Open(path, unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC, 0)
	if err != nil {
		return -1, fmt.Errorf("open %s: %w", path, err)
	}
	if err := unlock(fd); err != nil {
		_ = unix.Close(fd)
		return -1, err
	}
	return fd, nil
}

// OpenInRoot opens the devpts multiplexer of the filesystem tree rooted
// at root, typically /proc/<pid>/root of a container. Every path
// component, symlinks included, resolves inside that root, and the result
// must be on a devpts filesystem: a container cannot make the host open a
// FIFO or a file of its choosing instead.
func OpenInRoot(root string) (*os.File, error) {
	dir, err := unix.Open(root, unix.O_PATH|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open %s: %w", root, err)
	}
	defer func() { _ = unix.Close(dir) }()
	fd, err := unix.Openat2(dir, "dev/pts/ptmx", &unix.OpenHow{
		// O_NONBLOCK: opening must not block whatever is there.
		Flags:   unix.O_RDWR | unix.O_NOCTTY | unix.O_CLOEXEC | unix.O_NONBLOCK,
		Resolve: unix.RESOLVE_IN_ROOT | unix.RESOLVE_NO_MAGICLINKS,
	})
	if err != nil {
		return nil, fmt.Errorf("open the container's /dev/pts/ptmx: %w", err)
	}
	var st unix.Statfs_t
	if err := unix.Fstatfs(fd, &st); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("statfs the container's /dev/pts/ptmx: %w", err)
	}
	if st.Type != devptsMagic {
		_ = unix.Close(fd)
		return nil, errors.New("the container's /dev/pts is not a devpts filesystem")
	}
	if err := unlock(fd); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return NewMaster(fd)
}

// NewMaster wraps a master fd for the Go poller (it is made
// non-blocking), so reads can be cut short by closing it.
func NewMaster(fd int) (*os.File, error) {
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, err
	}
	return os.NewFile(uintptr(fd), "ptmx"), nil
}

func unlock(fd int) error {
	if err := unix.IoctlSetPointerInt(fd, unix.TIOCSPTLCK, 0); err != nil {
		return fmt.Errorf("unlock pty: %w", err)
	}
	return nil
}

// PeerFD opens the slave of master by descriptor (TIOCGPTPEER, Linux
// 4.13+): it is the master's own peer even if /dev/pts was changed under
// us. The fd is close-on-exec and not made a controlling terminal.
func PeerFD(master int) (int, error) {
	r, _, errno := unix.Syscall(unix.SYS_IOCTL, uintptr(master), uintptr(unix.TIOCGPTPEER),
		uintptr(unix.O_RDWR|unix.O_NOCTTY|unix.O_CLOEXEC))
	if errno != 0 {
		return -1, fmt.Errorf("open pty slave: %w", errno)
	}
	return int(r), nil
}

// Peer is PeerFD for a master held as a file.
func Peer(master *os.File) (*os.File, error) {
	fd, err := withFD(master, PeerFD)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), "pts"), nil
}

// Number returns N for the slave /dev/pts/N of master.
func Number(master *os.File) (int, error) {
	return withFD(master, func(fd int) (int, error) {
		n, err := unix.IoctlGetUint32(fd, unix.TIOCGPTN)
		return int(n), err
	})
}

// withFD runs fn on f's descriptor without f.Fd(), which would switch a
// pollable file back to blocking mode.
func withFD(f *os.File, fn func(int) (int, error)) (int, error) {
	rc, err := f.SyscallConn()
	if err != nil {
		return -1, err
	}
	var (
		out   int
		inner error
	)
	if err := rc.Control(func(fd uintptr) { out, inner = fn(int(fd)) }); err != nil {
		return -1, err
	}
	return out, inner
}

// SendFD passes fd over the unix socket sock.
func SendFD(sock, fd int) error {
	return unix.Sendmsg(sock, []byte("pty"), unix.UnixRights(fd), nil, 0)
}

// RecvFD receives one descriptor sent with SendFD. It returns an error,
// not a hang, if the peer closes the socket without sending one.
func RecvFD(sock int) (int, error) {
	buf := make([]byte, 8)
	oob := make([]byte, unix.CmsgSpace(4))
	n, oobn, _, _, err := unix.Recvmsg(sock, buf, oob, unix.MSG_CMSG_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("receive pty: %w", err)
	}
	if n == 0 && oobn == 0 {
		return -1, errors.New("receive pty: the container closed the console socket without sending one")
	}
	msgs, err := unix.ParseSocketControlMessage(oob[:oobn])
	if err != nil {
		return -1, fmt.Errorf("receive pty: %w", err)
	}
	var fds []int
	for i := range msgs {
		got, err := unix.ParseUnixRights(&msgs[i])
		if err != nil {
			continue
		}
		fds = append(fds, got...)
	}
	if len(fds) != 1 {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
		return -1, fmt.Errorf("receive pty: got %d descriptors, want 1", len(fds))
	}
	return fds[0], nil
}

// IsTerminal reports whether fd is a terminal.
func IsTerminal(fd int) bool {
	_, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	return err == nil
}

// MakeRaw puts the terminal fd into raw mode, as cfmakeraw(3) does, so
// that keys such as Ctrl-C reach the container's terminal as bytes instead
// of signalling mcr. The returned function restores the previous mode.
func MakeRaw(fd int) (restore func() error, err error) {
	old, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		return nil, err
	}
	raw := *old
	raw.Iflag &^= unix.IGNBRK | unix.BRKINT | unix.PARMRK | unix.ISTRIP | unix.INLCR | unix.IGNCR | unix.ICRNL | unix.IXON
	raw.Oflag &^= unix.OPOST
	raw.Lflag &^= unix.ECHO | unix.ECHONL | unix.ICANON | unix.ISIG | unix.IEXTEN
	raw.Cflag &^= unix.CSIZE | unix.PARENB
	raw.Cflag |= unix.CS8
	raw.Cc[unix.VMIN] = 1
	raw.Cc[unix.VTIME] = 0
	if err := unix.IoctlSetTermios(fd, unix.TCSETS, &raw); err != nil {
		return nil, err
	}
	return func() error { return unix.IoctlSetTermios(fd, unix.TCSETS, old) }, nil
}

// Size is a terminal's window size.
type Size struct{ Rows, Cols uint16 }

// GetSize reads the window size of the terminal fd.
func GetSize(fd int) (Size, error) {
	ws, err := unix.IoctlGetWinsize(fd, unix.TIOCGWINSZ)
	if err != nil {
		return Size{}, err
	}
	return Size{Rows: ws.Row, Cols: ws.Col}, nil
}

// SetSize sets the window size of master's terminal; the kernel sends
// SIGWINCH to its foreground process group.
func SetSize(master *os.File, s Size) error {
	_, err := withFD(master, func(fd int) (int, error) {
		return 0, unix.IoctlSetWinsize(fd, unix.TIOCSWINSZ, &unix.Winsize{Row: s.Rows, Col: s.Cols})
	})
	return err
}
