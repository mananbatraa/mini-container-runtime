package security

import (
	"encoding/binary"
	"encoding/json"
	"errors"
	"os"
	"os/exec"
	"reflect"
	"runtime"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestResolveCapabilities(t *testing.T) {
	cases := []struct {
		name      string
		add, drop []string
		want      []string
		wantErr   string
	}{
		{name: "default", want: sortedDefault()},
		{name: "drop all", drop: []string{"ALL"}, want: []string{}},
		{name: "drop all add one", add: []string{"net_bind_service"}, drop: []string{"all"},
			want: []string{"CAP_NET_BIND_SERVICE"}},
		{name: "add all", add: []string{"ALL"}, want: AllCapabilities()},
		{name: "add all drop one", add: []string{"ALL"}, drop: []string{"CAP_SYS_ADMIN"},
			want: without(AllCapabilities(), "CAP_SYS_ADMIN")},
		{name: "add and drop", add: []string{"SYS_ADMIN"}, drop: []string{"NET_RAW", "mknod"},
			want: []string{"CAP_CHOWN", "CAP_DAC_OVERRIDE", "CAP_FOWNER", "CAP_FSETID", "CAP_KILL",
				"CAP_SETGID", "CAP_SETUID", "CAP_SETPCAP", "CAP_NET_BIND_SERVICE", "CAP_SYS_CHROOT",
				"CAP_SYS_ADMIN", "CAP_AUDIT_WRITE", "CAP_SETFCAP"}},
		{name: "drop wins over add", add: []string{"KILL"}, drop: []string{"KILL"},
			want: without(sortedDefault(), "CAP_KILL")},
		{name: "unknown", add: []string{"CAP_FLY"}, wantErr: "unknown capability"},
		{name: "contradiction", add: []string{"ALL"}, drop: []string{"ALL"}, wantErr: "contradict"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := ResolveCapabilities(tc.add, tc.drop)
			if tc.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tc.wantErr) {
					t.Fatalf("err = %v, want %q", err, tc.wantErr)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			if got == nil || !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("got %v\nwant %v", got, tc.want)
			}
		})
	}
}

func sortedDefault() []string {
	got, _ := ResolveCapabilities(nil, nil)
	return got
}

func without(list []string, drop string) []string {
	var out []string
	for _, s := range list {
		if s != drop {
			out = append(out, s)
		}
	}
	return out
}

func TestDefaultMaskMatchesDocker(t *testing.T) {
	// The CapBnd value `docker run --rm alpine grep CapBnd /proc/self/status` prints.
	m, err := Profile{}.Mask()
	if err != nil {
		t.Fatal(err)
	}
	if m != 0xa80425fb {
		t.Fatalf("default mask = %#x, want 0xa80425fb", m)
	}
	if m, _ := (Profile{Capabilities: []string{}}).Mask(); m != 0 {
		t.Fatalf("empty set mask = %#x", m)
	}
	if err := (Profile{Capabilities: []string{"CAP_NOPE"}}).Validate(); err == nil {
		t.Fatal("unknown capability accepted")
	}
}

func TestProfileJSONKeepsEmptyCapabilities(t *testing.T) {
	b, _ := json.Marshal(Profile{Capabilities: []string{}})
	var p Profile
	if err := json.Unmarshal(b, &p); err != nil {
		t.Fatal(err)
	}
	if p.Capabilities == nil {
		t.Fatalf("an empty set must survive a round trip (%s), or it would read back as the default", b)
	}
	var old Profile
	_ = json.Unmarshal([]byte(`{}`), &old)
	if len(old.EffectiveCapabilities()) != len(DefaultCapabilities) {
		t.Fatal("state without the field should mean the default set")
	}
}

func TestCapNumbersMatchKernelHeaders(t *testing.T) {
	for name, want := range map[string]int{
		"CAP_CHOWN": unix.CAP_CHOWN, "CAP_NET_ADMIN": unix.CAP_NET_ADMIN, "CAP_SYS_ADMIN": unix.CAP_SYS_ADMIN,
		"CAP_MKNOD": unix.CAP_MKNOD, "CAP_SETFCAP": unix.CAP_SETFCAP, "CAP_SYSLOG": unix.CAP_SYSLOG,
		"CAP_BPF": unix.CAP_BPF, "CAP_CHECKPOINT_RESTORE": unix.CAP_CHECKPOINT_RESTORE,
	} {
		if got, err := CapNumber(name); err != nil || got != want {
			t.Errorf("%s = %d (%v), want %d", name, got, err, want)
		}
	}
}

// --- a tiny classic-BPF interpreter, enough for the filter we generate ---

