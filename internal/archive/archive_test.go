package archive

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"

	rt "github.com/mananbatraa/mini-container-runtime/internal/registry/registrytest"
)

func unpack(t *testing.T, root string, mode WhiteoutMode, layer []byte) Stats {
	t.Helper()
	st, err := Unpack(bytes.NewReader(layer), root, Options{Whiteouts: mode})
	if err != nil {
		t.Fatalf("Unpack: %v", err)
	}
	return st
}

func read(t *testing.T, p string) string {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

func TestUnpackBasic(t *testing.T) {
	root := t.TempDir()
	st := unpack(t, root, WhiteoutApply, rt.Layer(
		rt.Dir("./", 0o755),
		rt.Dir("bin/", 0o755),
		rt.File("bin/tool", 0o4755, "binary"),
		rt.File("etc/deep/conf", 0o600, "x=1"), // parent created implicitly
		rt.Symlink("bin/sh", "tool"),
		rt.Hardlink("bin/tool2", "bin/tool"),
	))
	if st.Files != 2 || st.Dirs != 1 || st.Links != 2 || st.Bytes != 9 {
		t.Fatalf("stats = %+v", st)
	}
	if got := read(t, filepath.Join(root, "bin/sh")); got != "binary" {
		t.Fatalf("symlink content %q", got)
	}
	fi, _ := os.Stat(filepath.Join(root, "bin/tool"))
	if fi.Mode()&os.ModeSetuid == 0 || fi.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %v", fi.Mode())
	}
	a, _ := os.Stat(filepath.Join(root, "bin/tool"))
	b, _ := os.Stat(filepath.Join(root, "bin/tool2"))
	if !os.SameFile(a, b) {
		t.Fatal("hard link does not share inode")
	}
	if fi, _ := os.Stat(filepath.Join(root, "etc/deep/conf")); fi.Mode().Perm() != 0o600 {
		t.Fatalf("conf mode %v", fi.Mode())
	}
	if fi, _ := os.Stat(filepath.Join(root, "bin")); fi.ModTime().Year() != 2026 {
		t.Fatalf("dir mtime not restored: %v", fi.ModTime())
	}
}

func TestUnpackReplacesEntries(t *testing.T) {
	root := t.TempDir()
	unpack(t, root, WhiteoutApply, rt.Layer(rt.File("a", 0o644, "file"), rt.Dir("b/", 0o755), rt.File("b/x", 0o644, "x")))
	unpack(t, root, WhiteoutApply, rt.Layer(rt.Dir("a/", 0o755), rt.File("b", 0o644, "now a file")))
	if fi, err := os.Stat(filepath.Join(root, "a")); err != nil || !fi.IsDir() {
		t.Fatalf("a should be a dir: %v %v", fi, err)
	}
	if got := read(t, filepath.Join(root, "b")); got != "now a file" {
		t.Fatalf("b = %q", got)
	}
}

// A hostile layer must not be able to write outside root, whatever mix of
// "..", absolute names and symlinks it uses.
func TestUnpackContainsHostileLayers(t *testing.T) {
	cases := map[string][]byte{
		"dotdot":            rt.Layer(rt.File("../../escape", 0o644, "pwned")),
		"absolute":          rt.Layer(rt.File("/escape", 0o644, "pwned")),
		"symlink-dir-abs":   rt.Layer(rt.Symlink("link", "/"), rt.File("link/escape", 0o644, "pwned")),
		"symlink-dir-rel":   rt.Layer(rt.Symlink("link", "../../.."), rt.File("link/escape", 0o644, "pwned")),
		"symlink-chain":     rt.Layer(rt.Dir("d/", 0o755), rt.Symlink("d/up", ".."), rt.Symlink("d/upup", "up/.."), rt.File("d/upup/escape", 0o644, "pwned")),
		"symlink-overwrite": rt.Layer(rt.Symlink("escape", "../outside-target"), rt.File("escape", 0o644, "pwned")),
	}
	for name, layer := range cases {
		t.Run(name, func(t *testing.T) {
			parent := t.TempDir()
			root := filepath.Join(parent, "a", "b", "root")
			if err := os.MkdirAll(root, 0o755); err != nil {
				t.Fatal(err)
			}
			_, _ = Unpack(bytes.NewReader(layer), root, Options{Whiteouts: WhiteoutApply})
			_ = filepath.Walk(parent, func(p string, fi os.FileInfo, err error) error {
				if err != nil {
					return nil
				}
				if !strings.HasPrefix(p, root) && fi.Mode().IsRegular() {
					t.Errorf("file written outside root: %s", p)
				}
				return nil
			})
			if _, err := os.Stat(filepath.Join(parent, "a", "b", "outside-target")); err == nil {
				t.Errorf("symlink target outside root was written")
			}
		})
	}
}

