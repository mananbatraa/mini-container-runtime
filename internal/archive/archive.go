// Package archive unpacks OCI layer tarballs into a directory without
// letting a hostile layer write outside it, and converts layer whiteouts
// either to overlayfs's on-disk format or applies them directly.
package archive

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/gzip"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"strings"
	"time"

	"github.com/klauspost/compress/zstd"
	"golang.org/x/sys/unix"
)

const (
	whiteoutPrefix = ".wh."
	whiteoutOpaque = ".wh..wh..opq"
	maxSymlinks    = 255
)

// WhiteoutMode says what to do with ".wh." entries.
type WhiteoutMode int

const (
	// WhiteoutOverlay stores whiteouts the way overlayfs expects in a lower
	// directory: a 0/0 character device for a deleted path and the
	// trusted.overlay.opaque=y xattr for an opaque directory. Needs root.
	WhiteoutOverlay WhiteoutMode = iota
	// WhiteoutApply deletes the whited-out paths from root, for unpacking
	// several layers into one directory.
	WhiteoutApply
)

// Options controls Unpack.
type Options struct {
	Whiteouts WhiteoutMode
	// SameOwner chowns entries to the uid/gid in the tar and restores
	// xattrs. Needs root; without it files belong to the caller.
	SameOwner bool
}

// Stats summarises an Unpack.
type Stats struct {
	Files, Dirs, Links, Whiteouts, Devices int
	Bytes                                  int64
}

// Decompress wraps r according to its magic bytes: gzip, zstd or plain tar.
func Decompress(r io.Reader) (io.ReadCloser, error) {
	br := bufio.NewReader(r)
	magic, err := br.Peek(4)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	switch {
	case bytes.HasPrefix(magic, []byte{0x1f, 0x8b}):
		return gzip.NewReader(br)
	case bytes.HasPrefix(magic, []byte{0x28, 0xb5, 0x2f, 0xfd}):
		zr, err := zstd.NewReader(br)
		if err != nil {
			return nil, err
		}
		return zr.IOReadCloser(), nil
	default:
		return io.NopCloser(br), nil
	}
}

// Unpack extracts the tar stream r into root, which must exist.
func Unpack(r io.Reader, root string, opts Options) (Stats, error) {
	u := &unpacker{root: filepath.Clean(root), opts: opts, created: map[string]bool{}}
	return u.run(tar.NewReader(r))
}

type unpacker struct {
	root    string
	opts    Options
	stats   Stats
	created map[string]bool // paths (relative) written by this layer
	dirs    []dirTimes
}

type dirTimes struct {
	path  string
	mtime time.Time
}

func (u *unpacker) run(tr *tar.Reader) (Stats, error) {
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return u.stats, fmt.Errorf("read tar: %w", err)
		}
		if err := u.entry(hdr, tr); err != nil {
			return u.stats, fmt.Errorf("%s: %w", hdr.Name, err)
		}
	}
	// Directory mtimes last: writing children changes them.
	for i := len(u.dirs) - 1; i >= 0; i-- {
		d := u.dirs[i]
		_ = setTimes(d.path, d.mtime)
	}
	return u.stats, nil
}

// cleanName turns a tar name into a clean relative path; "" means the root.
func cleanName(name string) string {
	c := path.Clean("/" + name)
	return strings.TrimPrefix(c, "/")
}

