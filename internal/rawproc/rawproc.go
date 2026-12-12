//go:build linux

// Package rawproc forks a child that runs a short, fixed list of system
// calls (join namespaces, become root, move file descriptors) and then
// execs or waits to be killed, with no Go code running in between.
//
// It exists because a Go program is multithreaded from its first
// instruction, and the kernel only lets a single-threaded process join a
// user namespace (setns(CLONE_NEWUSER) returns EINVAL otherwise). runc
// solves this with a C constructor (nsexec) that runs before the Go
// runtime starts; this package keeps the binary cgo-free instead. The
// child of a raw clone(2) has exactly one thread, a copy of the caller's,
// and runs only //go:nosplit code that makes raw system calls, the same
// discipline the syscall package follows between fork and exec.
package rawproc

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Op is one step of the child's program.
type Op struct {
	kind   uintptr
	a1, a2 uintptr
	name   string // for error messages
}

const (
	opSetns uintptr = iota + 1
	opBecomeRoot
	opDup
)

// Setns joins the namespace open at fd (nstype is a CLONE_NEW* flag).
func Setns(fd, nstype int, name string) Op {
	return Op{kind: opSetns, a1: uintptr(fd), a2: uintptr(nstype), name: "join " + name + " namespace"}
}

// BecomeRoot drops supplementary groups and switches every uid and gid to
// 0 of the current user namespace. Right after joining a user namespace
// the process holds all capabilities in it but still has its old ids,
// which the namespace doesn't map; without this, exec would recompute
// capabilities for a non-root user and drop them all.
func BecomeRoot() Op { return Op{kind: opBecomeRoot, name: "become root"} }

// Dup makes newfd a copy of oldfd that survives exec. Use descriptors the
// parent opened above any newfd (see HighFD) so the moves can't collide.
func Dup(oldfd, newfd int) Op {
	return Op{kind: opDup, a1: uintptr(oldfd), a2: uintptr(newfd), name: fmt.Sprintf("dup fd %d to %d", oldfd, newfd)}
}

// Program is what the child does.
type Program struct {
	// CloneFlags are added to SIGCHLD, e.g. CLONE_NEWUSER.
	CloneFlags uintptr
	Ops        []Op
	// Exec, when set, is an open (O_CLOEXEC is fine) executable that the
	// child runs with execveat(AT_EMPTY_PATH) after the ops: it needs no
	// path, so it works after the child has joined another mount
	// namespace. Without Exec the child blocks until it is killed.
	Exec *Exec
}

// Exec is the program the child runs.
type Exec struct {
	FD   int
	Argv []string
	Env  []string
}

const maxOps = 16

// child is everything the child reads, allocated before the fork.
type child struct {
	ops     [maxOps]Op
	n       int
	exec    bool
	execFD  uintptr
	empty   *byte
	argv    []*byte
	envv    []*byte
	errFD   uintptr
	report  [2]int32 // failed op index, errno
	all     uint64   // signal masks
	oldMask uint64
}

// StepError says which step of the child failed.
type StepError struct {
	Step string
	Err  syscall.Errno
}

func (e *StepError) Error() string { return e.Step + ": " + e.Err.Error() }
func (e *StepError) Unwrap() error { return e.Err }

// Start forks the child and returns its pid. With Exec set it returns once
// the exec succeeded, or the failing step's error (the child is reaped).
// The caller must reap a successful child (os.FindProcess + Wait).
func Start(p *Program) (int, error) {
	if len(p.Ops) > maxOps {
		return 0, fmt.Errorf("rawproc: %d ops, at most %d", len(p.Ops), maxOps)
	}
	c := &child{n: len(p.Ops), all: ^uint64(0), errFD: ^uintptr(0)}
	copy(c.ops[:], p.Ops)
	var report [2]int // read end, write end
	if p.Exec != nil {
		var err error
		c.exec = true
		c.execFD = uintptr(p.Exec.FD)
		if c.empty, err = syscall.BytePtrFromString(""); err != nil {
			return 0, err
		}
		if c.argv, err = syscall.SlicePtrFromStrings(p.Exec.Argv); err != nil {
			return 0, err
		}
		if c.envv, err = syscall.SlicePtrFromStrings(p.Exec.Env); err != nil {
			return 0, err
		}
		var fds [2]int
		if err := unix.Pipe2(fds[:], unix.O_CLOEXEC); err != nil {
			return 0, err
		}
		report = fds
		c.errFD = uintptr(fds[1])
	}

	// One OS thread forks; holding ForkLock keeps other goroutines from
	// creating descriptors without O_CLOEXEC meanwhile.
	runtime.LockOSThread()
	syscall.ForkLock.Lock()
	pid, errno := forkChild(c, p.CloneFlags)
	syscall.ForkLock.Unlock()
	runtime.UnlockOSThread()
	runtime.KeepAlive(c)

	if p.Exec == nil {
		if errno != 0 {
			return 0, fmt.Errorf("clone: %w", errno)
		}
		return int(pid), nil
	}
	_ = unix.Close(report[1])
	defer func() { _ = unix.Close(report[0]) }()
	if errno != 0 {
		return 0, fmt.Errorf("clone: %w", errno)
	}
	// The write end closes on exec: EOF without data means success.
	var buf [8]byte
	n, err := readFull(report[0], buf[:])
	if err != nil {
		reap(int(pid))
		return 0, fmt.Errorf("read child status: %w", err)
	}
	if n == 0 {
		return int(pid), nil
	}
	reap(int(pid))
	if n != len(buf) {
		return 0, errors.New("rawproc: short status from child")
	}
	idx := int(*(*int32)(unsafe.Pointer(&buf[0])))
	code := syscall.Errno(*(*int32)(unsafe.Pointer(&buf[4])))
	step := "exec"
	if idx < len(p.Ops) {
		step = p.Ops[idx].name
	}
	return 0, &StepError{Step: step, Err: code}
}

