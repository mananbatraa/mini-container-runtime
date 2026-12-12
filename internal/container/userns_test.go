package container

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mananbatraa/mini-container-runtime/internal/image"
	"github.com/mananbatraa/mini-container-runtime/internal/userns"
)

// openRuntime opens a runtime at root without the newRuntime temp dir, so
// tests control the modes of the directories above it.
func openRuntime(t *testing.T, root string) *Runtime {
	t.Helper()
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

// searchableTempDir is a temp dir whose ancestors others may traverse.
func searchableTempDir(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	for d := dir; d != "/" && d != os.TempDir(); d = filepath.Dir(d) {
		if err := os.Chmod(d, 0o711); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func TestCreateWithUserNamespaces(t *testing.T) {
	root := filepath.Join(searchableTempDir(t), "mcr")
	r := openRuntime(t, root)

	a, err := r.Create(CreateOptions{Image: testImage, UserNSAuto: true})
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.Create(CreateOptions{Image: testImage, UserNSAuto: true})
	if err != nil {
		t.Fatal(err)
	}
	if !a.UserNS.Enabled() || a.UserNS.UIDs[0].HostID != userns.AutoBase {
		t.Fatalf("first auto range: %+v", a.UserNS)
	}
	if b.UserNS.UIDs[0].HostID != userns.AutoBase+userns.AutoSize {
		t.Fatalf("second container reuses ids: %+v", b.UserNS)
	}
	loaded, err := r.Containers.Load(a.ID)
	if err != nil || loaded.UserNS.UIDs[0] != a.UserNS.UIDs[0] {
		t.Fatalf("round trip: %+v %v", loaded, err)
	}
	// The remapped root can traverse to its rootfs, but not list anything.
	for _, d := range []string{root, filepath.Join(root, "containers"), r.Containers.Dir(a.ID)} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm()&0o001 == 0 || fi.Mode().Perm()&0o004 != 0 {
			t.Errorf("%s mode %04o: want search-only for others", d, fi.Mode().Perm())
		}
	}
	// A container without a user namespace keeps a private directory.
	plain, err := r.Create(CreateOptions{Image: testImage})
	if err != nil {
		t.Fatal(err)
	}
	if fi, _ := os.Stat(r.Containers.Dir(plain.ID)); fi.Mode().Perm() != 0o700 {
		t.Errorf("plain container dir mode %04o", fi.Mode().Perm())
	}
	// Removing the first frees its block for the next one.
	if err := r.Remove(a, false); err != nil {
		t.Fatal(err)
	}
	c, err := r.Create(CreateOptions{Image: testImage, UserNSAuto: true})
	if err != nil || c.UserNS.UIDs[0].HostID != userns.AutoBase {
		t.Fatalf("freed block not reused: %+v %v", c.UserNS, err)
	}

	explicit := userns.Config{UIDs: []userns.IDMap{{ContainerID: 0, HostID: 200000, Size: 1000}}, GIDs: []userns.IDMap{{ContainerID: 0, HostID: 300000, Size: 1000}}}
	d, err := r.Create(CreateOptions{Image: testImage, UserNS: explicit})
	if err != nil {
		t.Fatal(err)
	}
	if uid, gid := d.UserNS.Root(); uid != 200000 || gid != 300000 {
		t.Errorf("explicit maps: %d %d", uid, gid)
	}

	bad := map[string]CreateOptions{
		"auto and maps": {Image: testImage, UserNSAuto: true, UserNS: explicit},
		"host network":  {Image: testImage, UserNSAuto: true, Network: NetworkHost},
		"no root":       {Image: testImage, UserNS: userns.Config{UIDs: []userns.IDMap{{ContainerID: 1, HostID: 5, Size: 1}}, GIDs: []userns.IDMap{{ContainerID: 0, HostID: 5, Size: 1}}}},
	}
	for name, o := range bad {
		if _, err := r.Create(o); err == nil {
			t.Errorf("%s: Create succeeded", name)
		}
	}
}

func TestUserNamespaceNeedsTraversableAncestors(t *testing.T) {
	closed := filepath.Join(searchableTempDir(t), "closed")
	if err := os.Mkdir(closed, 0o700); err != nil {
		t.Fatal(err)
	}
	r := openRuntime(t, filepath.Join(closed, "mcr"))
	_, err := r.Create(CreateOptions{Image: testImage, UserNSAuto: true})
	if err == nil || !strings.Contains(err.Error(), "chmod o+x "+closed) {
		t.Fatalf("err = %v", err)
	}
	// Nothing was created, and containers without one still work there.
	if all, _ := r.Containers.List(); len(all) != 0 {
		t.Fatalf("left %d containers", len(all))
	}
	if _, err := r.Create(CreateOptions{Image: testImage}); err != nil {
		t.Fatal(err)
	}
}

func TestExecConfigUserNamespace(t *testing.T) {
	c := &Container{Config: Config{UserNS: userns.Config{
		UIDs: []userns.IDMap{{ContainerID: 0, HostID: 1, Size: 1}}, GIDs: []userns.IDMap{{ContainerID: 0, HostID: 1, Size: 1}},
	}}}
	cfg, err := ExecConfig(c, ExecOptions{Args: []string{"sh"}})
	if err != nil || !cfg.UserNamespace {
		t.Fatalf("%+v %v", cfg, err)
	}
	cfg, _ = ExecConfig(&Container{}, ExecOptions{Args: []string{"sh"}})
	if cfg.UserNamespace {
		t.Error("plain container marked as user namespace")
	}
}
