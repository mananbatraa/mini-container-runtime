package security

import (
	"fmt"
	"sort"

	"golang.org/x/sys/unix"
)

// A rule refuses a syscall unless the container holds Cap (or always, when
// Cap is empty). Like Docker's profile, holding the capability lifts the
// filter and leaves the kernel's own permission check as the gate.
type rule struct {
	Syscall string
	Cap     string
}

// Filter return values.
const (
	retAllow       = unix.SECCOMP_RET_ALLOW
	retKillProcess = unix.SECCOMP_RET_KILL_PROCESS
	retEPERM       = unix.SECCOMP_RET_ERRNO | uint32(unix.EPERM)
	retENOSYS      = unix.SECCOMP_RET_ERRNO | uint32(unix.ENOSYS)
)

// namespaceCloneFlags are the clone(2) flags that create namespaces.
const namespaceCloneFlags = unix.CLONE_NEWNS | unix.CLONE_NEWCGROUP | unix.CLONE_NEWUTS |
	unix.CLONE_NEWIPC | unix.CLONE_NEWUSER | unix.CLONE_NEWPID | unix.CLONE_NEWNET

// deniedSyscalls is a deny list modelled on Docker's default profile.
// Syscalls an architecture does not have are skipped.
var deniedSyscalls = []rule{
	// Never allowed: host-wide kernel state with no container use.
	{"kexec_load", ""}, {"kexec_file_load", ""},
	{"add_key", ""}, {"request_key", ""}, {"keyctl", ""}, // keyrings are not namespaced
	{"userfaultfd", ""}, {"uselib", ""}, {"ustat", ""}, {"sysfs", ""}, {"_sysctl", ""},
	{"nfsservctl", ""}, {"vm86", ""}, {"vm86old", ""}, {"create_module", ""},
	{"get_kernel_syms", ""}, {"query_module", ""}, {"swapon", ""}, {"swapoff", ""},
	{"lookup_dcookie", ""},
	// Mounts and namespaces.
	{"mount", "CAP_SYS_ADMIN"}, {"umount", "CAP_SYS_ADMIN"}, {"umount2", "CAP_SYS_ADMIN"},
	{"pivot_root", "CAP_SYS_ADMIN"}, {"unshare", "CAP_SYS_ADMIN"}, {"setns", "CAP_SYS_ADMIN"},
	{"fsopen", "CAP_SYS_ADMIN"}, {"fsconfig", "CAP_SYS_ADMIN"}, {"fsmount", "CAP_SYS_ADMIN"},
	{"fspick", "CAP_SYS_ADMIN"}, {"move_mount", "CAP_SYS_ADMIN"}, {"open_tree", "CAP_SYS_ADMIN"},
	{"mount_setattr", "CAP_SYS_ADMIN"}, {"quotactl", "CAP_SYS_ADMIN"}, {"quotactl_fd", "CAP_SYS_ADMIN"},
	{"name_to_handle_at", "CAP_SYS_ADMIN"}, {"fanotify_init", "CAP_SYS_ADMIN"},
	{"sethostname", "CAP_SYS_ADMIN"}, {"setdomainname", "CAP_SYS_ADMIN"},
	{"perf_event_open", "CAP_PERFMON"}, {"bpf", "CAP_BPF"},
	{"open_by_handle_at", "CAP_DAC_READ_SEARCH"},
	{"syslog", "CAP_SYSLOG"},
	{"init_module", "CAP_SYS_MODULE"}, {"finit_module", "CAP_SYS_MODULE"}, {"delete_module", "CAP_SYS_MODULE"},
	{"reboot", "CAP_SYS_BOOT"}, {"acct", "CAP_SYS_PACCT"},
	{"iopl", "CAP_SYS_RAWIO"}, {"ioperm", "CAP_SYS_RAWIO"},
	{"settimeofday", "CAP_SYS_TIME"}, {"stime", "CAP_SYS_TIME"}, {"clock_settime", "CAP_SYS_TIME"},
	{"clock_adjtime", "CAP_SYS_TIME"}, {"adjtimex", "CAP_SYS_TIME"},
	{"vhangup", "CAP_SYS_TTY_CONFIG"},
	{"get_mempolicy", "CAP_SYS_NICE"}, {"set_mempolicy", "CAP_SYS_NICE"}, {"mbind", "CAP_SYS_NICE"},
	{"move_pages", "CAP_SYS_NICE"},
}

