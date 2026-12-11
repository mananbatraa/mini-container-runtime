// Package overlay builds and mounts the overlayfs that forms a container's
// root filesystem: image layers as read-only lower directories and a
// per-container upper directory that receives every write.
package overlay

import (
	"errors"
	"fmt"
	"os"
	"strings"

	"golang.org/x/sys/unix"
)

// maxOptionsLen is the kernel's limit for mount(2) data: one page.
const maxOptionsLen = 4095

// Layout is the set of directories an overlay mount combines.
type Layout struct {
	Lower []string // image layers, bottom layer first
	Upper string   // container's writable layer
	Work  string   // overlayfs scratch dir, same filesystem as Upper
}

// Options returns the mount data string. overlayfs wants lowerdir listed
// top layer first, so the image order is reversed.
func (l Layout) Options() (string, error) {
	if len(l.Lower) == 0 {
		return "", errors.New("overlay needs at least one lower directory")
	}
	if l.Upper == "" || l.Work == "" {
		return "", errors.New("overlay needs upper and work directories")
	}
	all := append(append([]string{}, l.Lower...), l.Upper, l.Work)
	for _, p := range all {
		if !strings.HasPrefix(p, "/") {
			return "", fmt.Errorf("overlay path %q is not absolute", p)
		}
		if strings.ContainsAny(p, ",:\\") {
			return "", fmt.Errorf("overlay path %q contains ',', ':' or '\\'", p)
		}
	}
	lower := make([]string, len(l.Lower))
	for i, p := range l.Lower {
		lower[len(l.Lower)-1-i] = p
	}
	opts := fmt.Sprintf("lowerdir=%s,upperdir=%s,workdir=%s", strings.Join(lower, ":"), l.Upper, l.Work)
	if len(opts) > maxOptionsLen {
		return "", fmt.Errorf("overlay mount options are %d bytes, over the %d-byte kernel limit (%d layers); use a shorter MCR_ROOT", len(opts), maxOptionsLen, len(l.Lower))
	}
	return opts, nil
}

// Mount creates Upper and Work if needed and mounts the overlay at target.
func (l Layout) Mount(target string) error {
	opts, err := l.Options()
	if err != nil {
		return err
	}
	for _, d := range []string{l.Upper, l.Work, target} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			return err
		}
	}
	if err := unix.Mount("overlay", target, "overlay", 0, opts); err != nil {
		return fmt.Errorf("mount overlay at %s: %w", target, err)
	}
	return nil
}

// Unmount lazily detaches target; an unmounted target is not an error.
func Unmount(target string) error {
	err := unix.Unmount(target, unix.MNT_DETACH)
	if err == nil || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOENT) {
		return nil
	}
	return fmt.Errorf("unmount %s: %w", target, err)
}
