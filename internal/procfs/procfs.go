// Package procfs parses the few /proc files the runtime needs.
package procfs

import (
	"bufio"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
)

// Mount is one line of /proc/self/mountinfo.
type Mount struct {
	MountPoint string
	FSType     string
	Source     string
	Options    string // per-mount options
	SuperOpts  string // per-superblock options
}

// ParseMountInfo parses mountinfo content (see proc(5)).
func ParseMountInfo(r io.Reader) ([]Mount, error) {
	var mounts []Mount
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 64<<10), 1<<20)
	for sc.Scan() {
		line := sc.Text()
		if line == "" {
			continue
		}
		pre, post, ok := strings.Cut(line, " - ")
		if !ok {
			return nil, fmt.Errorf("mountinfo: missing separator in %q", line)
		}
		f := strings.Fields(pre)
		g := strings.Fields(post)
		if len(f) < 6 || len(g) < 2 {
			return nil, fmt.Errorf("mountinfo: short line %q", line)
		}
		m := Mount{MountPoint: unescape(f[4]), Options: f[5], FSType: g[0], Source: unescape(g[1])}
		if len(g) > 2 {
			m.SuperOpts = g[2]
		}
		mounts = append(mounts, m)
	}
	return mounts, sc.Err()
}

// unescape decodes the octal escapes (\040 for space etc.) mountinfo uses.
func unescape(s string) string {
	if !strings.Contains(s, `\`) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) {
			if v, err := strconv.ParseUint(s[i+1:i+4], 8, 8); err == nil {
				b.WriteByte(byte(v))
				i += 3
				continue
			}
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

// Mounts reads /proc/self/mountinfo.
func Mounts() ([]Mount, error) {
	f, err := os.Open("/proc/self/mountinfo")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return ParseMountInfo(f)
}

// IsMountPoint reports whether path is a mount point.
func IsMountPoint(path string) (bool, error) {
	mounts, err := Mounts()
	if err != nil {
		return false, err
	}
	for _, m := range mounts {
		if m.MountPoint == path {
			return true, nil
		}
	}
	return false, nil
}

// ParseStartTime returns field 22 (starttime, in clock ticks since boot)
// of a /proc/<pid>/stat line. The comm field can contain spaces and
// parentheses, so fields are counted after the last ')'.
func ParseStartTime(stat string) (uint64, error) {
	i := strings.LastIndexByte(stat, ')')
	if i < 0 {
		return 0, fmt.Errorf("stat: no comm field")
	}
	f := strings.Fields(stat[i+1:])
	// f[0] is field 3 (state); starttime is field 22 -> f[19].
	if len(f) < 20 {
		return 0, fmt.Errorf("stat: only %d fields after comm", len(f))
	}
	return strconv.ParseUint(f[19], 10, 64)
}

// StartTime returns the start time of pid, used with the pid to detect pid
// reuse.
func StartTime(pid int) (uint64, error) {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return 0, err
	}
	return ParseStartTime(string(b))
}

// Running reports whether pid exists, is the process that started at
// start (not a reused pid), and is not a zombie waiting to be reaped.
func Running(pid int, start uint64) bool {
	if pid <= 0 {
		return false
	}
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/stat", pid))
	if err != nil {
		return false
	}
	s := string(b)
	got, err := ParseStartTime(s)
	if err != nil || got != start {
		return false
	}
	i := strings.LastIndexByte(s, ')')
	return len(s) <= i+2 || (s[i+2] != 'Z' && s[i+2] != 'X')
}
