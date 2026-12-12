//go:build linux

package userns

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/rawproc"
)

// Namespace is an open user namespace with a container's mappings. An
// idmapped mount needs one to describe its mapping; the namespace only
// stays alive as long as something refers to it, such as this fd or a
// mount made with it.
type Namespace struct {
	fd int
}

// FD is the namespace's file descriptor.
func (n *Namespace) FD() int { return n.fd }

// Close drops this reference.
func (n *Namespace) Close() error { return unix.Close(n.fd) }

// New creates a user namespace with c's mappings. A process is needed to
// create one: a raw child is cloned into a new user namespace, its maps
// are written, the namespace is opened through /proc, and the child is
// killed. Its parent holds every capability in the namespace's parent, so
// any host range can be mapped (no /etc/subuid needed).
func New(c Config) (*Namespace, error) {
	if err := c.Validate(); err != nil {
		return nil, err
	}
	if !c.Enabled() {
		return nil, errors.New("no mappings")
	}
	pid, err := rawproc.Start(&rawproc.Program{CloneFlags: unix.CLONE_NEWUSER})
	if err != nil {
		return nil, fmt.Errorf("create user namespace: %w", err)
	}
	defer func() {
		_ = unix.Kill(pid, unix.SIGKILL)
		var ws unix.WaitStatus
		for {
			if _, err := unix.Wait4(pid, &ws, 0, nil); !errors.Is(err, unix.EINTR) {
				break
			}
		}
	}()
	if err := WriteMappings(pid, c); err != nil {
		return nil, err
	}
	fd, err := unix.Open(fmt.Sprintf("/proc/%d/ns/user", pid), unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("open user namespace: %w", err)
	}
	return &Namespace{fd: fd}, nil
}

// WriteMappings writes uid_map and gid_map of a process that was just
// cloned into a new user namespace.
func WriteMappings(pid int, c Config) error {
	files := []struct{ name, content string }{
		{"uid_map", FileContent(c.UIDs)},
		{"gid_map", FileContent(c.GIDs)},
	}
	for _, f := range files {
		p := fmt.Sprintf("/proc/%d/%s", pid, f.name)
		if err := os.WriteFile(p, []byte(f.content), 0); err != nil {
			return fmt.Errorf("write %s: %w", f.name, err)
		}
	}
	return nil
}

// IDMappedClone returns a detached, read-only clone of the directory dir
// whose file ownership is shifted through ns: a file owned by host uid 0
// shows as the namespace's root, so the container sees the image's owners
// while the layer on disk stays shared and untouched. The result is an fd
// (the clone is never attached anywhere); paths like /proc/self/fd/N
// reach it, which is how overlayfs is given it as a lower layer.
func IDMappedClone(dir string, ns *Namespace) (int, error) {
	fd, err := unix.OpenTree(unix.AT_FDCWD, dir, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC)
	if err != nil {
		return -1, fmt.Errorf("open_tree %s: %w", dir, err)
	}
	attr := unix.MountAttr{
		Attr_set:  unix.MOUNT_ATTR_IDMAP | unix.MOUNT_ATTR_RDONLY | unix.MOUNT_ATTR_NOSUID | unix.MOUNT_ATTR_NODEV,
		Userns_fd: uint64(ns.FD()),
	}
	if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH, &attr); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
			return -1, fmt.Errorf("idmapped mount of %s: %w (user namespaces need Linux 5.19+ and a filesystem that supports idmapped mounts, such as ext4, xfs or btrfs)", dir, err)
		}
		return -1, fmt.Errorf("idmapped mount of %s: %w", dir, err)
	}
	return fd, nil
}

// IDMappedTree returns a detached clone of the file or directory tree at
// path (submounts included) whose ownership is shifted through ns, for a
// bind mount: the container's root reads and writes files the host stores
// as uid 0, and container uid N is host uid N on disk, so a host
// directory can be shared with a remapped container without chowning it.
// The result is an fd for move_mount(2); readOnly also makes the clone
// read-only.
func IDMappedTree(path string, ns *Namespace, readOnly bool) (int, error) {
	fd, err := unix.OpenTree(unix.AT_FDCWD, path, unix.OPEN_TREE_CLONE|unix.OPEN_TREE_CLOEXEC|unix.AT_RECURSIVE)
	if err != nil {
		return -1, fmt.Errorf("open_tree %s: %w", path, err)
	}
	// Private: the clone must not stay a peer of the host's mounts, or
	// mounts and unmounts would propagate between the host and the
	// container through it.
	attr := unix.MountAttr{Attr_set: unix.MOUNT_ATTR_IDMAP, Userns_fd: uint64(ns.FD()), Propagation: unix.MS_PRIVATE}
	if readOnly {
		attr.Attr_set |= unix.MOUNT_ATTR_RDONLY
	}
	if err := unix.MountSetattr(fd, "", unix.AT_EMPTY_PATH|unix.AT_RECURSIVE, &attr); err != nil {
		_ = unix.Close(fd)
		if errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
			return -1, fmt.Errorf("idmapped mount of %s: %w (needs Linux 5.19+ and a filesystem that supports idmapped mounts, such as ext4, xfs, btrfs or tmpfs 6.3+, for it and every mount below it)", path, err)
		}
		return -1, fmt.Errorf("idmapped mount of %s: %w", path, err)
	}
	return fd, nil
}
