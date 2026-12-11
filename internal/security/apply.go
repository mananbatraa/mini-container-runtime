package security

import (
	"errors"
	"fmt"
	"os"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"unsafe"

	"golang.org/x/sys/unix"
)

// lastCap is the highest capability the running kernel knows.
func lastCap() int {
	b, err := os.ReadFile("/proc/sys/kernel/cap_last_cap")
	if err == nil {
		if n, err := strconv.Atoi(strings.TrimSpace(string(b))); err == nil {
			return n
		}
	}
	return len(capNames) - 1
}

// Apply confines every thread of the calling process. Capabilities,
// no_new_privs and seccomp filters are per-thread state and a Go program
// has several threads, so each step runs on all of them (AllThreadsSyscall
// and SECCOMP_FILTER_FLAG_TSYNC) rather than locking one thread: locking
// would start one more OS thread, enough to fail a container started with
// a tiny --pids-limit. It runs as root before the switch to the
// container's user: the bounding set limits what root gets back at exec,
// and the filter is installed while CAP_SYS_ADMIN still allows it without
// no_new_privs.
//
// In a cgo binary AllThreadsSyscall is unavailable; Apply then locks the
// calling goroutine to its thread and confines only that thread, so the
// caller must exec (or fork) from the same goroutine, as both callers do.
func Apply(p Profile) error {
	keep, err := p.Mask()
	if err != nil {
		return err
	}
	sys := allThreads
	if _, _, errno := syscall.AllThreadsSyscall(unix.SYS_GETPID, 0, 0, 0); errno == unix.ENOTSUP {
		runtime.LockOSThread() // never unlocked: the thread execs or dies
		sys = thisThread
	}
	var filter []unix.SockFilter
	if !p.SeccompUnconfined {
		if filter, err = p.Filter(); err != nil {
			return err
		}
	}
	for c := 0; c <= lastCap(); c++ {
		if keep&(1<<uint(c)) != 0 {
			continue
		}
		if err := sys(unix.SYS_PRCTL, unix.PR_CAPBSET_DROP, uintptr(c)); err != nil && !errors.Is(err, unix.EINVAL) {
			return fmt.Errorf("drop capability %d from the bounding set: %w", c, err)
		}
	}
	if err := sys(unix.SYS_PRCTL, unix.PR_CAP_AMBIENT, unix.PR_CAP_AMBIENT_CLEAR_ALL); err != nil && !errors.Is(err, unix.EINVAL) {
		return fmt.Errorf("clear ambient capabilities: %w", err)
	}
	// Nothing may be inherited across exec beyond what the bounding set allows.
	hdr := unix.CapUserHeader{Version: unix.LINUX_CAPABILITY_VERSION_3}
	var data [2]unix.CapUserData
	if err := unix.Capget(&hdr, &data[0]); err != nil {
		return fmt.Errorf("capget: %w", err)
	}
	data[0].Inheritable, data[1].Inheritable = 0, 0
	hdr.Pid = 0 // each thread sets its own
	if err := sys(unix.SYS_CAPSET, uintptr(unsafe.Pointer(&hdr)), uintptr(unsafe.Pointer(&data[0]))); err != nil {
		return fmt.Errorf("capset: %w", err)
	}
	if p.NoNewPrivileges {
		if err := sys(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1); err != nil {
			return fmt.Errorf("set no_new_privs: %w", err)
		}
	}
	if filter != nil {
		if err := InstallFilter(filter, unix.SECCOMP_FILTER_FLAG_TSYNC); err != nil {
			return err
		}
	}
	return nil
}

// allThreads runs a syscall with up to two arguments (the rest zero, as
// prctl requires) on every thread of the process.
func allThreads(trap, a1, a2 uintptr) error {
	_, _, errno := syscall.AllThreadsSyscall6(trap, a1, a2, 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

func thisThread(trap, a1, a2 uintptr) error {
	_, _, errno := unix.RawSyscall6(trap, a1, a2, 0, 0, 0, 0)
	if errno != 0 {
		return errno
	}
	return nil
}

// InstallFilter loads a seccomp program. With flags 0 it applies to the
// calling thread only; with SECCOMP_FILTER_FLAG_TSYNC to every thread.
// Either way it is inherited by children and kept across exec.
func InstallFilter(filter []unix.SockFilter, flags uintptr) error {
	prog := unix.SockFprog{Len: uint16(len(filter)), Filter: &filter[0]}
	r, _, errno := unix.RawSyscall(unix.SYS_SECCOMP, unix.SECCOMP_SET_MODE_FILTER, flags, uintptr(unsafe.Pointer(&prog)))
	if errno != 0 {
		return fmt.Errorf("install seccomp filter: %w", errno)
	}
	if r != 0 { // TSYNC: the id of a thread that could not be synchronised
		return fmt.Errorf("install seccomp filter: thread %d could not be synchronised", r)
	}
	return nil
}
