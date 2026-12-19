package cli

import (
	"bytes"
	"errors"
	"flag"
	"reflect"
	"strings"
	"syscall"
	"testing"
	"text/tabwriter"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/cgroups"
	"github.com/mananbatraa/mini-container-runtime/internal/container"
	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/initproc"
	"github.com/mananbatraa/mini-container-runtime/internal/network"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	rt "github.com/mananbatraa/mini-container-runtime/internal/registry/registrytest"
)

func runCLI(t *testing.T, env map[string]string, args ...string) (string, string, int) {
	t.Helper()
	var out, errOut bytes.Buffer
	if env == nil {
		env = map[string]string{}
	}
	if _, ok := env["MCR_ROOT"]; !ok {
		env["MCR_ROOT"] = t.TempDir()
	}
	code := Main(args, Env{Stdin: strings.NewReader(""), Stdout: &out, Stderr: &errOut, Getenv: func(k string) string { return env[k] }})
	return out.String(), errOut.String(), code
}

func TestUsageAndVersion(t *testing.T) {
	if _, errOut, code := runCLI(t, nil); code != 2 || !strings.Contains(errOut, "Usage: mcr") {
		t.Fatalf("no args: %d %q", code, errOut)
	}
	if out, _, code := runCLI(t, nil, "--help"); code != 0 || !strings.Contains(out, "Commands:") {
		t.Fatalf("--help: %d", code)
	}
	if out, _, code := runCLI(t, nil, "version"); code != 0 || out != "mcr dev\n" {
		t.Fatalf("version: %q", out)
	}
	if _, errOut, code := runCLI(t, nil, "frobnicate"); code != 2 || !strings.Contains(errOut, "unknown command") {
		t.Fatalf("unknown: %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, nil, "--bogus", "ps"); code != 2 {
		t.Fatalf("unknown global flag: %d", code)
	}
	if _, _, code := runCLI(t, nil, "run", "-h"); code != 0 {
		t.Fatalf("run -h: %d", code)
	}
}

func TestPullImagesRmiAgainstTestRegistry(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.Push("team/app", "v1", rt.NewImage(oci.ContainerConfig{Cmd: []string{"/x"}}, rt.Layer(rt.File("x", 0o755, "x"))))
	env := map[string]string{"MCR_ROOT": t.TempDir()}
	ref := reg.Host() + "/team/app:v1"
	out, errOut, code := runCLI(t, env, "pull", ref)
	if code != 0 || !strings.HasPrefix(out, "sha256:") || !strings.Contains(errOut, "1 layers") {
		t.Fatalf("pull: %d %q %q", code, out, errOut)
	}
	out, _, _ = runCLI(t, env, "images")
	if !strings.Contains(out, reg.Host()+"/team/app") || !strings.Contains(out, "v1") || !strings.Contains(out, "linux/") {
		t.Fatalf("images:\n%s", out)
	}
	if out, _, _ := runCLI(t, env, "images", "-q"); len(strings.TrimSpace(out)) != 12 {
		t.Fatalf("images -q: %q", out)
	}
	if out, _, code := runCLI(t, env, "rmi", ref); code != 0 || !strings.Contains(out, "Deleted layer") {
		t.Fatalf("rmi: %d %q", code, out)
	}
	if _, errOut, code := runCLI(t, env, "rmi", ref); code != exitRuntimeError || !strings.Contains(errOut, "not found") {
		t.Fatalf("rmi again: %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, env, "pull", "Bad:Ref:"); code != 2 {
		t.Fatalf("bad ref should be a usage error, got %d", code)
	}
	if _, _, code := runCLI(t, env, "pull", "--platform", "linux", ref); code != 2 {
		t.Fatalf("bad platform should be a usage error, got %d", code)
	}
}

func TestPsOnEmptyStore(t *testing.T) {
	out, _, code := runCLI(t, nil, "ps", "-a")
	if code != 0 || !strings.HasPrefix(out, "CONTAINER ID") {
		t.Fatalf("ps: %d %q", code, out)
	}
	if _, errOut, code := runCLI(t, nil, "rm", "ghost"); code != exitRuntimeError || !strings.Contains(errOut, "no such container") {
		t.Fatalf("rm ghost: %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, nil, "rm"); code != 2 {
		t.Fatalf("rm without args: %d", code)
	}
	if _, _, code := runCLI(t, nil, "kill", "-s", "NOPE", "x"); code != 2 {
		t.Fatalf("bad signal: %d", code)
	}
}

func TestParseRun(t *testing.T) {
	a := &app{env: Env{Stderr: &bytes.Buffer{}, Getenv: func(k string) string {
		if k == "FROM_HOST" {
			return "hostval"
		}
		return ""
	}}}
	o, err := a.parseRun([]string{
		"--name", "web", "-d", "--rm", "-e", "A=1", "-e", "FROM_HOST", "-e", "UNSET_ONE",
		"-m", "256m", "--cpus", "1.5", "--pids-limit", "50", "-v", "/h:/c:ro", "--net", "host",
		"-u", "1000", "-w", "/app", "--hostname", "h1", "--read-only", "--entrypoint", "",
		"alpine:3.20", "sh", "-c", "echo hi",
	})
	if err != nil {
		t.Fatal(err)
	}
	c := o.create
	if c.Name != "web" || !o.detach || !c.AutoRemove || c.ImageRef != "alpine:3.20" || c.Network != "host" ||
		c.User != "1000" || c.Cwd != "/app" || c.Hostname != "h1" || !c.Readonly {
		t.Fatalf("parsed: %+v", o)
	}
	if !reflect.DeepEqual(c.Cmd, []string{"sh", "-c", "echo hi"}) || c.Entrypoint == nil || len(c.Entrypoint) != 0 {
		t.Fatalf("cmd/entrypoint: %q %#v", c.Cmd, c.Entrypoint)
	}
	if !reflect.DeepEqual(c.Env, []string{"A=1", "FROM_HOST=hostval"}) {
		t.Fatalf("env: %v", c.Env)
	}
	if c.Resources.MemoryMax != 256<<20 || c.Resources.CPUQuota != 150_000 || c.Resources.PidsMax != 50 {
		t.Fatalf("resources: %+v", c.Resources)
	}
	if !reflect.DeepEqual(c.Mounts, []initproc.Mount{{Source: "/h", Target: "/c", ReadOnly: true}}) {
		t.Fatalf("mounts: %+v", c.Mounts)
	}

	o, err = a.parseRun([]string{"img"})
	if err != nil || o.create.Entrypoint != nil || o.pull != "missing" {
		t.Fatalf("defaults: %+v %v", o, err)
	}
	o, err = a.parseRun([]string{"--net", "bridge", "-p", "8080:80", "-p", "127.0.0.1:5353:53/udp", "img"})
	if err != nil {
		t.Fatal(err)
	}
	wantPorts := []network.Port{
		{HostPort: 8080, ContainerPort: 80, Proto: "tcp"},
		{HostIP: "127.0.0.1", HostPort: 5353, ContainerPort: 53, Proto: "udp"},
	}
	if o.create.Network != "bridge" || !reflect.DeepEqual(o.create.Ports, wantPorts) {
		t.Fatalf("ports: %+v", o.create)
	}
	// No host port picks one at start; a range expands; -P is recorded.
	o, err = a.parseRun([]string{"--net", "bridge", "-p", "80", "-p", "127.0.0.1::9000-9001", "-P", "img"})
	if err != nil {
		t.Fatal(err)
	}
	wantPorts = []network.Port{
		{ContainerPort: 80, Proto: "tcp"},
		{HostIP: "127.0.0.1", ContainerPort: 9000, Proto: "tcp"},
		{HostIP: "127.0.0.1", ContainerPort: 9001, Proto: "tcp"},
	}
	if !o.create.PublishAll || !reflect.DeepEqual(o.create.Ports, wantPorts) {
		t.Fatalf("open ports: %+v", o.create)
	}
	for _, bad := range [][]string{{}, {"-m", "lots", "img"}, {"--cpus", "-1", "img"}, {"-v", "rel:/c", "img"}, {"--pull", "sometimes", "img"},
		{"-p", "8080:80", "img"}, {"-P", "img"}, {"--net", "bridge", "-p", "8000-8001:80", "img"}} {
		if _, err := a.parseRun(bad); err == nil {
			t.Errorf("parseRun(%v) succeeded", bad)
		}
	}
}

func TestPortCommandErrors(t *testing.T) {
	a := &app{root: t.TempDir()}
	for _, args := range [][]string{{}, {"c", "80", "81"}, {"c", "80/sctp"}, {"c", "1:80"}, {"c", "80-81"}, {"c", "x"}} {
		err := a.port(args)
		var u usageError
		if !errors.As(err, &u) {
			t.Errorf("port %v: %v, want a usage error", args, err)
		}
	}
}

func TestNetworkCommandErrors(t *testing.T) {
	for _, args := range [][]string{{"network"}, {"network", "create"}} {
		var stderr bytes.Buffer
		code := Main(args, Env{Stdout: &bytes.Buffer{}, Stderr: &stderr, Getenv: func(string) string { return "" }})
		if code != 2 {
			t.Errorf("%v exited %d: %s", args, code, stderr.String())
		}
	}
	var stderr bytes.Buffer
	code := Main([]string{"network", "ls"}, Env{Stdout: &bytes.Buffer{}, Stderr: &stderr, Getenv: func(k string) string {
		if k == "MCR_BRIDGE_SUBNET" {
			return "10.1.2.3/16"
		}
		return ""
	}})
	if code != 125 || !strings.Contains(stderr.String(), "host bits set") {
		t.Errorf("bad subnet: %d %s", code, stderr.String())
	}
}

func TestParseVolume(t *testing.T) {
	ok := map[string]initproc.Mount{
		"/a:/b":          {Source: "/a", Target: "/b"},
		"/a:/b:rw":       {Source: "/a", Target: "/b"},
		"/a:/b:ro":       {Source: "/a", Target: "/b", ReadOnly: true},
		"/a:/b:idmap":    {Source: "/a", Target: "/b", IDMap: true},
		"/a:/b:ro,idmap": {Source: "/a", Target: "/b", ReadOnly: true, IDMap: true},
		"/a:/b:idmap,rw": {Source: "/a", Target: "/b", IDMap: true},
	}
	for in, want := range ok {
		got, err := ParseVolume(in)
		if err != nil || got != want {
			t.Errorf("ParseVolume(%q) = %+v, %v", in, got, err)
		}
	}
	for _, bad := range []string{"/a", "/a:/b:xx", "a:/b", "/a:b", "/a:/b:ro:x", "/a:/b:ro,rw", "/a:/b:idmap,idmap", "/a:/b:", "/a:/b:ro,"} {
		if _, err := ParseVolume(bad); err == nil {
			t.Errorf("ParseVolume(%q) succeeded", bad)
		}
	}
}

func TestParseSignalAndPlatform(t *testing.T) {
	for in, want := range map[string]syscall.Signal{"KILL": syscall.SIGKILL, "sigterm": syscall.SIGTERM, "9": syscall.SIGKILL, "HUP": syscall.SIGHUP} {
		if got, err := parseSignal(in); err != nil || got != want {
			t.Errorf("parseSignal(%q) = %v, %v", in, got, err)
		}
	}
	if _, err := parseSignal("FOO"); err == nil {
		t.Fatal("bad signal accepted")
	}
	p, err := parsePlatform("linux/arm64/v8")
	if err != nil || p != (oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"}) {
		t.Fatalf("platform: %+v %v", p, err)
	}
	if p, _ := parsePlatform(""); p != oci.HostPlatform() {
		t.Fatalf("default platform: %+v", p)
	}
}

func TestParseSecurity(t *testing.T) {
	p, err := ParseSecurity(nil, nil, nil, false)
	if err != nil || len(p.Capabilities) != 14 || p.SeccompUnconfined || p.NoNewPrivileges {
		t.Fatalf("defaults: %+v %v", p, err)
	}
	p, err = ParseSecurity([]string{"net_admin, sys_time"}, []string{"ALL"}, []string{"no-new-privileges", "seccomp=unconfined"}, false)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(p.Capabilities, []string{"CAP_NET_ADMIN", "CAP_SYS_TIME"}) || !p.NoNewPrivileges || !p.SeccompUnconfined {
		t.Fatalf("parsed: %+v", p)
	}
	p, err = ParseSecurity(nil, []string{"SYS_ADMIN"}, []string{"no-new-privileges:false"}, true)
	if err != nil || !p.SeccompUnconfined || p.NoNewPrivileges || len(p.Capabilities) != 40 {
		t.Fatalf("privileged minus SYS_ADMIN: %+v %v", p, err)
	}
	for _, bad := range []struct{ add, opts []string }{
		{add: []string{"FLY"}},
		{opts: []string{"seccomp=/etc/profile.json"}},
		{opts: []string{"apparmor=unconfined"}},
		{opts: []string{"no-new-privileges=maybe"}},
	} {
		if _, err := ParseSecurity(bad.add, nil, bad.opts, false); err == nil {
			t.Errorf("ParseSecurity(%v, %v) succeeded", bad.add, bad.opts)
		}
	}
	o, err := (&app{env: Env{Stderr: &bytes.Buffer{}, Getenv: func(string) string { return "" }}}).parseRun(
		[]string{"--cap-drop", "ALL", "--cap-add", "CHOWN", "--security-opt", "no-new-privileges", "img"})
	if err != nil || !reflect.DeepEqual(o.create.Security.Capabilities, []string{"CAP_CHOWN"}) || !o.create.Security.NoNewPrivileges {
		t.Fatalf("run flags: %+v %v", o, err)
	}
}

func TestExecUsageErrors(t *testing.T) {
	for _, args := range [][]string{{"exec"}, {"exec", "ctr"}, {"exec", "--bogus", "ctr", "sh"}} {
		if _, errOut, code := runCLI(t, nil, args...); code != 2 {
			t.Errorf("%v: code %d, stderr %q", args, code, errOut)
		}
	}
	if _, errOut, code := runCLI(t, nil, "exec", "-h"); code != 0 || !strings.Contains(errOut, "Usage: mcr exec") {
		t.Errorf("exec -h: %d %q", code, errOut)
	}
}

func TestParseUserNS(t *testing.T) {
	c, auto, err := ParseUserNS("auto", nil, nil)
	if err != nil || !auto || c.Enabled() {
		t.Fatalf("auto: %+v %v %v", c, auto, err)
	}
	c, auto, err = ParseUserNS("", []string{"0:100000:65536"}, nil)
	if err != nil || auto || len(c.GIDs) != 1 || c.GIDs[0] != c.UIDs[0] {
		t.Fatalf("gidmap defaults to uidmap: %+v %v", c, err)
	}
	c, _, err = ParseUserNS("", []string{"0:100000:1", "1:200000:999"}, []string{"0:5:1000"})
	if err != nil || len(c.UIDs) != 2 || c.GIDs[0].HostID != 5 {
		t.Fatalf("explicit: %+v %v", c, err)
	}
	if c, auto, err = ParseUserNS("host", nil, nil); err != nil || auto || c.Enabled() {
		t.Fatalf("host: %+v %v", c, err)
	}
	bad := []struct {
		mode       string
		uids, gids []string
	}{
		{"auto", []string{"0:1:1"}, nil},
		{"host", []string{"0:1:1"}, nil},
		{"private", nil, nil},
		{"", nil, []string{"0:1:1"}},
		{"", []string{"0:1"}, nil},
		{"", []string{"5:1:1"}, nil},
	}
	for _, b := range bad {
		if _, _, err := ParseUserNS(b.mode, b.uids, b.gids); err == nil {
			t.Errorf("ParseUserNS(%q, %v, %v) succeeded", b.mode, b.uids, b.gids)
		}
	}
	a := &app{env: Env{Stderr: &bytes.Buffer{}, Getenv: func(string) string { return "" }}}
	o, err := a.parseRun([]string{"--uidmap", "0:100000:65536", "--gidmap", "0:200000:65536", "img"})
	if err != nil || o.create.UserNS.GIDs[0].HostID != 200000 || o.create.UserNSAuto {
		t.Fatalf("parseRun: %+v %v", o, err)
	}
	if o, err = a.parseRun([]string{"--userns", "auto", "img"}); err != nil || !o.create.UserNSAuto {
		t.Fatalf("parseRun auto: %+v %v", o, err)
	}
	if _, err := a.parseRun([]string{"--userns", "nope", "img"}); err == nil {
		t.Error("bad --userns accepted")
	}
}

func TestComputeStats(t *testing.T) {
	before := cgroups.Stats{CPUUsageUsec: 1_000_000}
	after := cgroups.Stats{CPUUsageUsec: 1_750_000, MemoryCurrent: 64 << 20, MemoryMax: 256 << 20, PidsCurrent: 3, PidsMax: 50, OOMKills: 1}
	r := ComputeStats(before, after, 500*time.Millisecond)
	// 750 ms of CPU in a 500 ms window = 1.5 CPUs.
	if r.CPUPercent != 150 || r.MemoryPercent != 25 || r.PidsCurrent != 3 || r.PidsMax != 50 || r.OOMKills != 1 {
		t.Fatalf("row: %+v", r)
	}
	// Unlimited memory has no percentage; a counter that went backwards
	// (recreated cgroup) and a zero window give 0 % CPU.
	r = ComputeStats(after, cgroups.Stats{CPUUsageUsec: 10, MemoryMax: -1}, time.Second)
	if r.CPUPercent != 0 || r.MemoryPercent != 0 {
		t.Fatalf("unlimited/backwards: %+v", r)
	}
	if r := ComputeStats(before, after, 0); r.CPUPercent != 0 {
		t.Fatalf("zero window: %+v", r)
	}

	var buf bytes.Buffer
	rows := []StatsRow{
		{ID: "abc", Name: "web", CPUPercent: 12.345, MemoryCurrent: 1 << 20, MemoryMax: 4 << 20, MemoryPercent: 25, PidsCurrent: 2, PidsMax: 10},
		{ID: "def", Name: "db", MemoryCurrent: 2048, MemoryMax: -1, PidsCurrent: 1, PidsMax: -1},
		{ID: "ghi", Name: "nocontrollers", CPUPercent: 99.5},
	}
	if err := formatStats(tabwriter.NewWriter(&buf, 0, 4, 3, ' ', 0), rows); err != nil {
		t.Fatal(err)
	}
	out := buf.String()
	for _, want := range []string{"CPU %", "12.35%", "1.0 MiB / 4.0 MiB", "25.00%", "2 / 10", "2.0 KiB / unlimited"} {
		if !strings.Contains(out, want) {
			t.Errorf("stats table lacks %q:\n%s", want, out)
		}
	}
	// Without the memory/pids controllers usage is unknown, not zero.
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if got := strings.Join(strings.Fields(lines[len(lines)-1]), " "); got != "ghi nocontrollers 99.50% - - - 0" {
		t.Errorf("row without controllers = %q", got)
	}
}

func TestStatsAndPruneCommands(t *testing.T) {
	env := map[string]string{"MCR_CGROUP_ROOT": t.TempDir()}
	if _, _, code := runCLI(t, env, "stats", "--interval", "0s"); code != 2 {
		t.Fatalf("bad interval: %d", code)
	}
	out, _, code := runCLI(t, env, "stats")
	if code != 0 || !strings.HasPrefix(out, "CONTAINER ID") {
		t.Fatalf("stats with nothing running: %d %q", code, out)
	}
	if out, _, code := runCLI(t, env, "stats", "--json"); code != 0 || strings.TrimSpace(out) != "[]" {
		t.Fatalf("stats --json: %d %q", code, out)
	}
	if _, errOut, code := runCLI(t, env, "stats", "ghost"); code != exitRuntimeError || !strings.Contains(errOut, "no such container") {
		t.Fatalf("stats ghost: %d %q", code, errOut)
	}
	if _, _, code := runCLI(t, nil, "prune", "extra"); code != 2 {
		t.Fatalf("prune with an argument: %d", code)
	}
	if out, _, code := runCLI(t, nil, "prune", "-a"); code != 0 || out != "Removed 0 containers, 0 layers\n" {
		t.Fatalf("prune on empty store: %d %q", code, out)
	}
}

func TestPruneRemovesStoppedContainersAndUnusedImages(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.Push("team/used", "v1", rt.NewImage(oci.ContainerConfig{Cmd: []string{"/x"}}, rt.Layer(rt.File("x", 0o755, "x"))))
	reg.Push("team/unused", "v1", rt.NewImage(oci.ContainerConfig{Cmd: []string{"/y"}}, rt.Layer(rt.File("y", 0o755, "y"))))
	root := t.TempDir()
	env := map[string]string{"MCR_ROOT": root}
	for _, name := range []string{"team/used:v1", "team/unused:v1"} {
		if _, errOut, code := runCLI(t, env, "pull", reg.Host()+"/"+name); code != 0 {
			t.Fatalf("pull %s: %s", name, errOut)
		}
	}
	imgs, err := image.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	used, err := imgs.Get(reg.Host() + "/team/used:v1")
	if err != nil {
		t.Fatal(err)
	}
	cs, err := container.OpenStore(root)
	if err != nil {
		t.Fatal(err)
	}
	mk := func(name string, st container.Status) {
		c, err := cs.Create(container.Config{ID: container.NewID(), Name: name, Image: "team/used:v1", ImageID: used.ID, DiffIDs: used.DiffIDs})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := cs.UpdateState(c.ID, func(s *container.State) { s.Status = st }); err != nil {
			t.Fatal(err)
		}
	}
	mk("done", container.Stopped)
	mk("fresh", container.Created) // may be starting: prune leaves it

	out, errOut, code := runCLI(t, env, "prune", "-a")
	if code != 0 {
		t.Fatalf("prune: %d %q", code, errOut)
	}
	if !strings.Contains(out, "Deleted container: ") || !strings.Contains(out, " done\n") || strings.Contains(out, "fresh") ||
		!strings.Contains(out, "team/unused") || strings.Contains(out, "team/used") || !strings.HasSuffix(out, "Removed 1 containers, 1 layers\n") {
		t.Fatalf("prune output:\n%s", out)
	}
	left, _ := cs.List()
	if len(left) != 1 || left[0].Name != "fresh" {
		t.Fatalf("containers left: %v", left)
	}
	list, _ := imgs.List()
	if len(list) != 1 || list[0].ID != used.ID {
		t.Fatalf("images left: %v", list)
	}
}

func TestUnusedImages(t *testing.T) {
	a := &image.Image{ID: "sha256:aa"}
	b := &image.Image{ID: "sha256:bb"}
	got := UnusedImages([]*image.Image{a, b}, []*container.Container{{Config: container.Config{ImageID: "sha256:bb"}}})
	if len(got) != 1 || got[0] != a {
		t.Fatalf("unused = %v", got)
	}
}

func TestParseRunTerminal(t *testing.T) {
	a := &app{env: Env{Stderr: &bytes.Buffer{}, Getenv: func(string) string { return "" }}}
	for _, args := range [][]string{{"-t", "img"}, {"-it", "img"}, {"-ti", "img"}, {"-i", "-t", "img"}, {"--rm", "-it", "-e", "A=1", "img", "sh"}} {
		o, err := a.parseRun(args)
		if err != nil || !o.create.Tty || o.detach {
			t.Errorf("parseRun(%v) = %+v, %v; want a foreground terminal", args, o, err)
		}
	}
	if o, err := a.parseRun([]string{"img", "sh", "-it"}); err != nil || o.create.Tty ||
		!reflect.DeepEqual(o.create.Cmd, []string{"sh", "-it"}) {
		t.Errorf("-it after the image belongs to the command: %+v, %v", o, err)
	}
	for _, args := range [][]string{{"-t", "-d", "img"}, {"-dit", "img"}, {"-dt", "img"}} {
		_, err := a.parseRun(args)
		if err == nil || !strings.Contains(err.Error(), "-t needs a foreground run") {
			t.Errorf("parseRun(%v) err = %v, want -t refused with -d", args, err)
		}
	}
}

func TestExpandShortFlags(t *testing.T) {
	fs := flag.NewFlagSet("x", flag.ContinueOnError)
	fs.Bool("i", false, "")
	fs.Bool("t", false, "")
	fs.Bool("d", false, "")
	fs.Bool("rm", false, "")
	fs.String("e", "", "")
	fs.String("u", "", "")
	for _, tc := range []struct{ in, want []string }{
		{[]string{"-it", "img"}, []string{"-i", "-t", "img"}},
		{[]string{"-dit", "img", "-it"}, []string{"-d", "-i", "-t", "img", "-it"}},
		// A value that looks like a group stays a value.
		{[]string{"-e", "-it", "-ti", "img"}, []string{"-e", "-it", "-t", "-i", "img"}},
		{[]string{"-u", "app", "-it", "c"}, []string{"-u", "app", "-i", "-t", "c"}},
		// Defined multi-letter flags, --double dashes and k=v stay whole.
		{[]string{"-rm", "--it", "-e=x", "img"}, []string{"-rm", "--it", "-e=x", "img"}},
		// A group with a letter that is not a boolean flag is left for
		// Parse to reject.
		{[]string{"-iu", "img"}, []string{"-iu", "img"}},
		{[]string{"--", "-it"}, []string{"--", "-it"}},
		{[]string{"-", "-it"}, []string{"-", "-it"}},
		{nil, []string{}},
	} {
		if got := expandShortFlags(fs, tc.in); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("expandShortFlags(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}
