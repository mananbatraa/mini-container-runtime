package container

import (
	"errors"
	"net"
	"os"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"time"

	"golang.org/x/sys/unix"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
	netpkg "github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/security"
)

func TestMergeArgs(t *testing.T) {
	ep := []string{"/entry"}
	cmd := []string{"default", "args"}
	cases := []struct {
		name               string
		userEntry, userCmd []string
		want               []string
	}{
		{"image defaults", nil, nil, []string{"/entry", "default", "args"}},
		{"user cmd replaces cmd", nil, []string{"x"}, []string{"/entry", "x"}},
		{"user entrypoint drops image cmd", []string{"/other"}, nil, []string{"/other"}},
		{"both", []string{"/other"}, []string{"y"}, []string{"/other", "y"}},
		{"empty entrypoint clears it", []string{}, []string{"/bin/sh"}, []string{"/bin/sh"}},
	}
	for _, c := range cases {
		if got := MergeArgs(ep, cmd, c.userEntry, c.userCmd); !reflect.DeepEqual(got, c.want) {
			t.Errorf("%s: got %v, want %v", c.name, got, c.want)
		}
	}
}

func TestMergeEnv(t *testing.T) {
	got := MergeEnv([]string{"PATH=/bin", "A=1", "B=2"}, []string{"A=override", "C=3", "EMPTY="})
	want := []string{"PATH=/bin", "A=override", "B=2", "C=3", "EMPTY="}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v", got)
	}
}

func TestNamesAndIDs(t *testing.T) {
	id := NewID()
	if len(id) != 64 || NewID() == id {
		t.Fatalf("bad id %q", id)
	}
	for range 20 {
		n := RandomName()
		if err := ValidateName(n); err != nil || !strings.Contains(n, "_") {
			t.Fatalf("RandomName %q: %v", n, err)
		}
	}
	for _, bad := range []string{"", "-x", "a b", "a/b", strings.Repeat("a", 65)} {
		if ValidateName(bad) == nil {
			t.Errorf("ValidateName(%q) accepted", bad)
		}
	}
}

func TestExitCode(t *testing.T) {
	// WaitStatus encoding: exit code in bits 8-15, signal in the low 7 bits.
	if got := ExitCode(syscall.WaitStatus(7 << 8)); got != 7 {
		t.Fatalf("exit 7 -> %d", got)
	}
	if got := ExitCode(syscall.WaitStatus(syscall.SIGKILL)); got != 137 {
		t.Fatalf("SIGKILL -> %d", got)
	}
}

func newRuntime(t *testing.T) *Runtime {
	t.Helper()
	root := t.TempDir()
	imgs, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	cs, err := OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	return &Runtime{Images: imgs, Containers: cs}
}

var testImage = &image.Image{
	ID: digestT("sha256:" + strings.Repeat("ab", 32)),
	Config: oci.ContainerConfig{
		Env: []string{"PATH=/bin"}, Cmd: []string{"/bin/app"}, WorkingDir: "/srv", User: "app",
	},
	DiffIDs: nil,
}

func TestCreateAppliesImageDefaults(t *testing.T) {
	r := newRuntime(t)
	c, err := r.Create(CreateOptions{Image: testImage, ImageRef: "app", Env: []string{"X=1"}})
	if err != nil {
		t.Fatal(err)
	}
	if c.State.Status != Created || c.Network != NetworkNone || c.Cwd != "/srv" || c.User != "app" || c.Hostname != c.ID[:12] {
		t.Fatalf("defaults not applied: %+v", c)
	}
	if !reflect.DeepEqual(c.Args, []string{"/bin/app"}) || !reflect.DeepEqual(c.Env, []string{"PATH=/bin", "X=1"}) {
		t.Fatalf("args/env: %v %v", c.Args, c.Env)
	}
	loaded, err := r.Containers.Load(c.ID)
	if err != nil || loaded.Name != c.Name || !loaded.CreatedAt.Equal(c.CreatedAt) {
		t.Fatalf("round trip: %+v %v", loaded, err)
	}
}

