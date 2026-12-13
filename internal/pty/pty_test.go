package pty

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// openPair allocates a terminal from the host's devpts.
func openPair(t *testing.T) (master, slave *os.File) {
	t.Helper()
	fd, err := OpenMasterFD("/dev/ptmx")
	if err != nil {
		t.Skipf("no usable /dev/ptmx: %v", err)
	}
	master, err = NewMaster(fd)
	if err != nil {
		t.Fatal(err)
	}
	slave, err = Peer(master)
	if err != nil {
		_ = master.Close()
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = master.Close(); _ = slave.Close() })
	return master, slave
}

func readUntil(t *testing.T, r io.Reader, want string) {
	t.Helper()
	var got bytes.Buffer
	buf := make([]byte, 256)
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(got.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("read %q, want it to contain %q", got.String(), want)
		}
		n, err := r.Read(buf)
		got.Write(buf[:n])
		if err != nil {
			t.Fatalf("read %q then %v, want %q", got.String(), err, want)
		}
	}
}

func TestPeerIsTheMastersSlave(t *testing.T) {
	master, slave := openPair(t)
	if !IsTerminal(int(slave.Fd())) {
		t.Fatal("slave is not a terminal")
	}
	n, err := Number(master)
	if err != nil {
		t.Fatal(err)
	}
	// The peer is /dev/pts/N of the master, found without a path lookup.
	var a, b unix.Stat_t
	if err := unix.Fstat(int(slave.Fd()), &a); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat(filepath.Join("/dev/pts", strconv.Itoa(n)), &b); err != nil {
		t.Fatal(err)
	}
	if a.Rdev != b.Rdev {
		t.Errorf("peer rdev %d, /dev/pts/%d rdev %d", a.Rdev, n, b.Rdev)
	}
	// Bytes flow both ways; the line discipline turns \n into \r\n.
	if _, err := slave.WriteString("out\n"); err != nil {
		t.Fatal(err)
	}
	readUntil(t, master, "out\r\n")
}

func TestOpenInRootOpensTheRootsDevpts(t *testing.T) {
	var st unix.Statfs_t
	if err := unix.Statfs("/dev/pts", &st); err != nil || st.Type != devptsMagic {
		t.Skip("host /dev/pts is not devpts")
	}
	master, err := OpenInRoot("/")
	if err != nil {
		if errors.Is(err, unix.EACCES) || errors.Is(err, unix.EPERM) {
			t.Skipf("host /dev/pts/ptmx not usable here: %v", err)
		}
		t.Fatal(err)
	}
	defer func() { _ = master.Close() }()
	slave, err := Peer(master)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = slave.Close() }()
	if !IsTerminal(int(slave.Fd())) {
		t.Error("slave is not a terminal")
	}
}

func TestOpenInRootRefusesWhatIsNotDevpts(t *testing.T) {
	root := t.TempDir()
	// A file where the multiplexer should be: refused after opening.
	if err := os.MkdirAll(filepath.Join(root, "dev/pts"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "dev/pts/ptmx"), nil, 0o666); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInRoot(root); err == nil || !strings.Contains(err.Error(), "not a devpts") {
		t.Errorf("regular file: err = %v", err)
	}
	// A FIFO must not block the open.
	if err := os.Remove(filepath.Join(root, "dev/pts/ptmx")); err != nil {
		t.Fatal(err)
	}
	if err := unix.Mkfifo(filepath.Join(root, "dev/pts/ptmx"), 0o666); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { _, err := OpenInRoot(root); done <- err }()
	select {
	case err := <-done:
		if err == nil {
			t.Error("FIFO accepted")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("opening a FIFO blocked")
	}
}

func TestOpenInRootStaysInsideTheRoot(t *testing.T) {
	// A container could point its /dev at the host's: an absolute symlink
	// resolves inside the root, so it reaches nothing outside.
	root := t.TempDir()
	if err := os.Symlink("/dev", filepath.Join(root, "dev")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInRoot(root); err == nil {
		t.Error("absolute symlink to the host's /dev was followed")
	}
	root = t.TempDir()
	if err := os.Symlink("../../../../../../../../dev", filepath.Join(root, "dev")); err != nil {
		t.Fatal(err)
	}
	if _, err := OpenInRoot(root); err == nil {
		t.Error("relative symlink out of the root was followed")
	}
}

func TestSendAndReceiveFD(t *testing.T) {
	fds, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Close(fds[0]) }()
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("passed"); err != nil {
		t.Fatal(err)
	}
	if err := SendFD(fds[1], int(f.Fd())); err != nil {
		t.Fatal(err)
	}
	_ = f.Close()
	got, err := RecvFD(fds[0])
	if err != nil {
		t.Fatal(err)
	}
	g := os.NewFile(uintptr(got), "received")
	defer func() { _ = g.Close() }()
	b := make([]byte, 6)
	if _, err := g.ReadAt(b, 0); err != nil || string(b) != "passed" {
		t.Errorf("received fd reads %q, %v", b, err)
	}
	if flags, err := unix.FcntlInt(uintptr(got), unix.F_GETFD, 0); err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Errorf("received fd is not close-on-exec (%d, %v)", flags, err)
	}

	// The peer going away without sending is an error, not a hang.
	_ = unix.Close(fds[1])
	if _, err := RecvFD(fds[0]); err == nil {
		t.Error("RecvFD on a closed socket succeeded")
	}
}

func TestMakeRawAndRestore(t *testing.T) {
	_, slave := openPair(t)
	fd := int(slave.Fd())
	before, err := unix.IoctlGetTermios(fd, unix.TCGETS)
	if err != nil {
		t.Fatal(err)
	}
	if before.Lflag&unix.ICANON == 0 || before.Lflag&unix.ISIG == 0 {
		t.Fatalf("a new terminal should be canonical with signals: lflag %#x", before.Lflag)
	}
	restore, err := MakeRaw(fd)
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := unix.IoctlGetTermios(fd, unix.TCGETS)
	if raw.Lflag&(unix.ICANON|unix.ISIG|unix.ECHO) != 0 || raw.Oflag&unix.OPOST != 0 || raw.Iflag&unix.ICRNL != 0 {
		t.Errorf("not raw: iflag %#x oflag %#x lflag %#x", raw.Iflag, raw.Oflag, raw.Lflag)
	}
	if err := restore(); err != nil {
		t.Fatal(err)
	}
	after, _ := unix.IoctlGetTermios(fd, unix.TCGETS)
	if *after != *before {
		t.Errorf("not restored: %+v, want %+v", after, before)
	}
	f, err := os.CreateTemp(t.TempDir(), "x")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = f.Close() }()
	if _, err := MakeRaw(int(f.Fd())); err == nil {
		t.Error("MakeRaw succeeded on a regular file")
	}
	if IsTerminal(int(f.Fd())) {
		t.Error("a regular file is a terminal")
	}
}

func TestSizeRoundTrip(t *testing.T) {
	master, slave := openPair(t)
	if err := SetSize(master, Size{Rows: 33, Cols: 101}); err != nil {
		t.Fatal(err)
	}
	got, err := GetSize(int(slave.Fd()))
	if err != nil || got != (Size{Rows: 33, Cols: 101}) {
		t.Errorf("size = %+v, %v", got, err)
	}
}