// arch describes one syscall ABI the filter knows.
type arch struct {
	Name      string
	AuditArch uint32
	Syscalls  map[string]uint32
	// X32Bit is set on x86-64, whose x32 ABI shares the audit arch but
	// numbers its syscalls from 0x40000000; those are refused outright.
	X32Bit uint32
	Clone  uint32
	Clone3 uint32
}

// seccomp_data offsets (linux/seccomp.h): nr, arch, ip, args[6].
const (
	offNr       = 0
	offArch     = 4
	offArg0Low  = 16 // little-endian low half of args[0]
	maxBPFInstr = 4096
)

func stmt(code uint16, k uint32) unix.SockFilter { return unix.SockFilter{Code: code, K: k} }

func jump(code uint16, k uint32, jt, jf uint8) unix.SockFilter {
	return unix.SockFilter{Code: code, Jt: jt, Jf: jf, K: k}
}

const (
	ldAbsW = unix.BPF_LD | unix.BPF_W | unix.BPF_ABS
	jeqK   = unix.BPF_JMP | unix.BPF_JEQ | unix.BPF_K
	jgeK   = unix.BPF_JMP | unix.BPF_JGE | unix.BPF_K
	jsetK  = unix.BPF_JMP | unix.BPF_JSET | unix.BPF_K
	retK   = unix.BPF_RET | unix.BPF_K
)

// buildFilter compiles the deny list for a container holding capMask.
// Layout: a foreign architecture is killed (a 32-bit syscall table would
// bypass every rule below); x32 is refused; each denied syscall is a
// "jeq nr / ret EPERM" pair; clone(2) is refused only when it asks for a
// new namespace; clone3, whose flags live in memory BPF cannot read, gets
// ENOSYS so libc falls back to clone; everything else is allowed.
func buildFilter(a *arch, capMask uint64) ([]unix.SockFilter, error) {
	prog := []unix.SockFilter{
		stmt(ldAbsW, offArch),
		jump(jeqK, a.AuditArch, 1, 0),
		stmt(retK, retKillProcess),
		stmt(ldAbsW, offNr),
	}
	if a.X32Bit != 0 {
		prog = append(prog, jump(jgeK, a.X32Bit, 0, 1), stmt(retK, retEPERM))
	}
	var nrs []int
	for _, r := range deniedSyscalls {
		if r.Cap != "" {
			i, err := CapNumber(r.Cap)
			if err != nil {
				return nil, err
			}
			if capMask&(1<<uint(i)) != 0 {
				continue
			}
		}
		if nr, ok := a.Syscalls[r.Syscall]; ok {
			nrs = append(nrs, int(nr))
		}
	}
	sort.Ints(nrs)
	for _, nr := range nrs {
		prog = append(prog, jump(jeqK, uint32(nr), 0, 1), stmt(retK, retEPERM))
	}
	sysAdmin, _ := CapNumber("CAP_SYS_ADMIN")
	if capMask&(1<<uint(sysAdmin)) == 0 {
		prog = append(prog,
			jump(jeqK, a.Clone, 0, 4),
			stmt(ldAbsW, offArg0Low),
			jump(jsetK, namespaceCloneFlags, 0, 1),
			stmt(retK, retEPERM),
			stmt(retK, retAllow),
			jump(jeqK, a.Clone3, 0, 1),
			stmt(retK, retENOSYS),
		)
	}
	prog = append(prog, stmt(retK, retAllow))
	if len(prog) > maxBPFInstr {
		return nil, fmt.Errorf("seccomp filter has %d instructions, over the kernel's %d", len(prog), maxBPFInstr)
	}
	return prog, nil
}

// Filter compiles the profile's seccomp program for this machine.
func (p Profile) Filter() ([]unix.SockFilter, error) {
	if nativeArch == nil {
		return nil, fmt.Errorf("seccomp: no syscall table for this architecture; use --security-opt seccomp=unconfined")
	}
	mask, err := p.Mask()
	if err != nil {
		return nil, err
	}
	return buildFilter(nativeArch, mask)
}
