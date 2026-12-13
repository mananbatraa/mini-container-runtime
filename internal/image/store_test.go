package image

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/archive"
	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/reference"
	"github.com/mananbatraa/mini-container-runtime/internal/registry"
	rt "github.com/mananbatraa/mini-container-runtime/internal/registry/registrytest"
)

func setup(t *testing.T) (*Store, *registry.Client, *rt.Registry) {
	t.Helper()
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	// Apply mode works without root, so the test runs anywhere.
	s.UnpackOptions = archive.Options{Whiteouts: archive.WhiteoutApply}
	reg := rt.New()
	t.Cleanup(reg.Close)
	return s, registry.New(registry.Options{Backoff: time.Millisecond}), reg
}

var (
	baseLayer = rt.Layer(rt.Dir("bin/", 0o755), rt.File("bin/probe", 0o755, "probe"), rt.File("etc/os-release", 0o644, "ID=test"))
	appLayer  = rt.Layer(rt.File("app/config", 0o644, "v1"))
)

func ref(t *testing.T, reg *rt.Registry, s string) reference.Reference {
	t.Helper()
	r, err := reference.Parse(reg.Host() + "/" + s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestPullStoresLayersAndIndex(t *testing.T) {
	s, c, reg := setup(t)
	cfg := oci.ContainerConfig{Cmd: []string{"/bin/probe"}, Env: []string{"PATH=/bin"}, WorkingDir: "/app"}
	md := reg.Push("test/app", "v1", rt.NewImage(cfg, baseLayer, appLayer))

	var progress bytes.Buffer
	img, err := s.Pull(context.Background(), c, ref(t, reg, "test/app:v1"), oci.HostPlatform(), &progress)
	if err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if img.ManifestDigest != md || len(img.DiffIDs) != 2 || img.Config.WorkingDir != "/app" {
		t.Fatalf("image = %+v", img)
	}
	if img.DiffIDs[0] != digest.FromBytes(baseLayer) {
		t.Fatal("diff IDs not taken from config")
	}
	dirs := s.LayerDirs(img)
	if b, err := os.ReadFile(filepath.Join(dirs[0], "etc/os-release")); err != nil || string(b) != "ID=test" {
		t.Fatalf("base layer content: %q %v", b, err)
	}
	if _, err := os.Stat(filepath.Join(dirs[1], "app/config")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(progress.String(), "2 layers") {
		t.Fatalf("progress = %q", progress.String())
	}
	tmp, _ := os.ReadDir(filepath.Join(s.root, "tmp"))
	if len(tmp) != 0 {
		t.Fatalf("temp files left: %v", tmp)
	}

	for _, name := range []string{reg.Host() + "/test/app:v1", img.ID.Hex()[:8], string(img.ID)} {
		got, err := s.Get(name)
		if err != nil || got.ID != img.ID {
			t.Errorf("Get(%q) = %v, %v", name, got, err)
		}
	}
	if _, err := s.Get(reg.Host() + "/test/app:v2"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing tag: %v", err)
	}
}

func TestSharedLayersDownloadedOnce(t *testing.T) {
	s, c, reg := setup(t)
	reg.Push("test/one", "latest", rt.NewImage(oci.ContainerConfig{}, baseLayer))
	reg.Push("test/two", "latest", rt.NewImage(oci.ContainerConfig{Cmd: []string{"x"}}, baseLayer, appLayer))
	if _, err := s.Pull(context.Background(), c, ref(t, reg, "test/one"), oci.HostPlatform(), nil); err != nil {
		t.Fatal(err)
	}
	before := reg.BlobRequests.Load()
	var progress bytes.Buffer
	if _, err := s.Pull(context.Background(), c, ref(t, reg, "test/two"), oci.HostPlatform(), &progress); err != nil {
		t.Fatal(err)
	}
	// config + the one new layer
	if n := reg.BlobRequests.Load() - before; n != 2 {
		t.Fatalf("blob requests for second pull = %d, want 2", n)
	}
	if !strings.Contains(progress.String(), "already present") {
		t.Fatalf("progress = %q", progress.String())
	}
	imgs, _ := s.List()
	if len(imgs) != 2 {
		t.Fatalf("images = %d", len(imgs))
	}
}

func TestRepullMovesTag(t *testing.T) {
	s, c, reg := setup(t)
	reg.Push("test/app", "latest", rt.NewImage(oci.ContainerConfig{Cmd: []string{"old"}}, baseLayer))
	old, err := s.Pull(context.Background(), c, ref(t, reg, "test/app"), oci.HostPlatform(), nil)
	if err != nil {
		t.Fatal(err)
	}
	reg.Push("test/app", "latest", rt.NewImage(oci.ContainerConfig{Cmd: []string{"new"}}, baseLayer, appLayer))
	cur, err := s.Pull(context.Background(), c, ref(t, reg, "test/app"), oci.HostPlatform(), nil)
	if err != nil {
		t.Fatal(err)
	}
	if cur.ID == old.ID {
		t.Fatal("expected a new image ID")
	}
	imgs, _ := s.List()
	if len(imgs) != 1 || imgs[0].Config.Cmd[0] != "new" {
		t.Fatalf("dangling old image should be dropped from the index: %+v", imgs)
	}
	// Pulling the same image again is idempotent.
	again, err := s.Pull(context.Background(), c, ref(t, reg, "test/app"), oci.HostPlatform(), nil)
	if err != nil || again.ID != cur.ID || len(again.Refs) != 1 {
		t.Fatalf("re-pull: %+v %v", again, err)
	}
}

func TestCorruptLayerLeavesNothingBehind(t *testing.T) {
	s, c, reg := setup(t)
	img := rt.NewImage(oci.ContainerConfig{}, baseLayer)
	_, m := img.Build()
	reg.Push("test/bad", "latest", img)
	reg.CorruptBlobs[m.Layers[0].Digest] = true
	_, err := s.Pull(context.Background(), c, ref(t, reg, "test/bad"), oci.HostPlatform(), nil)
	if !errors.Is(err, digest.ErrMismatch) {
		t.Fatalf("want digest mismatch, got %v", err)
	}
	if s.layerDone(digest.FromBytes(baseLayer)) {
		t.Fatal("corrupt layer recorded as done")
	}
	tmp, _ := os.ReadDir(filepath.Join(s.root, "tmp"))
	imgs, _ := s.List()
	if len(tmp) != 0 || len(imgs) != 0 {
		t.Fatalf("left behind: tmp=%v images=%v", tmp, imgs)
	}
}

func TestDiffIDMismatchRejected(t *testing.T) {
	s, c, reg := setup(t)
	// Hand-build an image whose config lies about the uncompressed digest.
	gz := rt.Gzip(baseLayer)
	layer := reg.PutBlob(oci.MediaTypeLayerGzip, gz)
	cfg := []byte(`{"os":"linux","architecture":"` + oci.HostPlatform().Architecture + `","rootfs":{"type":"layers","diff_ids":["` + string(digest.FromBytes([]byte("lie"))) + `"]}}`)
	cdesc := reg.PutBlob(oci.MediaTypeImageConfig, cfg)
	m := `{"schemaVersion":2,"mediaType":"` + oci.MediaTypeImageManifest + `","config":{"mediaType":"` + oci.MediaTypeImageConfig + `","digest":"` + string(cdesc.Digest) + `","size":` + itoa(cdesc.Size) + `},"layers":[{"mediaType":"` + oci.MediaTypeLayerGzip + `","digest":"` + string(layer.Digest) + `","size":` + itoa(layer.Size) + `}]}`
	reg.PutManifest("test/liar", "latest", oci.MediaTypeImageManifest, []byte(m))
	_, err := s.Pull(context.Background(), c, ref(t, reg, "test/liar"), oci.HostPlatform(), nil)
	if !errors.Is(err, digest.ErrMismatch) || !strings.Contains(err.Error(), "uncompressed") {
		t.Fatalf("want diff ID mismatch, got %v", err)
	}
}

func itoa(n int64) string { return strconv.FormatInt(n, 10) }

func TestConcurrentPullsOfSameImage(t *testing.T) {
	s, c, reg := setup(t)
	reg.Push("test/app", "latest", rt.NewImage(oci.ContainerConfig{}, baseLayer, appLayer))
	var wg sync.WaitGroup
	errs := make(chan error, 4)
	for range 4 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, err := s.Pull(context.Background(), c, ref(t, reg, "test/app"), oci.HostPlatform(), nil)
			errs <- err
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Fatal(err)
		}
	}
	imgs, _ := s.List()
	if len(imgs) != 1 || len(imgs[0].Refs) != 1 {
		t.Fatalf("index after concurrent pulls: %+v", imgs)
	}
}

func TestRemove(t *testing.T) {
	s, c, reg := setup(t)
	reg.Push("test/one", "latest", rt.NewImage(oci.ContainerConfig{}, baseLayer))
	reg.Push("test/two", "latest", rt.NewImage(oci.ContainerConfig{Cmd: []string{"x"}}, baseLayer, appLayer))
	one, _ := s.Pull(context.Background(), c, ref(t, reg, "test/one"), oci.HostPlatform(), nil)
	two, _ := s.Pull(context.Background(), c, ref(t, reg, "test/two"), oci.HostPlatform(), nil)

	removed, err := s.Remove(reg.Host()+"/test/two", nil)
	if err != nil {
		t.Fatal(err)
	}
	// The base layer is still used by test/one.
	if len(removed) != 1 || removed[0] != two.DiffIDs[1] {
		t.Fatalf("removed = %v", removed)
	}
	if !s.layerDone(one.DiffIDs[0]) {
		t.Fatal("shared layer removed")
	}
	// A container still using the base layer keeps it on disk.
	removed, err = s.Remove(one.ID.Hex()[:6], func(d digest.Digest) bool { return d == one.DiffIDs[0] })
	if err != nil || len(removed) != 0 || !s.layerDone(one.DiffIDs[0]) {
		t.Fatalf("in-use layer: removed=%v err=%v", removed, err)
	}
	if imgs, _ := s.List(); len(imgs) != 0 {
		t.Fatalf("images left: %v", imgs)
	}
	if _, err := s.Remove("nothing", nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("remove missing: %v", err)
	}
}

func TestRemoveMultiTagImage(t *testing.T) {
	s, c, reg := setup(t)
	img := rt.NewImage(oci.ContainerConfig{}, baseLayer)
	reg.Push("test/multi", "v1", img)
	reg.Push("test/multi", "v2", img)
	a, _ := s.Pull(context.Background(), c, ref(t, reg, "test/multi:v1"), oci.HostPlatform(), nil)
	b, _ := s.Pull(context.Background(), c, ref(t, reg, "test/multi:v2"), oci.HostPlatform(), nil)
	if a == nil || b == nil || a.ID != b.ID {
		t.Fatalf("same image under two tags: %v %v", a, b)
	}
	// A reference only untags while others remain.
	if removed, err := s.Remove(reg.Host()+"/test/multi:v1", nil); err != nil || len(removed) != 0 {
		t.Fatalf("untag: %v %v", removed, err)
	}
	reg.Push("test/multi", "v3", img)
	if _, err := s.Pull(context.Background(), c, ref(t, reg, "test/multi:v3"), oci.HostPlatform(), nil); err != nil {
		t.Fatal(err)
	}
	// An ID prefix parses as a reference too ("docker.io/library/<hex>"), but
	// must delete the image with all its tags, not untag a ref it lacks.
	removed, err := s.Remove(a.ID.Hex()[:8], nil)
	if err != nil || len(removed) != 1 || s.layerDone(a.DiffIDs[0]) {
		t.Fatalf("remove by ID: removed=%v err=%v", removed, err)
	}
	if imgs, _ := s.List(); len(imgs) != 0 {
		t.Fatalf("images left: %+v", imgs[0])
	}
}

func TestHumanBytes(t *testing.T) {
	for n, want := range map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 3 * 1024 * 1024: "3.0 MiB", 5 << 30: "5.0 GiB"} {
		if got := HumanBytes(n); got != want {
			t.Errorf("HumanBytes(%d) = %q, want %q", n, got, want)
		}
	}
}
