// Package cgroups manages one cgroup v2 directory per container: memory,
// CPU and pids limits, statistics, and killing every process in it.
package cgroups

import (
	"bufio"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/procfs"
)

// DefaultCPUPeriod is the cpu.max period, in microseconds.
const DefaultCPUPeriod = 100_000

// Resources are the limits applied to a container. Zero means unlimited.
type Resources struct {
	MemoryMax int64  `json:"memoryMax,omitempty"` // bytes
	CPUQuota  int64  `json:"cpuQuota,omitempty"`  // microseconds per period
	CPUPeriod uint64 `json:"cpuPeriod,omitempty"` // microseconds; default 100ms
	PidsMax   int64  `json:"pidsMax,omitempty"`
}

// CPUsToQuota converts a fractional CPU count ("--cpus 1.5") to a quota for
// the default period.
func CPUsToQuota(cpus float64) (int64, error) {
	if cpus <= 0 || math.IsNaN(cpus) || math.IsInf(cpus, 0) {
		return 0, fmt.Errorf("invalid CPU count %v", cpus)
	}
	q := int64(math.Round(cpus * DefaultCPUPeriod))
	if q < 1000 {
		return 0, fmt.Errorf("CPU count %v is below the 0.01 minimum", cpus)
	}
	return q, nil
}

// Controllers returns the controllers r needs.
func (r Resources) Controllers() []string {
	var c []string
	if r.CPUQuota > 0 {
		c = append(c, "cpu")
	}
	if r.MemoryMax > 0 {
		c = append(c, "memory")
	}
	if r.PidsMax > 0 {
		c = append(c, "pids")
	}
	return c
}

// Files returns the interface files to write and their values. Swap is
// disabled when a memory limit is set so the limit is a hard one.
func (r Resources) Files() map[string]string {
	f := map[string]string{}
	if r.MemoryMax > 0 {
		f["memory.max"] = strconv.FormatInt(r.MemoryMax, 10)
		f["memory.swap.max"] = "0"
	}
	if r.CPUQuota > 0 {
		period := r.CPUPeriod
		if period == 0 {
			period = DefaultCPUPeriod
		}
		f["cpu.max"] = fmt.Sprintf("%d %d", r.CPUQuota, period)
	}
	if r.PidsMax > 0 {
		f["pids.max"] = strconv.FormatInt(r.PidsMax, 10)
	}
	return f
}

// Validate checks limits against kernel minimums.
func (r Resources) Validate() error {
	if r.MemoryMax < 0 || r.CPUQuota < 0 || r.PidsMax < 0 {
		return errors.New("resource limits must not be negative")
	}
	if r.MemoryMax > 0 && r.MemoryMax < 6<<20 {
		return fmt.Errorf("memory limit %d bytes is below the 6 MiB minimum", r.MemoryMax)
	}
	if r.CPUPeriod != 0 && (r.CPUPeriod < 1000 || r.CPUPeriod > 1_000_000) {
		return fmt.Errorf("cpu period %dus outside 1ms..1s", r.CPUPeriod)
	}
	return nil
}

// FindMount returns the cgroup2 mount point, preferring /sys/fs/cgroup
// (unified hierarchy) over a hybrid-mode /sys/fs/cgroup/unified.
func FindMount(mounts []procfs.Mount) (string, error) {
	var found []string
	for _, m := range mounts {
		if m.FSType == "cgroup2" {
			found = append(found, m.MountPoint)
		}
	}
	if len(found) == 0 {
		return "", errors.New("no cgroup2 filesystem mounted")
	}
	sort.Slice(found, func(i, j int) bool { return len(found[i]) < len(found[j]) })
	for _, p := range found {
		if p == "/sys/fs/cgroup" {
			return p, nil
		}
	}
	return found[0], nil
}

// Manager creates container cgroups under <Mount>/<Parent>.
type Manager struct {
	Mount  string // cgroup2 mount point
	Parent string // directory for all containers, e.g. "mcr"
}

