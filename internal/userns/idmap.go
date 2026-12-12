// Package userns describes and sets up the user namespace of a container:
// which host uids and gids its ids map to, how a free range is picked for
// --userns auto, and (on Linux) how image layers are shown to the container
// with idmapped mounts instead of being copied and chowned.
package userns

import (
	"errors"
	"fmt"
	"math"
	"sort"
	"strconv"
	"strings"
)

// IDMap maps Size consecutive ids starting at ContainerID inside the
// namespace to ids starting at HostID outside it (one uid_map line).
type IDMap struct {
	ContainerID uint32 `json:"containerID"`
	HostID      uint32 `json:"hostID"`
	Size        uint32 `json:"size"`
}

// String is the "CONTAINER:HOST:SIZE" form the flags accept.
func (m IDMap) String() string {
	return fmt.Sprintf("%d:%d:%d", m.ContainerID, m.HostID, m.Size)
}

// Config is a container's user namespace. The zero value means none: the
// container shares the host's user namespace (root inside is root outside).
type Config struct {
	UIDs []IDMap `json:"uidMappings,omitempty"`
	GIDs []IDMap `json:"gidMappings,omitempty"`
}

// Enabled reports whether the container gets its own user namespace.
func (c Config) Enabled() bool { return len(c.UIDs) > 0 }

// The kernel accepts at most this many lines in uid_map and gid_map.
const maxLines = 340

// Defaults for --userns auto: each container gets its own block of
// AutoSize ids, the first starting at AutoBase. Docker and Podman put
// subordinate ids at 100000+ (/etc/subuid); starting far above them keeps
// auto ranges clear of what other tools hand out.
const (
	AutoBase uint32 = 1 << 30
	AutoSize uint32 = 65536
)

// ParseIDMap parses "CONTAINER:HOST:SIZE".
func ParseIDMap(s string) (IDMap, error) {
	parts := strings.Split(s, ":")
	if len(parts) != 3 {
		return IDMap{}, fmt.Errorf("invalid id mapping %q: want CONTAINER_ID:HOST_ID:SIZE", s)
	}
	var n [3]uint32
	for i, p := range parts {
		v, err := strconv.ParseUint(p, 10, 32)
		if err != nil {
			return IDMap{}, fmt.Errorf("invalid id mapping %q: %q is not an id", s, p)
		}
		n[i] = uint32(v)
	}
	return IDMap{ContainerID: n[0], HostID: n[1], Size: n[2]}, nil
}

// Validate checks the mappings the way the kernel would, plus what a
// container needs: root (id 0) must be mapped, or nothing inside could
// set the container up.
func (c Config) Validate() error {
	if !c.Enabled() {
		if len(c.GIDs) > 0 {
			return errors.New("gid mappings need uid mappings")
		}
		return nil
	}
	if len(c.GIDs) == 0 {
		return errors.New("uid mappings need gid mappings")
	}
	if err := validateMaps("uid", c.UIDs); err != nil {
		return err
	}
	return validateMaps("gid", c.GIDs)
}

func validateMaps(kind string, maps []IDMap) error {
	if len(maps) > maxLines {
		return fmt.Errorf("%d %s mappings, the kernel allows %d", len(maps), kind, maxLines)
	}
	for i, m := range maps {
		if m.Size == 0 {
			return fmt.Errorf("%s mapping %s: size is 0", kind, m)
		}
		if uint64(m.ContainerID)+uint64(m.Size) > math.MaxUint32 ||
			uint64(m.HostID)+uint64(m.Size) > math.MaxUint32 {
			// 4294967295 is (uid_t)-1, the "no id" value, so it can't be mapped.
			return fmt.Errorf("%s mapping %s: range runs past %d", kind, m, uint32(math.MaxUint32-1))
		}
		for _, o := range maps[:i] {
			if overlaps(m.ContainerID, m.Size, o.ContainerID, o.Size) {
				return fmt.Errorf("%s mappings %s and %s overlap inside the container", kind, o, m)
			}
			if overlaps(m.HostID, m.Size, o.HostID, o.Size) {
				return fmt.Errorf("%s mappings %s and %s overlap on the host", kind, o, m)
			}
		}
	}
	if _, ok := ToHost(maps, 0); !ok {
		return fmt.Errorf("%s mappings must map %s 0 (root) inside the container", kind, kind)
	}
	return nil
}

func overlaps(a, an, b, bn uint32) bool {
	return uint64(a) < uint64(b)+uint64(bn) && uint64(b) < uint64(a)+uint64(an)
}

// ToHost translates a container id to the host id it is stored as.
func ToHost(maps []IDMap, id uint32) (uint32, bool) {
	for _, m := range maps {
		if id >= m.ContainerID && uint64(id) < uint64(m.ContainerID)+uint64(m.Size) {
			return m.HostID + (id - m.ContainerID), true
		}
	}
	return 0, false
}

// ToContainer translates a host id to the id the container sees.
func ToContainer(maps []IDMap, id uint32) (uint32, bool) {
	for _, m := range maps {
		if id >= m.HostID && uint64(id) < uint64(m.HostID)+uint64(m.Size) {
			return m.ContainerID + (id - m.HostID), true
		}
	}
	return 0, false
}

// Root returns the host uid and gid of the container's root.
func (c Config) Root() (uid, gid uint32) {
	uid, _ = ToHost(c.UIDs, 0)
	gid, _ = ToHost(c.GIDs, 0)
	return uid, gid
}

// FileContent is the text written to /proc/<pid>/uid_map or gid_map.
func FileContent(maps []IDMap) string {
	var b strings.Builder
	for _, m := range maps {
		fmt.Fprintf(&b, "%d %d %d\n", m.ContainerID, m.HostID, m.Size)
	}
	return b.String()
}

// hostRanges returns the host id ranges (uids and gids) a config uses.
func (c Config) hostRanges() [][2]uint64 {
	var out [][2]uint64
	for _, maps := range [][]IDMap{c.UIDs, c.GIDs} {
		for _, m := range maps {
			out = append(out, [2]uint64{uint64(m.HostID), uint64(m.HostID) + uint64(m.Size)})
		}
	}
	return out
}

// Auto picks the lowest block of size ids at or above base whose host
// range no existing container uses, for both uids and gids. Two containers
// that shared host ids could signal, ptrace and read each other's files.
func Auto(base, size uint32, existing []Config) (Config, error) {
	if size == 0 {
		return Config{}, errors.New("--userns auto needs a size above 0")
	}
	if base < 1 {
		// Host root must never be inside a container's range.
		return Config{}, errors.New("--userns auto ranges must start above 0")
	}
	var used [][2]uint64
	for _, c := range existing {
		used = append(used, c.hostRanges()...)
	}
	sort.Slice(used, func(i, j int) bool { return used[i][0] < used[j][0] })
	start := uint64(base)
	for _, r := range used {
		if r[1] <= start {
			continue
		}
		if r[0] >= start+uint64(size) {
			break // the gap before r fits
		}
		start = r[1]
	}
	if start+uint64(size) > math.MaxUint32 {
		return Config{}, fmt.Errorf("no free block of %d ids left above %d", size, base)
	}
	m := []IDMap{{ContainerID: 0, HostID: uint32(start), Size: size}}
	return Config{UIDs: m, GIDs: append([]IDMap{}, m...)}, nil
}