func TestCreateValidation(t *testing.T) {
	r := newRuntime(t)
	noCmd := &image.Image{ID: testImage.ID}
	cases := map[string]CreateOptions{
		"no image":          {},
		"no command":        {Image: noCmd},
		"bad network":       {Image: testImage, Network: "bridge0"},
		"bad name":          {Image: testImage, Name: "no spaces"},
		"relative cwd":      {Image: testImage, Cwd: "rel"},
		"relative mount":    {Image: testImage, Mounts: []initprocMount{{Source: "rel", Target: "/x"}}},
		"idmap w/o userns":  {Image: testImage, Mounts: []initprocMount{{Source: "/a", Target: "/x", IDMap: true}}},
		"preset tree fd":    {Image: testImage, UserNSAuto: true, Mounts: []initprocMount{{Source: "/a", Target: "/x", IDMap: true, TreeFD: 5}}},
		"limits w/o cgroup": {Image: testImage, Resources: cgroups.Resources{PidsMax: 5}},
		"tiny memory":       {Image: testImage, Resources: cgroups.Resources{MemoryMax: 1024}},
		"ports w/o bridge":  {Image: testImage, Ports: []netpkg.Port{{HostPort: 80, ContainerPort: 80, Proto: "tcp"}}},
		"-P w/o bridge":     {Image: testImage, PublishAll: true},
		"conflicting ports": {Image: testImage, Network: NetworkBridge, Ports: []netpkg.Port{
			{HostPort: 80, ContainerPort: 80, Proto: "tcp"}, {HostIP: "127.0.0.1", HostPort: 80, ContainerPort: 81, Proto: "tcp"},
		}},
	}
	for name, o := range cases {
		if _, err := r.Create(o); err == nil {
			t.Errorf("%s: Create succeeded", name)
		}
	}
}

func TestCreateBridgeKeepsPorts(t *testing.T) {
	r := newRuntime(t)
	ports := []netpkg.Port{{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}}
	c, err := r.Create(CreateOptions{Image: testImage, Network: NetworkBridge, Ports: ports})
	if err != nil {
		t.Fatal(err)
	}
	loaded, err := r.Containers.Load(c.ID)
	if err != nil || loaded.Network != NetworkBridge || !reflect.DeepEqual(loaded.Ports, ports) {
		t.Fatalf("loaded %+v, %v", loaded, err)
	}
	if f := cloneFlags(loaded, false); f&unix.CLONE_NEWNET == 0 {
		t.Error("bridge containers need their own network namespace")
	}
	// Without a manager (no valid bridge config) starting fails cleanly.
	if _, _, err := r.attachNetwork(loaded, 1, 0); err == nil {
		t.Error("attach without a manager succeeded")
	}
}