// NewManager locates the cgroup2 mount (or uses mount if not empty).
func NewManager(mount, parent string) (*Manager, error) {
	if mount == "" {
		mounts, err := procfs.Mounts()
		if err != nil {
			return nil, err
		}
		if mount, err = FindMount(mounts); err != nil {
			return nil, err
		}
	}
	if parent == "" {
		parent = "mcr"
	}
	return &Manager{Mount: mount, Parent: parent}, nil
}

// Available returns the controllers enabled for the cgroup2 hierarchy.
func (m *Manager) Available() (map[string]bool, error) {
	b, err := os.ReadFile(filepath.Join(m.Mount, "cgroup.controllers"))
	if err != nil {
		return nil, err
	}
	out := map[string]bool{}
	for _, c := range strings.Fields(string(b)) {
		out[c] = true
	}
	return out, nil
}

// Path is the cgroup directory for container id.
func (m *Manager) Path(id string) string { return filepath.Join(m.Mount, m.Parent, id) }

// Create makes the cgroup for id and applies res. Controllers res needs
// must be available, or Create fails rather than silently not limiting.
func (m *Manager) Create(id string, res Resources) (*Cgroup, error) {
	if err := res.Validate(); err != nil {
		return nil, err
	}
	avail, err := m.Available()
	if err != nil {
		return nil, fmt.Errorf("cgroup v2 at %s: %w", m.Mount, err)
	}
	need := res.Controllers()
	var missing []string
	for _, c := range need {
		if !avail[c] {
			missing = append(missing, c)
		}
	}
	if len(missing) > 0 {
		return nil, fmt.Errorf("cgroup v2 controllers not available at %s: %s (is the host on the unified hierarchy?)", m.Mount, strings.Join(missing, ", "))
	}
	parent := filepath.Join(m.Mount, m.Parent)
	if err := os.MkdirAll(parent, 0o755); err != nil {
		return nil, err
	}
	// Delegate the controllers down: root -> parent -> container.
	enable := []string{}
	for _, c := range []string{"cpu", "memory", "pids"} {
		if avail[c] {
			enable = append(enable, c)
		}
	}
	for _, dir := range []string{m.Mount, parent} {
		if err := enableControllers(dir, enable); err != nil {
			return nil, err
		}
	}
	path := m.Path(id)
	if err := os.Mkdir(path, 0o755); err != nil {
		return nil, fmt.Errorf("create cgroup: %w", err)
	}
	cg := &Cgroup{Path: path}
	for file, val := range res.Files() {
		if err := writeFile(filepath.Join(path, file), val); err != nil {
			if file == "memory.swap.max" && errors.Is(err, os.ErrNotExist) {
				continue // kernel built without swap accounting
			}
			_ = os.Remove(path)
			return nil, fmt.Errorf("set %s=%s: %w", file, val, err)
		}
	}
	return cg, nil
}

// Load returns the existing cgroup for id.
func (m *Manager) Load(id string) *Cgroup { return &Cgroup{Path: m.Path(id)} }

func enableControllers(dir string, ctrls []string) error {
	if len(ctrls) == 0 {
		return nil
	}
	cur, _ := os.ReadFile(filepath.Join(dir, "cgroup.subtree_control"))
	have := map[string]bool{}
	for _, c := range strings.Fields(string(cur)) {
		have[c] = true
	}
	for _, c := range ctrls {
		if have[c] {
			continue
		}
		if err := writeFile(filepath.Join(dir, "cgroup.subtree_control"), "+"+c); err != nil {
			return fmt.Errorf("enable %s controller in %s: %w", c, dir, err)
		}
	}
	return nil
}

