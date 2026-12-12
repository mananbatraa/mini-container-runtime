package container

import (
	"fmt"
	"os"
	"syscall"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	"github.com/mananbatraa/mini-container-runtime/internal/overlay"
	"github.com/mananbatraa/mini-container-runtime/internal/userns"
)

// setUserNS makes init start in a new user namespace with the container's
// mappings, as the namespace's root. Go's fork writes uid_map and gid_map
// before the child execs; without the switch to uid 0 the child would
// exec as an id the namespace doesn't map and lose every capability.
func setUserNS(attr *syscall.SysProcAttr, c userns.Config) {
	conv := func(maps []userns.IDMap) []syscall.SysProcIDMap {
		out := make([]syscall.SysProcIDMap, 0, len(maps))
		for _, m := range maps {
			out = append(out, syscall.SysProcIDMap{ContainerID: int(m.ContainerID), HostID: int(m.HostID), Size: int(m.Size)})
		}
		return out
	}
	attr.UidMappings = conv(c.UIDs)
	attr.GidMappings = conv(c.GIDs)
	attr.GidMappingsEnableSetgroups = true // the container's user switch needs setgroups
	attr.Credential = &syscall.Credential{Uid: 0, Gid: 0}
}

// prepareShiftedMounts does the host's part of starting a container in a
// user namespace: it mounts the idmapped root filesystem and clones every
// -v ...:idmap source into a detached idmapped tree. It returns the trees,
// to be passed to init (ExtraFiles, from fd 5 on), and the container's
// mounts with each idmapped one's TreeFD set. On error nothing stays
// mounted or open.
func (r *Runtime) prepareShiftedMounts(c *Container) (trees []*os.File, mounts []initproc.Mount, err error) {
	ns, err := userns.New(c.UserNS)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = ns.Close() }()
	defer func() {
		if err != nil {
			for _, f := range trees {
				_ = f.Close()
			}
			trees = nil
		}
	}()
	mounts = make([]initproc.Mount, 0, len(c.Mounts))
	for _, m := range c.Mounts {
		if m.IDMap {
			fd, err := userns.IDMappedTree(m.Source, ns, m.ReadOnly)
			if err != nil {
				return nil, nil, fmt.Errorf("bind mount %s: %w", m.Target, err)
			}
			trees = append(trees, os.NewFile(uintptr(fd), m.Source))
			m.TreeFD = initproc.ErrorFD + len(trees)
		}
		mounts = append(mounts, m)
	}
	if err := r.mountShiftedRootfs(c, ns); err != nil {
		return nil, nil, err
	}
	return trees, mounts, nil
}

// mountShiftedRootfs mounts the container's overlay at its rootfs path in
// the host's mount namespace, with every image layer seen through an
// idmapped mount, so files the image ships as root belong to the
// container's (remapped) root. The layers on disk stay shared with every
// other container. The mount is made here, with the host's privileges,
// because a remapped root may neither create idmapped mounts nor read
// layers it doesn't own; init inherits it when its mount namespace is
// copied at clone.
func (r *Runtime) mountShiftedRootfs(c *Container, ns *userns.Namespace) error {
	upper, work := r.Containers.UpperPath(c.ID), r.Containers.WorkPath(c.ID)
	for _, d := range []string{upper, work} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	// The overlay's root directory takes its owner from the upper dir.
	uid, gid := c.UserNS.Root()
	if err := os.Chown(upper, int(uid), int(gid)); err != nil {
		return err
	}
	var lower []string
	var fds []int
	defer func() {
		for _, fd := range fds {
			_ = unix.Close(fd)
		}
	}()
	for _, dir := range r.Images.LayerDirs(&image.Image{DiffIDs: c.DiffIDs}) {
		fd, err := userns.IDMappedClone(dir, ns)
		if err != nil {
			return err
		}
		fds = append(fds, fd)
		// overlayfs resolves the path when mounting and keeps its own
		// reference; the clone needs no place in any mount tree.
		lower = append(lower, fmt.Sprintf("/proc/self/fd/%d", fd))
	}
	l := overlay.Layout{Lower: lower, Upper: upper, Work: work}
	return l.Mount(r.Containers.RootfsPath(c.ID))
}
