package initproc

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/archive"
	"github.com/mananbatraa/mini-container-runtime/internal/netutil"
	"github.com/mananbatraa/mini-container-runtime/internal/pty"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
)

// Error is what init reports to the parent when setup fails.
type Error struct {
	Step    string `json:"step"`
	Message string `json:"message"`
}

func (e *Error) Error() string { return e.Step + ": " + e.Message }

// Main runs inside the new namespaces. It only returns on failure: the
// error is written to ErrorFD for the parent and init exits non-zero.
func Main() {
	errPipe := os.NewFile(ErrorFD, "init-error")
	unix.CloseOnExec(ErrorFD)
	err := run()
	// exec failed or setup failed; report and exit.
	var ie *Error
	if !errors.As(err, &ie) {
		ie = &Error{Step: "init", Message: err.Error()}
	}
	_ = json.NewEncoder(errPipe).Encode(ie)
	_ = errPipe.Close()
	os.Exit(127)
}

func step(name string, err error) error {
	if err == nil {
		return nil
	}
	return &Error{Step: name, Message: err.Error()}
}

func run() error {
	cfgFile := os.NewFile(ConfigFD, "init-config")
	b, err := io.ReadAll(cfgFile)
	_ = cfgFile.Close()
	if err != nil {
		return step("read config", err)
	}
	var cfg Config
	if err := json.Unmarshal(b, &cfg); err != nil {
		return step("decode config", err)
	}
	if len(cfg.Args) == 0 {
		return step("config", errors.New("no command given and the image has no default"))
	}

	// Nothing we mount may propagate back to the host.
	if err := unix.Mount("", "/", "", unix.MS_REC|unix.MS_PRIVATE, ""); err != nil {
		return step("make mounts private", err)
	}
	if cfg.RootfsMounted {
		// The host's mount came along with the namespace copy, and in a user
		// namespace such a mount is locked: pivot_root refuses to make it the
		// root (EINVAL). A bind of it onto itself is a mount of our own.
		if err := unix.Mount(cfg.Rootfs, cfg.Rootfs, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return step("bind rootfs", err)
		}
	} else if err := cfg.Layout.Mount(cfg.Rootfs); err != nil {
		return step("mount rootfs", err)
	}
	if err := setupMounts(&cfg); err != nil {
		return err
	}
	if err := pivotRoot(cfg.Rootfs); err != nil {
		return step("pivot_root", err)
	}
	if err := maskPaths(); err != nil {
		return step("mask /proc paths", err)
	}
	if cfg.ReadonlyRootfs {
		if err := remountReadonly("/", 0); err != nil {
			return step("remount rootfs read-only", err)
		}
	}
	if err := unix.Sethostname([]byte(cfg.Hostname)); err != nil {
		return step("sethostname", err)
	}
	if cfg.NewNetwork {
		if err := netutil.LinkUp("lo"); err != nil {
			return step("loopback", err)
		}
	}
	return execProcess(&cfg)
}

type mountSpec struct {
	source, target, fstype string
	flags                  uintptr
	data                   string
}

