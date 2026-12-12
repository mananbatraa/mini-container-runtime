//go:build linux

package userns

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"golang.org/x/sys/unix"
)

func requireRoot(t *testing.T) {
	t.Helper()
	if os.Geteuid() != 0 {
		t.Skip("needs root")
	}
}

var testMap = Config{
	UIDs: []IDMap{{0, 3_000_000, 65536}},
	GIDs: []IDMap{{0, 3_100_000, 65536}},
}

func TestNewNamespaceHasTheMappings(t *testing.T) {
	requireRoot(t)
	ns, err := New(testMap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ns.Close() }()
	var st, self unix.Stat_t
	if err := unix.Fstat(ns.FD(), &st); err != nil {
		t.Fatal(err)
	}
	if err := unix.Stat("/proc/self/ns/user", &self); err != nil {
		t.Fatal(err)
	}
	if st.Ino == self.Ino {
		t.Fatal("got the host's user namespace")
	}
	// NS_GET_OWNER_UID reports the uid that created it: us.
	uid, err := unix.IoctlGetInt(ns.FD(), unix.NS_GET_OWNER_UID)
	if err != nil {
		t.Fatal(err)
	}
	if uid != 0 {
		t.Errorf("owner uid = %d, want 0", uid)
	}
}

func TestIDMappedOverlayShiftsOwnership(t *testing.T) {
	requireRoot(t)
	dir := t.TempDir()
	lower := filepath.Join(dir, "lower")
	upper := filepath.Join(dir, "upper")
	work := filepath.Join(dir, "work")
	merged := filepath.Join(dir, "merged")
	for _, d := range []string{lower, upper, work, merged} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(lower, "rootfile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(lower, "appfile"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Join(lower, "appfile"), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	ns, err := New(testMap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ns.Close() }()
	fd, err := IDMappedClone(lower, ns)
	if err != nil {
		t.Skipf("idmapped mounts unavailable here: %v", err)
	}
	defer func() { _ = unix.Close(fd) }()
	opts := fmt.Sprintf("lowerdir=/proc/self/fd/%d,upperdir=%s,workdir=%s", fd, upper, work)
	if err := unix.Mount("overlay", merged, "overlay", 0, opts); err != nil {
		t.Fatalf("mount overlay over an idmapped layer: %v", err)
	}
	defer func() { _ = unix.Unmount(merged, unix.MNT_DETACH) }()

	owner := func(name string) string {
		fi, err := os.Stat(filepath.Join(merged, name))
		if err != nil {
			t.Fatal(err)
		}
		st := fi.Sys().(*syscall.Stat_t)
		return fmt.Sprintf("%d:%d", st.Uid, st.Gid)
	}
	if got := owner("rootfile"); got != "3000000:3100000" {
		t.Errorf("root-owned file shows as %s, want 3000000:3100000", got)
	}
	if got := owner("appfile"); got != "3001000:3101000" {
		t.Errorf("uid 1000 file shows as %s, want 3001000:3101000", got)
	}
	// The layer itself is untouched.
	fi, err := os.Stat(filepath.Join(lower, "rootfile"))
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 0 {
		t.Errorf("layer file uid changed to %d", st.Uid)
	}
	// A copy-up keeps the shifted owner in the upper dir.
	if err := os.WriteFile(filepath.Join(merged, "appfile"), []byte("y"), 0o644); err != nil {
		t.Fatal(err)
	}
	fi, err = os.Stat(filepath.Join(upper, "appfile"))
	if err != nil {
		t.Fatal(err)
	}
	if st := fi.Sys().(*syscall.Stat_t); st.Uid != 3001000 {
		t.Errorf("copied-up file uid = %d, want 3001000", st.Uid)
	}
	b, _ := os.ReadFile("/proc/self/mountinfo")
	if !strings.Contains(string(b), merged) {
		t.Error("overlay not in mountinfo")
	}
}

func TestIDMappedTreeShiftsSubmountsAndCanBeReadOnly(t *testing.T) {
	requireRoot(t)
	dir := t.TempDir()
	src := filepath.Join(dir, "src")
	sub := filepath.Join(src, "sub")
	subSrc := filepath.Join(dir, "subsrc")
	target := filepath.Join(dir, "target")
	for _, d := range []string{src, sub, subSrc, target} {
		if err := os.Mkdir(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(subSrc, "f"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chown(filepath.Join(subSrc, "f"), 1000, 1000); err != nil {
		t.Fatal(err)
	}
	// A submount below the source: the clone is recursive, and the idmap
	// must reach it too.
	if err := unix.Mount(subSrc, sub, "", unix.MS_BIND, ""); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = unix.Unmount(sub, unix.MNT_DETACH) }()
	ns, err := New(testMap)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = ns.Close() }()

	for _, readOnly := range []bool{false, true} {
		fd, err := IDMappedTree(src, ns, readOnly)
		if err != nil {
			t.Skipf("idmapped mounts unavailable here: %v", err)
		}
		if err := unix.MoveMount(fd, "", unix.AT_FDCWD, target, unix.MOVE_MOUNT_F_EMPTY_PATH); err != nil {
			_ = unix.Close(fd)
			t.Fatalf("move_mount: %v", err)
		}
		_ = unix.Close(fd)
		var st unix.Stat_t
		if err := unix.Stat(filepath.Join(target, "sub", "f"), &st); err != nil {
			t.Fatal(err)
		}
		if st.Uid != 3_001_000 || st.Gid != 3_101_000 {
			t.Errorf("readOnly=%v: file in submount shows as %d:%d, want 3001000:3101000", readOnly, st.Uid, st.Gid)
		}
		err = os.WriteFile(filepath.Join(target, "new"), []byte("x"), 0o644)
		if readOnly && !errors.Is(err, unix.EROFS) {
			t.Errorf("write to read-only tree: %v", err)
		}
		if !readOnly {
			// Host root (us) isn't in the mapping, so it may not create
			// files through the idmapped mount: the kernel can't store an
			// owner for it (EOVERFLOW).
			if !errors.Is(err, unix.EOVERFLOW) {
				t.Errorf("write as an unmapped user: %v", err)
			}
		}
		if err := unix.Unmount(target, unix.MNT_DETACH); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := IDMappedTree(filepath.Join(dir, "missing"), ns, false); err == nil {
		t.Error("IDMappedTree of a missing path succeeded")
	}
}
