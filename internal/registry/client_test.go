package registry

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/reference"
	rt "github.com/mananbatraa/mini-container-runtime/internal/registry/registrytest"
)

func newClient() *Client { return New(Options{Backoff: time.Millisecond}) }

func mustRef(t *testing.T, s string) reference.Reference {
	t.Helper()
	r, err := reference.Parse(s)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func testImage() *rt.Image {
	return rt.NewImage(oci.ContainerConfig{Cmd: []string{"/bin/probe"}},
		rt.Layer(rt.Dir("bin/", 0o755), rt.File("bin/probe", 0o755, "#!probe")),
		rt.Layer(rt.File("etc/marker", 0o644, "layer-2")),
	)
}

func TestResolveManifestAndFetchBlobs(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.RequireToken = true
	want := reg.Push("test/probe", "v1", testImage())

	c := newClient()
	ref := mustRef(t, reg.Host()+"/test/probe:v1")
	res, err := c.Resolve(context.Background(), ref, oci.HostPlatform())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.ManifestDigest != want || len(res.Manifest.Layers) != 2 || res.IndexDigest != "" {
		t.Fatalf("unexpected resolve result: %+v", res)
	}
	cfg, raw, err := c.FetchConfig(context.Background(), ref, res.Manifest.Config)
	if err != nil {
		t.Fatalf("FetchConfig: %v", err)
	}
	if digest.FromBytes(raw) != res.Manifest.Config.Digest || cfg.Config.Cmd[0] != "/bin/probe" || len(cfg.RootFS.DiffIDs) != 2 {
		t.Fatalf("bad config: %+v", cfg)
	}
	var buf bytes.Buffer
	if err := c.FetchBlob(context.Background(), ref, res.Manifest.Layers[0], &buf); err != nil {
		t.Fatalf("FetchBlob: %v", err)
	}
	if int64(buf.Len()) != res.Manifest.Layers[0].Size {
		t.Fatalf("blob size %d", buf.Len())
	}
	// One token for the repository, reused for every later request.
	if n := reg.TokenIssued.Load(); n != 1 {
		t.Fatalf("tokens issued = %d, want 1", n)
	}
}

func TestResolveByDigest(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	d := reg.Push("test/probe", "v1", testImage())
	res, err := newClient().Resolve(context.Background(), mustRef(t, reg.Host()+"/test/probe@"+string(d)), oci.HostPlatform())
	if err != nil || res.ManifestDigest != d {
		t.Fatalf("Resolve by digest: %v %+v", err, res)
	}
}

func TestResolveIndexSelectsPlatform(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	mine := testImage()
	theirs := testImage()
	theirs.Platform = oci.Platform{OS: "linux", Architecture: "s390x"}
	theirs.Config.Cmd = []string{"/wrong"}
	idx := reg.PushIndex("test/multi", "latest", map[oci.Platform]*rt.Image{
		mine.Platform:   mine,
		theirs.Platform: theirs,
	})
	c := newClient()
	ref := mustRef(t, reg.Host()+"/test/multi")
	res, err := c.Resolve(context.Background(), ref, oci.HostPlatform())
	if err != nil {
		t.Fatalf("Resolve: %v", err)
	}
	if res.IndexDigest != idx {
		t.Fatalf("IndexDigest = %s, want %s", res.IndexDigest, idx)
	}
	cfg, _, err := c.FetchConfig(context.Background(), ref, res.Manifest.Config)
	if err != nil || cfg.Config.Cmd[0] != "/bin/probe" {
		t.Fatalf("picked wrong platform: %+v %v", cfg, err)
	}
	_, err = c.Resolve(context.Background(), ref, oci.Platform{OS: "windows", Architecture: "amd64"})
	if err == nil || !strings.Contains(err.Error(), "no manifest for platform windows/amd64") {
		t.Fatalf("want platform error, got %v", err)
	}
}

func TestSelectPlatformVariants(t *testing.T) {
	arm := func(v string) oci.Descriptor {
		return oci.Descriptor{MediaType: oci.MediaTypeImageManifest, Digest: digest.FromBytes([]byte(v)), Platform: &oci.Platform{OS: "linux", Architecture: "arm64", Variant: v}}
	}
	idx := oci.Index{Manifests: []oci.Descriptor{
		{MediaType: oci.MediaTypeImageManifest, Digest: digest.FromBytes([]byte("att")), Platform: &oci.Platform{OS: "unknown", Architecture: "unknown"}},
		arm(""), arm("v8"),
	}}
	d, err := SelectPlatform(idx, oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v8"})
	if err != nil || d.Platform.Variant != "v8" {
		t.Fatalf("want exact variant, got %+v %v", d.Platform, err)
	}
	d, err = SelectPlatform(idx, oci.Platform{OS: "linux", Architecture: "arm64", Variant: "v9"})
	if err != nil || d.Platform.Variant != "" {
		t.Fatalf("want variant-less fallback, got %+v %v", d.Platform, err)
	}
}

func TestBlobDigestMismatchRejected(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.Push("test/probe", "v1", testImage())
	c := newClient()
	ref := mustRef(t, reg.Host()+"/test/probe:v1")
	res, err := c.Resolve(context.Background(), ref, oci.HostPlatform())
	if err != nil {
		t.Fatal(err)
	}
	reg.CorruptBlobs[res.Manifest.Layers[1].Digest] = true
	err = c.FetchBlob(context.Background(), ref, res.Manifest.Layers[1], &bytes.Buffer{})
	if !errors.Is(err, digest.ErrMismatch) {
		t.Fatalf("want digest mismatch, got %v", err)
	}
	// A truncated/oversized descriptor size is also caught.
	desc := res.Manifest.Layers[0]
	desc.Size--
	if err := c.FetchBlob(context.Background(), ref, desc, &bytes.Buffer{}); !errors.Is(err, digest.ErrMismatch) {
		t.Fatalf("want size mismatch, got %v", err)
	}
}

func TestManifestDigestMismatchRejected(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.Push("test/probe", "v1", testImage())
	// Store some other manifest under a digest it doesn't hash to.
	bogus := digest.FromBytes([]byte("something else"))
	body := []byte(`{"schemaVersion":2,"mediaType":"` + oci.MediaTypeImageManifest + `","config":{},"layers":[]}`)
	reg.PutManifest("test/probe", string(bogus), oci.MediaTypeImageManifest, body)
	_, err := newClient().Resolve(context.Background(), mustRef(t, reg.Host()+"/test/probe@"+string(bogus)), oci.HostPlatform())
	if !errors.Is(err, digest.ErrMismatch) {
		t.Fatalf("want mismatch, got %v", err)
	}
}

func TestRetriesTransientErrors(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	reg.Push("test/probe", "v1", testImage())
	reg.FailNext.Store(2)
	if _, err := newClient().Resolve(context.Background(), mustRef(t, reg.Host()+"/test/probe:v1"), oci.HostPlatform()); err != nil {
		t.Fatalf("Resolve after 2 transient failures: %v", err)
	}
	reg.FailNext.Store(10)
	_, err := newClient().Resolve(context.Background(), mustRef(t, reg.Host()+"/test/probe:v1"), oci.HostPlatform())
	if err == nil || !strings.Contains(err.Error(), "503") {
		t.Fatalf("want 503 after retries, got %v", err)
	}
}

func TestNotFound(t *testing.T) {
	reg := rt.New()
	defer reg.Close()
	_, err := newClient().Resolve(context.Background(), mustRef(t, reg.Host()+"/test/missing:v1"), oci.HostPlatform())
	if !errors.Is(err, ErrNotFound) {
		t.Fatalf("want ErrNotFound, got %v", err)
	}
}

func TestHostAndScheme(t *testing.T) {
	c := New(Options{Insecure: []string{"registry.lan:5000"}})
	cases := map[string]string{
		"alpine":                   "https://registry-1.docker.io/v2/library/alpine/manifests/latest",
		"ghcr.io/o/a:1":            "https://ghcr.io/v2/o/a/manifests/1",
		"localhost:5000/a":         "http://localhost:5000/v2/a/manifests/latest",
		"127.0.0.1:9/a":            "http://127.0.0.1:9/v2/a/manifests/latest",
		"registry.lan:5000/team/a": "http://registry.lan:5000/v2/team/a/manifests/latest",
	}
	for in, want := range cases {
		r := mustRef(t, in)
		if got := c.url(r, "manifests", r.Identifier()); got != want {
			t.Errorf("%s: url = %s, want %s", in, got, want)
		}
	}
	m := New(Options{DockerHubMirror: "mirror.gcr.io"})
	if got := m.Host(mustRef(t, "alpine")); got != "mirror.gcr.io" {
		t.Fatalf("mirror host = %s", got)
	}
	if got := m.Host(mustRef(t, "ghcr.io/o/a")); got != "ghcr.io" {
		t.Fatalf("mirror must only apply to docker.io, got %s", got)
	}
}