// setupMounts mounts /proc, /dev, /sys and friends inside the new rootfs,
// before pivoting (so host paths are still reachable for bind mounts).
func setupMounts(cfg *Config) error {
	root := cfg.Rootfs
	const nodev = unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC
	specs := []mountSpec{
		{"proc", "/proc", "proc", nodev, ""},
		{"tmpfs", "/dev", "tmpfs", unix.MS_NOSUID | unix.MS_STRICTATIME, "mode=755,size=65536k"},
		{"devpts", "/dev/pts", "devpts", unix.MS_NOSUID | unix.MS_NOEXEC, "newinstance,ptmxmode=0666,mode=0620"},
		{"shm", "/dev/shm", "tmpfs", nodev, "mode=1777,size=65536k"},
		{"mqueue", "/dev/mqueue", "mqueue", nodev, ""},
	}
	// sysfs shows the network devices of the mounter's network namespace, so
	// it is read-only, and only mounted fresh when the container has its own.
	if cfg.NewNetwork {
		specs = append(specs, mountSpec{"sysfs", "/sys", "sysfs", nodev | unix.MS_RDONLY, ""})
	} else {
		// Non-recursive: the host's submounts (its cgroupfs, securityfs,
		// debugfs...) stay hidden, and our own cgroup2 can go on top.
		specs = append(specs, mountSpec{"/sys", "/sys", "", unix.MS_BIND, ""})
	}
	if cfg.CgroupNamespace {
		specs = append(specs, mountSpec{"cgroup", "/sys/fs/cgroup", "cgroup2", nodev | unix.MS_RDONLY, ""})
	}
	for _, m := range specs {
		target, err := archive.SecureJoin(root, m.target, false)
		if err != nil {
			return step("mount "+m.target, err)
		}
		if err := os.MkdirAll(target, 0o755); err != nil {
			return step("mount "+m.target, err)
		}
		if err := unix.Mount(m.source, target, m.fstype, m.flags, m.data); err != nil {
			if m.fstype == "mqueue" {
				continue // optional
			}
			return step("mount "+m.target, err)
		}
		if m.source == "/sys" { // bind mounts ignore MS_RDONLY until remounted
			if err := remountReadonly(target, nodev); err != nil {
				return step("remount /sys read-only", err)
			}
		}
	}
	if err := setupDev(root, cfg.UserNamespace); err != nil {
		return step("populate /dev", err)
	}
	for _, m := range cfg.Mounts {
		if err := bindMount(root, m); err != nil {
			return step("bind mount "+m.Target, err)
		}
	}
	return nil
}

// bindMount binds a host path into the container. The target is resolved
// inside the rootfs so an image's symlinks cannot redirect it to the host.
func bindMount(root string, m Mount) error {
	if m.TreeFD > 0 {
		// Close the inherited tree fd whatever happens, or the container's
		// command would inherit a handle on a host directory.
		defer func() { _ = unix.Close(m.TreeFD) }()
	}
	isDir, err := sourceIsDir(m)
	if err != nil {
		return err
	}
	target, err := archive.SecureJoin(root, m.Target, false)
	if err != nil {
		return err
	}
	if isDir {
		err = os.MkdirAll(target, 0o755)
	} else {
		if err = os.MkdirAll(filepath.Dir(target), 0o755); err == nil {
			var f *os.File
			if f, err = os.OpenFile(target, os.O_CREATE|os.O_RDONLY, 0o644); err == nil {
				_ = f.Close()
			}
		}
	}
	if err != nil {
		return err
	}
	if m.TreeFD > 0 {
		// The host made the idmapped clone (read-only already if asked);
		// attaching it is all that is left.
		return unix.MoveMount(m.TreeFD, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH)
	}
	if m.IDMap {
		return errors.New("idmapped mount without a tree from the host")
	}
	if err := unix.Mount(m.Source, target, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
		return err
	}
	if m.ReadOnly {
		return remountReadonly(target, 0)
	}
	return nil
}

// sourceIsDir reports whether a bind mount's source is a directory. For
// an idmapped mount the tree fd is asked: the host path may not be
// reachable by the remapped root at all.
func sourceIsDir(m Mount) (bool, error) {
	if m.TreeFD > 0 {
		var st unix.Stat_t
		if err := unix.Fstat(m.TreeFD, &st); err != nil {
			return false, err
		}
		return st.Mode&unix.S_IFMT == unix.S_IFDIR, nil
	}
	fi, err := os.Stat(m.Source)
	if err != nil {
		return false, err
	}
	return fi.IsDir(), nil
}

// remountReadonly makes the bind mount at target read-only, keeping its
// other flags and adding extra. In a user namespace, flags of mounts that came from the
// host (nosuid, nodev, noexec, atime) are locked, and a remount that
// would clear one fails with EPERM, so they are read back and repeated.
func remountReadonly(target string, extra uintptr) error {
	var st unix.Statfs_t
	if err := unix.Statfs(target, &st); err != nil {
		return err
	}
	keep := uintptr(st.Flags) & (unix.MS_NOSUID | unix.MS_NODEV | unix.MS_NOEXEC |
		unix.MS_NOATIME | unix.MS_NODIRATIME | unix.MS_RELATIME)
	return unix.Mount("", target, "", unix.MS_BIND|unix.MS_REMOUNT|unix.MS_RDONLY|keep|extra, "")
}