func TestHardlinkTargetOutsideRootRejected(t *testing.T) {
	root := t.TempDir()
	outside := filepath.Join(t.TempDir(), "secret")
	if err := os.WriteFile(outside, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	// "../../.." is clamped to root, so the link points at root/<name>, which
	// does not exist.
	_, err := Unpack(bytes.NewReader(rt.Layer(rt.Hardlink("stolen", "../../../../"+outside))), root, Options{Whiteouts: WhiteoutApply})
	if err == nil {
		t.Fatal("hard link to a path outside root succeeded")
	}
	// And through a symlinked directory.
	_, err = Unpack(bytes.NewReader(rt.Layer(rt.Symlink("l", filepath.Dir(outside)), rt.Hardlink("stolen", "l/secret"))), root, Options{Whiteouts: WhiteoutApply})
	if err == nil {
		t.Fatal("hard link through symlink to outside succeeded")
	}
}

func TestSecureJoin(t *testing.T) {
	root := t.TempDir()
	unpack(t, root, WhiteoutApply, rt.Layer(
		rt.Dir("usr/bin/", 0o755),
		rt.Symlink("bin", "usr/bin"),
		rt.Symlink("abs", "/usr"),
		rt.Symlink("loop", "loop"),
	))
	cases := map[string]string{
		"bin/sh":          "usr/bin/sh",
		"/bin/../etc":     "etc",
		"abs/bin":         "usr/bin",
		"../../../../usr": "usr",
	}
	for in, want := range cases {
		got, err := SecureJoin(root, in, false)
		if err != nil || got != filepath.Join(root, want) {
			t.Errorf("SecureJoin(%q) = %q, %v; want %q", in, got, err, filepath.Join(root, want))
		}
	}
	if _, err := SecureJoin(root, "loop/x", false); err == nil || !strings.Contains(err.Error(), "too many levels") {
		t.Fatalf("symlink loop: %v", err)
	}
}

func TestWhiteoutApply(t *testing.T) {
	root := t.TempDir()
	unpack(t, root, WhiteoutApply, rt.Layer(
		rt.File("keep", 0o644, "k"), rt.File("gone", 0o644, "g"),
		rt.Dir("opq/", 0o755), rt.File("opq/old1", 0o644, "1"), rt.File("opq/old2", 0o644, "2"),
	))
	st := unpack(t, root, WhiteoutApply, rt.Layer(
		rt.Whiteout("gone"),
		rt.File("opq/new", 0o644, "n"), // written before the opaque marker
		rt.Opaque("opq/"),
	))
	if st.Whiteouts != 2 {
		t.Fatalf("whiteouts = %d", st.Whiteouts)
	}
	if _, err := os.Stat(filepath.Join(root, "gone")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("whited-out file still present")
	}
	entries, _ := os.ReadDir(filepath.Join(root, "opq"))
	if len(entries) != 1 || entries[0].Name() != "new" {
		t.Fatalf("opaque dir entries = %v", entries)
	}
	if read(t, filepath.Join(root, "keep")) != "k" {
		t.Fatal("unrelated file lost")
	}
}

func TestWhiteoutOverlayFormat(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("overlay whiteouts need CAP_MKNOD and trusted.* xattrs (root)")
	}
	root := t.TempDir()
	unpack(t, root, WhiteoutOverlay, rt.Layer(rt.Whiteout("etc/gone"), rt.Opaque("var/")))
	var st unix.Stat_t
	if err := unix.Lstat(filepath.Join(root, "etc/gone"), &st); err != nil {
		t.Fatal(err)
	}
	if st.Mode&unix.S_IFMT != unix.S_IFCHR || st.Rdev != 0 {
		t.Fatalf("whiteout is not a 0/0 char device: mode %o rdev %d", st.Mode, st.Rdev)
	}
	buf := make([]byte, 8)
	n, err := unix.Lgetxattr(filepath.Join(root, "var"), "trusted.overlay.opaque", buf)
	if err != nil {
		if errors.Is(err, unix.ENOTSUP) {
			t.Skip("filesystem without trusted xattrs")
		}
		t.Fatal(err)
	}
	if string(buf[:n]) != "y" {
		t.Fatalf("opaque xattr = %q", buf[:n])
	}
}

func TestInvalidWhiteoutRejected(t *testing.T) {
	_, err := Unpack(bytes.NewReader(rt.Layer(rt.File(".wh...", 0o644, ""))), t.TempDir(), Options{Whiteouts: WhiteoutApply})
	if err == nil {
		t.Fatal("whiteout of .. accepted")
	}
}

func TestSameOwner(t *testing.T) {
	if os.Geteuid() != 0 {
		t.Skip("chown needs root")
	}
	root := t.TempDir()
	e := rt.File("owned", 0o4750, "x")
	e.UID, e.GID = 1234, 5678
	if _, err := Unpack(bytes.NewReader(rt.Layer(e)), root, Options{SameOwner: true, Whiteouts: WhiteoutApply}); err != nil {
		t.Fatal(err)
	}
	var st unix.Stat_t
	if err := unix.Stat(filepath.Join(root, "owned"), &st); err != nil {
		t.Fatal(err)
	}
	if st.Uid != 1234 || st.Gid != 5678 || st.Mode&0o7777 != 0o4750 {
		t.Fatalf("uid=%d gid=%d mode=%o (setuid must survive chown)", st.Uid, st.Gid, st.Mode&0o7777)
	}
}

func TestDecompress(t *testing.T) {
	layer := rt.Layer(rt.File("f", 0o644, "hello"))
	for name, data := range map[string][]byte{"plain": layer, "gzip": rt.Gzip(layer), "zstd": zstdBytes(t, layer)} {
		t.Run(name, func(t *testing.T) {
			rc, err := Decompress(bytes.NewReader(data))
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = rc.Close() }()
			tr := tar.NewReader(rc)
			hdr, err := tr.Next()
			if err != nil || hdr.Name != "f" {
				t.Fatalf("hdr %v err %v", hdr, err)
			}
			b, _ := io.ReadAll(tr)
			if string(b) != "hello" {
				t.Fatalf("content %q", b)
			}
		})
	}
}