func TestCreatePublishAll(t *testing.T) {
	r := newRuntime(t)
	img := *testImage
	img.Config.ExposedPorts = map[string]struct{}{"80/tcp": {}, "443/tcp": {}, "53/udp": {}}
	// -p 8080:80 keeps its host port; the other exposed ports get a host
	// port at start, in a stable order.
	fixed := netpkg.Port{HostPort: 8080, ContainerPort: 80, Proto: "tcp"}
	c, err := r.Create(CreateOptions{Image: &img, Network: NetworkBridge, PublishAll: true, Ports: []netpkg.Port{fixed}})
	if err != nil {
		t.Fatal(err)
	}
	want := []netpkg.Port{fixed, {ContainerPort: 443, Proto: "tcp"}, {ContainerPort: 53, Proto: "udp"}}
	if !reflect.DeepEqual(c.Ports, want) {
		t.Fatalf("ports %+v, want %+v", c.Ports, want)
	}
	// Not running: the configured mappings.
	if got := PublishedPorts(c); !reflect.DeepEqual(got, want) {
		t.Errorf("PublishedPorts (created) = %+v", got)
	}
	// Running on the bridge: the mappings as published, host ports picked.
	assigned := []netpkg.Port{fixed, {HostPort: 32768, ContainerPort: 443, Proto: "tcp"}, {HostPort: 32769, ContainerPort: 53, Proto: "udp"}}
	c.State = State{Status: Running, Pid: os.Getpid(), PidStart: startTime(t, os.Getpid()),
		Network: &netpkg.Attachment{Ports: assigned}}
	if got := PublishedPorts(c); !reflect.DeepEqual(got, assigned) {
		t.Errorf("PublishedPorts (running) = %+v", got)
	}
	// An image without EXPOSE: -P adds nothing.
	c, err = r.Create(CreateOptions{Image: testImage, Network: NetworkBridge, PublishAll: true})
	if err != nil || len(c.Ports) != 0 {
		t.Fatalf("no exposed ports: %+v, %v", c, err)
	}
	img.Config.ExposedPorts = map[string]struct{}{"http": {}}
	if _, err := r.Create(CreateOptions{Image: &img, Network: NetworkBridge, PublishAll: true}); err == nil {
		t.Error("a malformed exposed port was accepted")
	}
}

func TestNetworkFilesBelongToTheContainersRoot(t *testing.T) {
	r := newRuntime(t)
	c, err := r.Create(CreateOptions{Image: testImage, Network: NetworkBridge, Hostname: "web"})
	if err != nil {
		t.Fatal(err)
	}
	old := readHostFile
	readHostFile = func(string) ([]byte, error) { return []byte("nameserver 127.0.0.53\nsearch lan\n"), nil }
	t.Cleanup(func() { readHostFile = old })
	mounts, err := r.writeNetworkFiles(c, net.ParseIP("10.88.0.9"))
	if err != nil {
		t.Fatal(err)
	}
	if len(mounts) != 2 || mounts[0].Target != "/etc/resolv.conf" || mounts[1].Target != "/etc/hosts" || mounts[0].ReadOnly {
		t.Fatalf("mounts %+v", mounts)
	}
	resolv, _ := os.ReadFile(mounts[0].Source)
	if string(resolv) != "search lan\nnameserver 8.8.8.8\nnameserver 8.8.4.4\n" {
		t.Errorf("resolv.conf %q", resolv)
	}
	hosts, _ := os.ReadFile(mounts[1].Source)
	if !strings.HasSuffix(string(hosts), "10.88.0.9\tweb\n") {
		t.Errorf("hosts %q", hosts)
	}
}