// devices are created in the container's /dev tmpfs.
var devices = []struct {
	name         string
	major, minor uint32
}{
	{"null", 1, 3}, {"zero", 1, 5}, {"full", 1, 7},
	{"random", 1, 8}, {"urandom", 1, 9}, {"tty", 5, 0},
}

func setupDev(root string, inUserNS bool) error {
	dev := filepath.Join(root, "dev")
	old := unix.Umask(0)
	defer unix.Umask(old)
	for _, d := range devices {
		p := filepath.Join(dev, d.name)
		if inUserNS {
			// mknod needs CAP_MKNOD in the host's user namespace; bind the
			// host's node instead, as runc does for rootless containers.
			if err := bindDevice("/dev/"+d.name, p); err != nil {
				return fmt.Errorf("bind %s: %w", d.name, err)
			}
			continue
		}
		if err := unix.Mknod(p, unix.S_IFCHR|0o666, int(unix.Mkdev(d.major, d.minor))); err != nil {
			return fmt.Errorf("mknod %s: %w", d.name, err)
		}
	}
	links := map[string]string{
		"fd": "/proc/self/fd", "stdin": "/proc/self/fd/0", "stdout": "/proc/self/fd/1",
		"stderr": "/proc/self/fd/2", "ptmx": "pts/ptmx", "core": "/proc/kcore",
	}
	for name, target := range links {
		if err := os.Symlink(target, filepath.Join(dev, name)); err != nil {
			return err
		}
	}
	return nil
}

func bindDevice(host, target string) error {
	f, err := os.OpenFile(target, os.O_CREATE|os.O_RDONLY, 0o666)
	if err != nil {
		return err
	}
	_ = f.Close()
	return unix.Mount(host, target, "", unix.MS_BIND, "")
}

// pivotRoot makes rootfs the new "/" with the pivot_root(".", ".") trick:
// the old root is stacked on top of the new one and then lazily unmounted,
// so no temporary directory is needed inside the image.
func pivotRoot(rootfs string) error {
	if err := unix.Chdir(rootfs); err != nil {
		return err
	}
	if err := unix.PivotRoot(".", "."); err != nil {
		return err
	}
	if err := unix.Unmount(".", unix.MNT_DETACH); err != nil {
		return fmt.Errorf("detach old root: %w", err)
	}
	return unix.Chdir("/")
}

// Paths hidden from containers, as Docker's default profile does.
var (
	maskedPaths   = []string{"/proc/kcore", "/proc/keys", "/proc/timer_list", "/proc/sched_debug", "/proc/acpi", "/proc/scsi", "/sys/firmware"}
	readonlyPaths = []string{"/proc/bus", "/proc/fs", "/proc/irq", "/proc/sys", "/proc/sysrq-trigger"}
)