func seccompData(auditArch, nr uint32, args ...uint64) []byte {
	b := make([]byte, 64)
	binary.LittleEndian.PutUint32(b[0:], nr)
	binary.LittleEndian.PutUint32(b[4:], auditArch)
	for i, a := range args {
		binary.LittleEndian.PutUint64(b[16+8*i:], a)
	}
	return b
}

func evalBPF(t *testing.T, prog []unix.SockFilter, data []byte) uint32 {
	t.Helper()
	var acc uint32
	for pc := 0; pc < len(prog); pc++ {
		ins := prog[pc]
		switch ins.Code {
		case ldAbsW:
			acc = binary.LittleEndian.Uint32(data[ins.K:])
		case jeqK, jgeK, jsetK:
			var cond bool
			switch ins.Code {
			case jeqK:
				cond = acc == ins.K
			case jgeK:
				cond = acc >= ins.K
			default:
				cond = acc&ins.K != 0
			}
			if cond {
				pc += int(ins.Jt)
			} else {
				pc += int(ins.Jf)
			}
		case retK:
			return ins.K
		default:
			t.Fatalf("unexpected BPF opcode %#x at %d", ins.Code, pc)
		}
	}
	t.Fatal("program fell off the end")
	return 0
}

func TestFilterDecisions(t *testing.T) {
	a := nativeArch
	if a == nil {
		t.Skip("no syscall table for " + runtime.GOARCH)
	}
	def, _ := Profile{}.Mask()
	withAdmin := def | 1<<unix.CAP_SYS_ADMIN
	type call struct {
		name string
		mask uint64
		arch uint32
		nr   uint32
		arg0 uint64
		want uint32
	}
	nr := func(name string) uint32 {
		n, ok := a.Syscalls[name]
		if !ok {
			t.Fatalf("no number for %s", name)
		}
		return n
	}
	calls := []call{
		{"getpid allowed", def, a.AuditArch, uint32(unix.SYS_GETPID), 0, retAllow},
		{"write allowed", def, a.AuditArch, uint32(unix.SYS_WRITE), 0, retAllow},
		{"mount refused", def, a.AuditArch, nr("mount"), 0, retEPERM},
		{"mount with SYS_ADMIN", withAdmin, a.AuditArch, nr("mount"), 0, retAllow},
		{"keyctl refused even with SYS_ADMIN", withAdmin, a.AuditArch, nr("keyctl"), 0, retEPERM},
		{"kexec refused", ^uint64(0), a.AuditArch, nr("kexec_load"), 0, retEPERM},
		{"unshare refused", def, a.AuditArch, nr("unshare"), 0, retEPERM},
		{"init_module refused", def, a.AuditArch, nr("init_module"), 0, retEPERM},
		{"init_module with SYS_MODULE", def | 1<<unix.CAP_SYS_MODULE, a.AuditArch, nr("init_module"), 0, retAllow},
		{"bpf with CAP_BPF", def | 1<<unix.CAP_BPF, a.AuditArch, nr("bpf"), 0, retAllow},
		{"plain fork via clone", def, a.AuditArch, a.Clone, uint64(unix.SIGCHLD) | unix.CLONE_VM | unix.CLONE_VFORK, retAllow},
		{"threads via clone", def, a.AuditArch, a.Clone, unix.CLONE_VM | unix.CLONE_THREAD | unix.CLONE_SIGHAND, retAllow},
		{"clone into a new pid ns", def, a.AuditArch, a.Clone, uint64(unix.SIGCHLD) | unix.CLONE_NEWPID, retEPERM},
		{"clone into a new user ns", def, a.AuditArch, a.Clone, unix.CLONE_NEWUSER, retEPERM},
		{"flags only in the high half are ignored", def, a.AuditArch, a.Clone, 1 << 40, retAllow},
		{"clone ns with SYS_ADMIN", withAdmin, a.AuditArch, a.Clone, unix.CLONE_NEWNS, retAllow},
		{"clone3 gets ENOSYS", def, a.AuditArch, a.Clone3, 0, retENOSYS},
		{"clone3 with SYS_ADMIN", withAdmin, a.AuditArch, a.Clone3, 0, retAllow},
		{"foreign arch killed", def, 0x40000003 /* i386 */, uint32(unix.SYS_GETPID), 0, retKillProcess},
	}
	if a.X32Bit != 0 {
		calls = append(calls, call{"x32 refused", def, a.AuditArch, a.X32Bit | uint32(unix.SYS_GETPID), 0, retEPERM})
	}
	for _, c := range calls {
		t.Run(c.name, func(t *testing.T) {
			prog, err := buildFilter(a, c.mask)
			if err != nil {
				t.Fatal(err)
			}
			if got := evalBPF(t, prog, seccompData(c.arch, c.nr, c.arg0)); got != c.want {
				t.Fatalf("action = %#x, want %#x", got, c.want)
			}
		})
	}
}