func TestStoreFindAndNames(t *testing.T) {
	r := newRuntime(t)
	a, err := r.Create(CreateOptions{Image: testImage, Name: "alpha"})
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(time.Millisecond)
	b, err := r.Create(CreateOptions{Image: testImage, Name: "beta"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := r.Create(CreateOptions{Image: testImage, Name: "alpha"}); err == nil || !strings.Contains(err.Error(), "already in use") {
		t.Fatalf("duplicate name: %v", err)
	}
	for ref, want := range map[string]string{"alpha": a.ID, a.ID: a.ID, b.ID[:10]: b.ID, "beta": b.ID} {
		got, err := r.Containers.Find(ref)
		if err != nil || got.ID != want {
			t.Errorf("Find(%q) = %v, %v", ref, got, err)
		}
	}
	if _, err := r.Containers.Find("nope"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find missing: %v", err)
	}
	if _, err := r.Containers.Find(""); !errors.Is(err, ErrNotFound) {
		t.Fatalf("Find empty: %v", err)
	}
	list, _ := r.Containers.List()
	if len(list) != 2 || list[0].ID != b.ID {
		t.Fatalf("List should be newest first: %v", list)
	}
	// A half-created directory is ignored.
	if err := os.Mkdir(r.Containers.Dir("partial"), 0o700); err != nil {
		t.Fatal(err)
	}
	if list, _ := r.Containers.List(); len(list) != 2 {
		t.Fatalf("partial dir listed: %d", len(list))
	}
}

func TestStateAndDisplayStatus(t *testing.T) {
	r := newRuntime(t)
	c, _ := r.Create(CreateOptions{Image: testImage})
	if DisplayStatus(c) != Created {
		t.Fatal("new container should be created")
	}
	// Pretend this test process is the container: alive with matching start time.
	self := os.Getpid()
	st, err := r.Containers.UpdateState(c.ID, func(s *State) {
		s.Status, s.Pid = Running, self
	})
	if err != nil {
		t.Fatal(err)
	}
	c.State = st
	if Alive(c) {
		t.Fatal("pid without the right start time must not count as alive (pid reuse)")
	}
	c.State.PidStart = startTime(t, self)
	if !Alive(c) || DisplayStatus(c) != Running {
		t.Fatal("should be alive")
	}
	c.State.Pid = 1 << 22 // no such pid
	if Alive(c) || DisplayStatus(c) != Stopped {
		t.Fatal("dead pid shown as running")
	}
}

func TestRemoveStoppedContainer(t *testing.T) {
	r := newRuntime(t)
	c, _ := r.Create(CreateOptions{Image: testImage})
	if err := r.Remove(c, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(r.Containers.Dir(c.ID)); !os.IsNotExist(err) {
		t.Fatal("dir remains")
	}
	if err := r.Signal(c, syscall.SIGTERM); err == nil || !strings.Contains(err.Error(), "not running") {
		t.Fatalf("signal to a stopped container: %v", err)
	}
}

func TestLayerInUse(t *testing.T) {
	r := newRuntime(t)
	img := *testImage
	img.DiffIDs = []digestT{digestT("sha256:" + strings.Repeat("01", 32))}
	if _, err := r.Create(CreateOptions{Image: &img}); err != nil {
		t.Fatal(err)
	}
	if !r.LayerInUse(img.DiffIDs[0]) || r.LayerInUse(digestT("sha256:"+strings.Repeat("02", 32))) {
		t.Fatal("LayerInUse wrong")
	}
}

func TestExecConfig(t *testing.T) {
	c := &Container{
		Config: Config{
			Name: "web", Env: []string{"PATH=/bin", "A=1"}, Cwd: "/app", User: "app", Hostname: "h",
			Security: security.Profile{Capabilities: []string{"CAP_KILL"}, NoNewPrivileges: true},
		},
		State: State{Status: Running, Pid: 42, PidStart: 99},
	}
	cfg, err := ExecConfig(c, ExecOptions{Args: []string{"sh"}, Env: []string{"A=2", "B=3"}})
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Pid != 42 || cfg.PidStart != 99 || cfg.Cwd != "/app" || cfg.User != "app" || cfg.Hostname != "h" {
		t.Fatalf("defaults from the container: %+v", cfg)
	}
	if strings.Join(cfg.Env, " ") != "PATH=/bin A=2 B=3" {
		t.Fatalf("env: %v", cfg.Env)
	}
	if !cfg.Security.NoNewPrivileges || len(cfg.Security.Capabilities) != 1 {
		t.Fatalf("exec must inherit the container's security profile: %+v", cfg.Security)
	}
	cfg, err = ExecConfig(c, ExecOptions{Args: []string{"id"}, Cwd: "/tmp", User: "0"})
	if err != nil || cfg.Cwd != "/tmp" || cfg.User != "0" {
		t.Fatalf("overrides: %+v %v", cfg, err)
	}
	if _, err := ExecConfig(c, ExecOptions{}); err == nil {
		t.Error("empty command accepted")
	}
	if _, err := ExecConfig(c, ExecOptions{Args: []string{"x"}, Cwd: "rel"}); err == nil {
		t.Error("relative cwd accepted")
	}
}