func (u *unpacker) entry(hdr *tar.Header, r io.Reader) error {
	rel := cleanName(hdr.Name)
	if rel == "" {
		return nil // "./" itself: leave the root's mode alone
	}
	dirRel, base := path.Split(rel)
	parent, err := u.resolveDir(dirRel)
	if err != nil {
		return err
	}

	if base == whiteoutOpaque {
		return u.opaque(parent, dirRel)
	}
	if strings.HasPrefix(base, whiteoutPrefix) {
		return u.whiteout(parent, dirRel, strings.TrimPrefix(base, whiteoutPrefix))
	}

	target := filepath.Join(parent, base)
	u.created[rel] = true
	mode := uint32(hdr.Mode) & 0o7777

	switch hdr.Typeflag {
	case tar.TypeDir:
		if fi, err := os.Lstat(target); err == nil && !fi.IsDir() {
			if err := os.Remove(target); err != nil {
				return err
			}
		}
		if err := os.Mkdir(target, 0o755); err != nil && !errors.Is(err, os.ErrExist) {
			return err
		}
		if err := unix.Chmod(target, mode); err != nil {
			return err
		}
		u.stats.Dirs++
		u.dirs = append(u.dirs, dirTimes{target, hdr.ModTime})
	case tar.TypeReg, tar.TypeRegA: //nolint:staticcheck // TypeRegA still appears in old layers
		if err := removeExisting(target); err != nil {
			return err
		}
		f, err := os.OpenFile(target, os.O_CREATE|os.O_EXCL|os.O_WRONLY|unix.O_NOFOLLOW, 0o600)
		if err != nil {
			return err
		}
		n, err := io.Copy(f, r)
		if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return err
		}
		u.stats.Bytes += n
		u.stats.Files++
		if err := u.ownership(target, hdr); err != nil {
			return err
		}
		// chmod after chown: chown clears setuid/setgid bits.
		if err := unix.Chmod(target, mode); err != nil {
			return err
		}
	case tar.TypeSymlink:
		if err := removeExisting(target); err != nil {
			return err
		}
		if err := os.Symlink(hdr.Linkname, target); err != nil {
			return err
		}
		u.stats.Links++
	case tar.TypeLink:
		src, err := u.resolveLinkTarget(hdr.Linkname)
		if err != nil {
			return err
		}
		if err := removeExisting(target); err != nil {
			return err
		}
		if err := os.Link(src, target); err != nil {
			return err
		}
		u.stats.Links++
		return nil // shares inode, ownership and times with its target
	case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
		if err := removeExisting(target); err != nil {
			return err
		}
		var kind uint32
		switch hdr.Typeflag {
		case tar.TypeChar:
			kind = unix.S_IFCHR
		case tar.TypeBlock:
			kind = unix.S_IFBLK
		default:
			kind = unix.S_IFIFO
		}
		dev := unix.Mkdev(uint32(hdr.Devmajor), uint32(hdr.Devminor))
		if err := unix.Mknod(target, kind|mode, int(dev)); err != nil {
			if errors.Is(err, unix.EPERM) && !u.opts.SameOwner {
				u.stats.Devices++ // unprivileged: skip device nodes
				return nil
			}
			return err
		}
		u.stats.Devices++
	case tar.TypeXGlobalHeader:
		return nil
	default:
		return fmt.Errorf("unsupported tar entry type %q", hdr.Typeflag)
	}

	if hdr.Typeflag != tar.TypeReg && hdr.Typeflag != tar.TypeRegA { //nolint:staticcheck
		if err := u.ownership(target, hdr); err != nil {
			return err
		}
	}
	if hdr.Typeflag != tar.TypeDir {
		_ = setTimes(target, hdr.ModTime)
	}
	return nil
}

func (u *unpacker) ownership(target string, hdr *tar.Header) error {
	if !u.opts.SameOwner {
		return nil
	}
	if err := unix.Lchown(target, hdr.Uid, hdr.Gid); err != nil {
		return err
	}
	for k, v := range hdr.PAXRecords {
		name, ok := strings.CutPrefix(k, "SCHILY.xattr.")
		if !ok {
			continue
		}
		if err := unix.Lsetxattr(target, name, []byte(v), 0); err != nil && !errors.Is(err, unix.ENOTSUP) && !errors.Is(err, unix.EPERM) {
			return fmt.Errorf("set xattr %s: %w", name, err)
		}
	}
	return nil
}

func (u *unpacker) whiteout(parent, dirRel, name string) error {
	if name == "" || name == "." || name == ".." || strings.Contains(name, "/") {
		return fmt.Errorf("invalid whiteout name %q", name)
	}
	target := filepath.Join(parent, name)
	u.stats.Whiteouts++
	switch u.opts.Whiteouts {
	case WhiteoutApply:
		return os.RemoveAll(target)
	default:
		if err := removeExisting(target); err != nil {
			return err
		}
		u.created[path.Join(dirRel, name)] = true
		return unix.Mknod(target, unix.S_IFCHR, int(unix.Mkdev(0, 0)))
	}
}