func TestEveryDeniedSyscallIsRefused(t *testing.T) {
	a := nativeArch
	if a == nil {
		t.Skip("no syscall table for " + runtime.GOARCH)
	}
	prog, err := buildFilter(a, 0)
	if err != nil {
		t.Fatal(err)
	}
	known := 0
	for _, r := range deniedSyscalls {
		nr, ok := a.Syscalls[r.Syscall]
		if !ok {
			continue
		}
		known++
		if got := evalBPF(t, prog, seccompData(a.AuditArch, nr)); got != retEPERM {
			t.Errorf("%s: action %#x, want EPERM", r.Syscall, got)
		}
	}
	if known < 40 {
		t.Fatalf("only %d denied syscalls have numbers on %s", known, a.Name)
	}
	// Every name in the table is spelled like a rule (no typos that would
	// silently leave a syscall allowed).
	names := map[string]bool{}
	for _, r := range deniedSyscalls {
		names[r.Syscall] = true
	}
	for n := range a.Syscalls {
		if !names[n] {
			t.Errorf("%s has a number but no rule", n)
		}
	}
}

// TestFilterOnRealKernel installs the filter in a child process (it can't
// be removed again) and checks the kernel enforces it.
func TestFilterOnRealKernel(t *testing.T) {
	if nativeArch == nil {
		t.Skip("no syscall table for " + runtime.GOARCH)
	}
	if os.Getenv("MCR_SECCOMP_CHILD") == "1" {
		runtime.LockOSThread()
		if err := unix.Prctl(unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0); err != nil {
			t.Fatal(err)
		}
		filter, err := Profile{}.Filter()
		if err != nil {
			t.Fatal(err)
		}
		if err := InstallFilter(filter, 0); err != nil {
			t.Skipf("seccomp unavailable: %v", err)
		}
		_, _, errno := unix.RawSyscall(unix.SYS_KEYCTL, 0 /* KEYCTL_GET_KEYRING_ID */, ^uintptr(0), 0)
		if !errors.Is(errno, unix.EPERM) {
			t.Fatalf("keyctl errno = %v, want EPERM", errno)
		}
		_, _, errno = unix.RawSyscall(unix.SYS_UNSHARE, unix.CLONE_NEWUTS, 0, 0)
		if !errors.Is(errno, unix.EPERM) {
			t.Fatalf("unshare errno = %v, want EPERM", errno)
		}
		if pid, _, _ := unix.RawSyscall(unix.SYS_GETPID, 0, 0, 0); int(pid) != os.Getpid() {
			t.Fatalf("getpid = %d", pid)
		}
		status, _ := os.ReadFile("/proc/thread-self/status")
		if !strings.Contains(string(status), "Seccomp:\t2") {
			t.Fatalf("thread not in filter mode:\n%s", status)
		}
		return
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestFilterOnRealKernel$", "-test.v")
	cmd.Env = append(os.Environ(), "MCR_SECCOMP_CHILD=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
	if strings.Contains(string(out), "SKIP") {
		t.Skipf("child skipped:\n%s", out)
	}
}

// TestApplyOnRealKernel applies the whole profile in a child process and
// reads the result back. Under -race the binary uses cgo, which exercises
// the locked-thread fallback; without it, the all-threads path.
func TestApplyOnRealKernel(t *testing.T) {
	if nativeArch == nil {
		t.Skip("no syscall table for " + runtime.GOARCH)
	}
	if os.Getenv("MCR_APPLY_CHILD") == "1" {
		p := Profile{Capabilities: []string{"CAP_CHOWN", "CAP_KILL"}, NoNewPrivileges: true}
		if err := Apply(p); err != nil {
			t.Fatal(err)
		}
		// Read from the calling thread: in fallback mode only it is confined.
		status, err := os.ReadFile("/proc/thread-self/status")
		if err != nil {
			t.Fatal(err)
		}
		for _, want := range []string{"CapBnd:\t0000000000000021", "CapInh:\t0000000000000000", "NoNewPrivs:\t1", "Seccomp:\t2"} {
			if !strings.Contains(string(status), want+"\n") {
				t.Errorf("missing %q in\n%s", want, status)
			}
		}
		_, _, errno := unix.RawSyscall(unix.SYS_UNSHARE, unix.CLONE_NEWUTS, 0, 0)
		if !errors.Is(errno, unix.EPERM) {
			t.Errorf("unshare errno = %v", errno)
		}
		return
	}
	if os.Geteuid() != 0 {
		t.Skip("dropping from the bounding set needs CAP_SETPCAP (root)")
	}
	cmd := exec.Command(os.Args[0], "-test.run=^TestApplyOnRealKernel$", "-test.v")
	cmd.Env = append(os.Environ(), "MCR_APPLY_CHILD=1")
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("child failed: %v\n%s", err, out)
	}
}