func readFull(fd int, b []byte) (int, error) {
	n := 0
	for n < len(b) {
		m, err := unix.Read(fd, b[n:])
		if errors.Is(err, unix.EINTR) {
			continue
		}
		if err != nil {
			return n, err
		}
		if m == 0 {
			break
		}
		n += m
	}
	return n, nil
}

func reap(pid int) {
	var ws unix.WaitStatus
	for {
		_, err := unix.Wait4(pid, &ws, 0, nil)
		if !errors.Is(err, unix.EINTR) {
			return
		}
	}
}

// MinHighFD is the lowest descriptor HighFD returns. Dup targets must stay
// below it. It is also well below 64, the size of a new process's fd
// table: growing the table in a multithreaded process waits for an RCU
// grace period, which cost 20 ms per exec when this was 100.
const MinHighFD = 16

// HighFD moves fd to a number of at least MinHighFD (close-on-exec),
// closing the original, so Dup targets like 3 and 4 never hit it. A fd
// already that high is returned as is.
func HighFD(fd int) (int, error) {
	if fd >= MinHighFD {
		return fd, nil
	}
	nfd, err := unix.FcntlInt(uintptr(fd), unix.F_DUPFD_CLOEXEC, MinHighFD)
	if err != nil {
		return -1, err
	}
	_ = unix.Close(fd)
	return nfd, nil
}

// forkChild clones the calling thread. All signals are blocked across the
// clone so no Go signal handler can run in the child; the child restores
// the old mask only right before exec.
//
//go:norace
//go:nosplit
func forkChild(c *child, flags uintptr) (uintptr, syscall.Errno) {
	_, _, _ = syscall.RawSyscall6(unix.SYS_RT_SIGPROCMASK, unix.SIG_SETMASK,
		uintptr(unsafe.Pointer(&c.all)), uintptr(unsafe.Pointer(&c.oldMask)), 8, 0, 0)
	pid, _, errno := syscall.RawSyscall6(unix.SYS_CLONE, flags|uintptr(unix.SIGCHLD), 0, 0, 0, 0, 0)
	if errno != 0 || pid != 0 {
		_, _, _ = syscall.RawSyscall6(unix.SYS_RT_SIGPROCMASK, unix.SIG_SETMASK,
			uintptr(unsafe.Pointer(&c.oldMask)), 0, 8, 0, 0)
		return pid, errno
	}
	runChild(c)
	return 0, 0 // not reached
}

// runChild is the child's whole life. It must not allocate, grow its
// stack, or call into the Go runtime.
//
//go:norace
//go:nosplit
func runChild(c *child) {
	var errno syscall.Errno
	i := 0
	for ; i < c.n && i < maxOps; i++ {
		op := &c.ops[i]
		switch op.kind {
		case opSetns:
			_, _, errno = syscall.RawSyscall(unix.SYS_SETNS, op.a1, op.a2, 0)
		case opBecomeRoot:
			_, _, errno = syscall.RawSyscall(unix.SYS_SETGROUPS, 0, 0, 0)
			if errno == 0 {
				_, _, errno = syscall.RawSyscall(unix.SYS_SETRESGID, 0, 0, 0)
			}
			if errno == 0 {
				_, _, errno = syscall.RawSyscall(unix.SYS_SETRESUID, 0, 0, 0)
			}
		case opDup:
			if op.a1 == op.a2 {
				_, _, errno = syscall.RawSyscall(unix.SYS_FCNTL, op.a1, unix.F_SETFD, 0)
			} else {
				_, _, errno = syscall.RawSyscall(unix.SYS_DUP3, op.a1, op.a2, 0)
			}
		}
		if errno != 0 {
			break
		}
	}
	if errno == 0 {
		if !c.exec {
			for { // a holder: wait for SIGKILL with every signal blocked
				_, _, _ = syscall.RawSyscall6(unix.SYS_PPOLL, 0, 0, 0, 0, 0, 0)
			}
		}
		_, _, _ = syscall.RawSyscall6(unix.SYS_RT_SIGPROCMASK, unix.SIG_SETMASK,
			uintptr(unsafe.Pointer(&c.oldMask)), 0, 8, 0, 0)
		_, _, errno = syscall.RawSyscall6(unix.SYS_EXECVEAT, c.execFD,
			uintptr(unsafe.Pointer(c.empty)),
			uintptr(unsafe.Pointer(&c.argv[0])), uintptr(unsafe.Pointer(&c.envv[0])),
			unix.AT_EMPTY_PATH, 0)
	}
	c.report[0], c.report[1] = int32(i), int32(errno)
	if c.errFD != ^uintptr(0) {
		_, _, _ = syscall.RawSyscall(unix.SYS_WRITE, c.errFD, uintptr(unsafe.Pointer(&c.report[0])), 8)
	}
	for {
		_, _, _ = syscall.RawSyscall(unix.SYS_EXIT_GROUP, 127, 0, 0)
	}
}