func (u *unpacker) opaque(parent, dirRel string) error {
	u.stats.Whiteouts++
	switch u.opts.Whiteouts {
	case WhiteoutApply:
		// Drop everything lower layers put here; keep this layer's entries.
		entries, err := os.ReadDir(parent)
		if err != nil {
			return err
		}
		for _, e := range entries {
			if u.created[path.Join(dirRel, e.Name())] {
				continue
			}
			if err := os.RemoveAll(filepath.Join(parent, e.Name())); err != nil {
				return err
			}
		}
		return nil
	default:
		return unix.Lsetxattr(parent, "trusted.overlay.opaque", []byte("y"), 0)
	}
}

// resolveDir resolves dirRel inside root, following symlinks as if root were
// "/", creating missing directories, and returns the host path.
func (u *unpacker) resolveDir(dirRel string) (string, error) {
	p, err := u.resolve(dirRel, true)
	if err != nil {
		return "", err
	}
	return p, nil
}

// resolveLinkTarget resolves a hard link target: its parent directory is
// resolved within root; the final component is taken as is (link(2) does not
// follow symlinks).
func (u *unpacker) resolveLinkTarget(name string) (string, error) {
	rel := cleanName(name)
	if rel == "" {
		return "", fmt.Errorf("hard link to root")
	}
	dirRel, base := path.Split(rel)
	parent, err := u.resolve(dirRel, false)
	if err != nil {
		return "", err
	}
	target := filepath.Join(parent, base)
	fi, err := os.Lstat(target)
	if err != nil {
		return "", fmt.Errorf("hard link target %q: %w", name, err)
	}
	if fi.IsDir() {
		return "", fmt.Errorf("hard link target %q is a directory", name)
	}
	return target, nil
}

// resolve walks rel component by component under root. Symlinks are
// followed with root as the filesystem root, so "../../etc" or "/etc" can
// never leave it. With create, missing components become directories.
func (u *unpacker) resolve(rel string, create bool) (string, error) {
	return SecureJoin(u.root, rel, create)
}

// SecureJoin returns root joined with unsafePath, resolving symlinks along
// the way as though root were the filesystem root. The result is always
// inside root. With create, missing directories are created (mode 0755).
// The final component is resolved too.
func SecureJoin(root, unsafePath string, create bool) (string, error) {
	pending := strings.Split(cleanName(unsafePath), "/")
	current := "" // relative to root, always clean
	links := 0
	for len(pending) > 0 {
		comp := pending[0]
		pending = pending[1:]
		switch comp {
		case "", ".":
			continue
		case "..":
			current = cleanName(path.Dir("/" + current))
			continue
		}
		next := path.Join(current, comp)
		hostPath := filepath.Join(root, next)
		fi, err := os.Lstat(hostPath)
		switch {
		case errors.Is(err, os.ErrNotExist):
			if !create {
				return filepath.Join(root, next, filepath.Join(pending...)), nil
			}
			if err := os.Mkdir(hostPath, 0o755); err != nil {
				return "", err
			}
			current = next
		case err != nil:
			return "", err
		case fi.Mode()&os.ModeSymlink != 0:
			links++
			if links > maxSymlinks {
				return "", fmt.Errorf("too many levels of symbolic links in %q", unsafePath)
			}
			dest, err := os.Readlink(hostPath)
			if err != nil {
				return "", err
			}
			if path.IsAbs(dest) {
				current = ""
			}
			pending = append(strings.Split(dest, "/"), pending...)
		case !fi.IsDir() && len(pending) > 0 && create:
			return "", fmt.Errorf("%q is not a directory", next)
		default:
			current = next
		}
	}
	return filepath.Join(root, current), nil
}

func removeExisting(target string) error {
	fi, err := os.Lstat(target)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if fi.IsDir() {
		return os.RemoveAll(target)
	}
	return os.Remove(target)
}

func setTimes(p string, mtime time.Time) error {
	if mtime.IsZero() {
		return nil
	}
	ts := unix.NsecToTimespec(mtime.UnixNano())
	return unix.UtimesNanoAt(unix.AT_FDCWD, p, []unix.Timespec{ts, ts}, unix.AT_SYMLINK_NOFOLLOW)
}
