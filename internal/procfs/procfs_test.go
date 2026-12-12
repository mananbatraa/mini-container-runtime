package procfs

import (
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

const sample = `22 1 0:21 / /proc rw,nosuid,nodev,noexec,relatime shared:13 - proc proc rw
36 22 0:30 / /sys/fs/cgroup ro,nosuid,nodev,noexec shared:9 - tmpfs tmpfs ro,mode=755
40 36 0:34 / /sys/fs/cgroup/unified rw,nosuid,nodev,noexec,relatime shared:10 - cgroup2 cgroup2 rw,nsdelegate
99 22 0:50 / /var/lib/mcr/containers/abc/rootfs rw,relatime - overlay overlay rw,lowerdir=/a:/b,upperdir=/u,workdir=/w
100 22 8:1 / /mnt/with\040space rw - ext4 /dev/sda1 rw
`

func TestParseMountInfo(t *testing.T) {
	m, err := ParseMountInfo(strings.NewReader(sample))
	if err != nil {
		t.Fatal(err)
	}
	if len(m) != 5 {
		t.Fatalf("got %d mounts", len(m))
	}
	if m[2].FSType != "cgroup2" || m[2].MountPoint != "/sys/fs/cgroup/unified" || m[2].SuperOpts != "rw,nsdelegate" {
		t.Fatalf("cgroup2 line: %+v", m[2])
	}
	if m[3].FSType != "overlay" || !strings.Contains(m[3].SuperOpts, "lowerdir=/a:/b") {
		t.Fatalf("overlay line: %+v", m[3])
	}
	if m[4].MountPoint != "/mnt/with space" {
		t.Fatalf("escape not decoded: %q", m[4].MountPoint)
	}
	if _, err := ParseMountInfo(strings.NewReader("garbage line\n")); err == nil {
		t.Fatal("malformed mountinfo accepted")
	}
}

func TestParseStartTime(t *testing.T) {
	stat := "1234 (evil) name (x)) S 1 1234 1234 0 -1 4194560 100 0 0 0 1 2 0 0 20 0 1 0 987654 1000 100 18446744073709551615"
	got, err := ParseStartTime(stat)
	if err != nil || got != 987654 {
		t.Fatalf("got %d %v", got, err)
	}
	if _, err := ParseStartTime("1 (x) S 1"); err == nil {
		t.Fatal("short stat accepted")
	}
}

func TestSelf(t *testing.T) {
	st, err := StartTime(os.Getpid())
	if err != nil || st == 0 {
		t.Fatalf("StartTime(self) = %d %v", st, err)
	}
	if _, err := Mounts(); err != nil {
		t.Fatal(err)
	}
	ok, err := IsMountPoint("/proc")
	if err != nil || !ok {
		t.Fatalf("/proc should be a mount point: %v %v", ok, err)
	}
}

func TestRunning(t *testing.T) {
	start, err := StartTime(os.Getpid())
	if err != nil {
		t.Fatal(err)
	}
	if !Running(os.Getpid(), start) {
		t.Error("self not running")
	}
	if Running(os.Getpid(), start+1) {
		t.Error("a different start time must not match (pid reuse)")
	}
	if Running(0, 0) || Running(-1, 0) {
		t.Error("pid <= 0 running")
	}
	cmd := exec.Command("true")
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	childStart, err := StartTime(cmd.Process.Pid)
	if err != nil {
		t.Fatal(err)
	}
	// Not waited for, the child turns into a zombie: not running.
	deadline := time.Now().Add(5 * time.Second)
	for Running(cmd.Process.Pid, childStart) {
		if time.Now().After(deadline) {
			t.Fatal("exited child still counts as running")
		}
		time.Sleep(10 * time.Millisecond)
	}
	_ = cmd.Wait()
}