func maskPaths() error {
	for _, p := range maskedPaths {
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		if fi.IsDir() {
			err = unix.Mount("tmpfs", p, "tmpfs", unix.MS_RDONLY, "size=0")
		} else {
			err = unix.Mount("/dev/null", p, "", unix.MS_BIND, "")
		}
		if err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	for _, p := range readonlyPaths {
		if _, err := os.Stat(p); err != nil {
			continue
		}
		if err := unix.Mount(p, p, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
		if err := remountReadonly(p, 0); err != nil {
			return fmt.Errorf("%s: %w", p, err)
		}
	}
	return nil
}

// execProcess switches user, directory and environment and execs the
// command. On success it never returns.
func execProcess(cfg *Config) error {
	id, err := ResolveUserInRoot(cfg.User)
	if err != nil {
		return step("resolve user", err)
	}
	if cfg.ConsoleFD != 0 {
		// With --init the command, not init, leads the terminal's session:
		// Ctrl-C then signals the command once instead of init and the
		// command both.
		if err := setupConsole(cfg.ConsoleFD, id, !cfg.Init); err != nil {
			return step("terminal", err)
		}
	}
	env := withDefaults(cfg.Env, id.Home, cfg.Hostname)
	os.Clearenv()
	for _, kv := range env {
		if k, v, ok := strings.Cut(kv, "="); ok {
			_ = os.Setenv(k, v)
		}
	}
	cwd := cfg.Cwd
	if cwd == "" {
		cwd = "/"
	}
	if err := os.MkdirAll(cwd, 0o755); err != nil {
		return step("create working directory", err)
	}
	if err := unix.Chdir(cwd); err != nil {
		return step("chdir", err)
	}
	path := cfg.Args[0]
	if !strings.Contains(path, "/") {
		if path, err = exec.LookPath(path); err != nil {
			return step("exec", fmt.Errorf("%q: executable file not found in $PATH", cfg.Args[0]))
		}
	}
	// Confine before dropping root: the bounding set and the filter need
	// CAP_SETPCAP and CAP_SYS_ADMIN, which a non-root user no longer has.
	if err := security.Apply(cfg.Security); err != nil {
		return step("security", err)
	}
	groups := id.Groups
	if groups == nil {
		groups = []int{}
	}
	if err := unix.Setgroups(groups); err != nil {
		return step("setgroups", err)
	}
	if err := unix.Setresgid(id.GID, id.GID, id.GID); err != nil {
		return step("setgid", err)
	}
	if err := unix.Setresuid(id.UID, id.UID, id.UID); err != nil {
		return step("setuid", err)
	}
	if cfg.Init {
		return superviseChild(path, cfg.Args, env, cfg.ConsoleFD != 0)
	}
	if err := unix.Exec(path, cfg.Args, env); err != nil {
		return step("exec", fmt.Errorf("%s: %w", cfg.Args[0], err))
	}
	return nil
}

// setupConsole allocates the container's terminal from its own devpts
// (mounted at /dev/pts; /dev/ptmx links to its multiplexer), gives the
// slave to the container's user, makes it fds 0-2, and sends the master to
// the host over sock. With controlling, init starts a new session with the
// slave as its controlling terminal, which the command inherits by exec.
func setupConsole(sock int, id Identity, controlling bool) error {
	defer func() { _ = unix.Close(sock) }()
	master, err := pty.OpenMasterFD("/dev/ptmx")
	if err != nil {
		return err
	}
	defer func() { _ = unix.Close(master) }()
	slave, err := pty.PeerFD(master)
	if err != nil {
		return err
	}
	// The command may run as another user; it must be able to reopen its
	// terminal (/dev/tty, /proc/self/fd/0) and change its mode.
	if err := unix.Fchown(slave, id.UID, id.GID); err != nil {
		_ = unix.Close(slave)
		return fmt.Errorf("chown pty: %w", err)
	}
	for fd := 0; fd <= 2; fd++ {
		if err := unix.Dup3(slave, fd, 0); err != nil {
			_ = unix.Close(slave)
			return fmt.Errorf("dup pty: %w", err)
		}
	}
	if slave > 2 {
		_ = unix.Close(slave)
	}
	if controlling {
		if _, err := unix.Setsid(); err != nil {
			return fmt.Errorf("setsid: %w", err)
		}
		if err := unix.IoctlSetInt(0, unix.TIOCSCTTY, 0); err != nil {
			return fmt.Errorf("set controlling terminal: %w", err)
		}
	}
	if err := pty.SendFD(sock, master); err != nil {
		return fmt.Errorf("send pty: %w", err)
	}
	return nil
}

// withDefaults adds PATH, HOME and HOSTNAME unless the image or user set them.
func withDefaults(env []string, home, hostname string) []string {
	has := map[string]bool{}
	for _, kv := range env {
		k, _, _ := strings.Cut(kv, "=")
		has[k] = true
	}
	out := append([]string{}, env...)
	if !has["PATH"] {
		out = append(out, "PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin")
	}
	if !has["HOME"] {
		out = append(out, "HOME="+home)
	}
	if !has["HOSTNAME"] {
		out = append(out, "HOSTNAME="+hostname)
	}
	return out
}