func writeFile(path, val string) error {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(val)
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Cgroup is one container's cgroup directory.
type Cgroup struct {
	Path string
}

// OpenFD opens the directory for clone3(CLONE_INTO_CGROUP), so the
// container's first process starts inside its cgroup with no window where
// it runs unlimited.
func (c *Cgroup) OpenFD() (int, error) {
	return unix.Open(c.Path, unix.O_DIRECTORY|unix.O_RDONLY|unix.O_CLOEXEC, 0)
}

// AddProcess moves pid into the cgroup.
func (c *Cgroup) AddProcess(pid int) error {
	return writeFile(filepath.Join(c.Path, "cgroup.procs"), strconv.Itoa(pid))
}

// Procs lists the pids in the cgroup.
func (c *Cgroup) Procs() ([]int, error) {
	b, err := os.ReadFile(filepath.Join(c.Path, "cgroup.procs"))
	if err != nil {
		return nil, err
	}
	var pids []int
	for _, f := range strings.Fields(string(b)) {
		if pid, err := strconv.Atoi(f); err == nil {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

// Stats are a snapshot of the cgroup's usage.
type Stats struct {
	MemoryCurrent int64 `json:"memoryCurrent"`
	MemoryMax     int64 `json:"memoryMax"` // -1 = unlimited
	MemoryPeak    int64 `json:"memoryPeak,omitempty"`
	OOMKills      int64 `json:"oomKills"`
	PidsCurrent   int64 `json:"pidsCurrent"`
	PidsMax       int64 `json:"pidsMax"` // -1 = unlimited
	CPUUsageUsec  int64 `json:"cpuUsageUsec"`
	CPUThrottled  int64 `json:"cpuThrottledUsec"`
}

// Stats reads usage counters; files a controller doesn't provide read as 0.
func (c *Cgroup) Stats() (Stats, error) {
	if _, err := os.Stat(c.Path); err != nil {
		return Stats{}, err
	}
	s := Stats{
		MemoryCurrent: readInt(filepath.Join(c.Path, "memory.current")),
		MemoryMax:     readInt(filepath.Join(c.Path, "memory.max")),
		MemoryPeak:    readInt(filepath.Join(c.Path, "memory.peak")),
		PidsCurrent:   readInt(filepath.Join(c.Path, "pids.current")),
		PidsMax:       readInt(filepath.Join(c.Path, "pids.max")),
	}
	kv := readKV(filepath.Join(c.Path, "memory.events"))
	s.OOMKills = kv["oom_kill"]
	cpu := readKV(filepath.Join(c.Path, "cpu.stat"))
	s.CPUUsageUsec, s.CPUThrottled = cpu["usage_usec"], cpu["throttled_usec"]
	return s, nil
}

// readInt reads a single-value file; "max" is -1 and a missing file is 0.
func readInt(path string) int64 {
	b, err := os.ReadFile(path)
	if err != nil {
		return 0
	}
	s := strings.TrimSpace(string(b))
	if s == "max" {
		return -1
	}
	v, _ := strconv.ParseInt(s, 10, 64)
	return v
}

// readKV reads a flat-keyed file such as memory.events or cpu.stat.
func readKV(path string) map[string]int64 {
	out := map[string]int64{}
	f, err := os.Open(path)
	if err != nil {
		return out
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		k, v, ok := strings.Cut(sc.Text(), " ")
		if !ok {
			continue
		}
		if n, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64); err == nil {
			out[k] = n
		}
	}
	return out
}

// Kill sends SIGKILL to every process in the cgroup: atomically through
// cgroup.kill (Linux 5.14+), or pid by pid on older kernels.
func (c *Cgroup) Kill() error {
	err := writeFile(filepath.Join(c.Path, "cgroup.kill"), "1")
	if err == nil {
		return nil
	}
	pids, perr := c.Procs()
	if perr != nil {
		if errors.Is(perr, os.ErrNotExist) {
			return nil
		}
		return perr
	}
	for _, pid := range pids {
		if err := syscall.Kill(pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
			return err
		}
	}
	return nil
}

// Destroy kills remaining processes, waits for the cgroup to empty and
// removes it. A missing cgroup is not an error.
func (c *Cgroup) Destroy(timeout time.Duration) error {
	if _, err := os.Stat(c.Path); errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err := c.Kill(); err != nil {
		return err
	}
	deadline := time.Now().Add(timeout)
	for {
		err := unix.Rmdir(c.Path)
		if err == nil || errors.Is(err, unix.ENOENT) {
			return nil
		}
		if !errors.Is(err, unix.EBUSY) || time.Now().After(deadline) {
			return fmt.Errorf("remove cgroup %s: %w", c.Path, err)
		}
		time.Sleep(20 * time.Millisecond)
	}
}
