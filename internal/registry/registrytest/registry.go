// Package registrytest provides an in-memory OCI registry and an image
// builder for tests: no network, no Docker, deterministic content.
package registrytest

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
)

// Registry is an in-memory registry served over httptest.
type Registry struct {
	Server *httptest.Server

	mu        sync.Mutex
	blobs     map[digest.Digest][]byte
	manifests map[string]manifestEntry // "repo|tag" and "repo|digest"

	// RequireToken makes /v2 endpoints answer 401 with a bearer challenge
	// until a token from /token is presented.
	RequireToken bool
	// CorruptBlobs serves these blobs with a flipped byte.
	CorruptBlobs map[digest.Digest]bool
	// FailNext makes the next N requests return 503.
	FailNext atomic.Int32

	Requests     atomic.Int64
	BlobRequests atomic.Int64
	TokenIssued  atomic.Int64
}

type manifestEntry struct {
	mediaType string
	body      []byte
}

const testToken = "registrytest-token"

// New starts a registry; call Close when done.
func New() *Registry {
	r := &Registry{
		blobs:        map[digest.Digest][]byte{},
		manifests:    map[string]manifestEntry{},
		CorruptBlobs: map[digest.Digest]bool{},
	}
	r.Server = httptest.NewServer(http.HandlerFunc(r.serve))
	return r
}

// Close stops the server.
func (r *Registry) Close() { r.Server.Close() }

// Host returns host:port of the server, usable as a reference domain.
func (r *Registry) Host() string { return strings.TrimPrefix(r.Server.URL, "http://") }

// PutBlob stores content and returns its descriptor.
func (r *Registry) PutBlob(mediaType string, b []byte) oci.Descriptor {
	d := digest.FromBytes(b)
	r.mu.Lock()
	r.blobs[d] = b
	r.mu.Unlock()
	return oci.Descriptor{MediaType: mediaType, Digest: d, Size: int64(len(b))}
}

// PutManifest stores a manifest or index under repo by digest and, if tag is
// not empty, by tag.
func (r *Registry) PutManifest(repo, tag, mediaType string, body []byte) digest.Digest {
	d := digest.FromBytes(body)
	r.mu.Lock()
	defer r.mu.Unlock()
	e := manifestEntry{mediaType: mediaType, body: body}
	r.manifests[repo+"|"+string(d)] = e
	if tag != "" {
		r.manifests[repo+"|"+tag] = e
	}
	return d
}

// Push stores img (config, layers, manifest) under repo:tag and returns the
// manifest digest.
func (r *Registry) Push(repo, tag string, img *Image) digest.Digest {
	_, d := r.push(repo, tag, img)
	return d
}

func (r *Registry) push(repo, tag string, img *Image) (oci.Descriptor, digest.Digest) {
	cfgBytes, manifest := img.Build()
	r.PutBlob(oci.MediaTypeImageConfig, cfgBytes)
	for _, l := range img.built {
		r.PutBlob(oci.MediaTypeLayerGzip, l)
	}
	body, _ := json.Marshal(manifest)
	d := r.PutManifest(repo, tag, oci.MediaTypeImageManifest, body)
	return oci.Descriptor{MediaType: oci.MediaTypeImageManifest, Digest: d, Size: int64(len(body))}, d
}

// PushIndex pushes one image per platform and an index over them under
// repo:tag. It returns the index digest.
func (r *Registry) PushIndex(repo, tag string, images map[oci.Platform]*Image) digest.Digest {
	idx := oci.Index{SchemaVersion: 2, MediaType: oci.MediaTypeImageIndex}
	for p, img := range images {
		desc, _ := r.push(repo, "", img)
		pp := p
		desc.Platform = &pp
		idx.Manifests = append(idx.Manifests, desc)
	}
	body, _ := json.Marshal(idx)
	return r.PutManifest(repo, tag, oci.MediaTypeImageIndex, body)
}

func (r *Registry) serve(w http.ResponseWriter, req *http.Request) {
	r.Requests.Add(1)
	if req.URL.Path == "/token" {
		r.TokenIssued.Add(1)
		if !strings.HasPrefix(req.URL.Query().Get("scope"), "repository:") {
			http.Error(w, "bad scope", http.StatusBadRequest)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]string{"token": testToken})
		return
	}
	if r.FailNext.Load() > 0 {
		r.FailNext.Add(-1)
		http.Error(w, "try again", http.StatusServiceUnavailable)
		return
	}
	if !strings.HasPrefix(req.URL.Path, "/v2/") {
		http.NotFound(w, req)
		return
	}
	if r.RequireToken && req.Header.Get("Authorization") != "Bearer "+testToken {
		w.Header().Set("WWW-Authenticate", fmt.Sprintf(`Bearer realm="%s/token",service="registrytest"`, r.Server.URL))
		http.Error(w, "unauthorized", http.StatusUnauthorized)
		return
	}
	path := strings.TrimPrefix(req.URL.Path, "/v2/")
	if path == "" {
		w.WriteHeader(http.StatusOK)
		return
	}
	if i := strings.LastIndex(path, "/manifests/"); i >= 0 {
		repo, id := path[:i], path[i+len("/manifests/"):]
		r.mu.Lock()
		e, ok := r.manifests[repo+"|"+id]
		r.mu.Unlock()
		if !ok {
			http.Error(w, `{"errors":[{"code":"MANIFEST_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		w.Header().Set("Content-Type", e.mediaType)
		w.Header().Set("Docker-Content-Digest", string(digest.FromBytes(e.body)))
		_, _ = w.Write(e.body)
		return
	}
	if i := strings.LastIndex(path, "/blobs/"); i >= 0 {
		r.BlobRequests.Add(1)
		d := digest.Digest(path[i+len("/blobs/"):])
		r.mu.Lock()
		b, ok := r.blobs[d]
		corrupt := r.CorruptBlobs[d]
		r.mu.Unlock()
		if !ok {
			http.Error(w, `{"errors":[{"code":"BLOB_UNKNOWN"}]}`, http.StatusNotFound)
			return
		}
		if corrupt {
			b = append([]byte(nil), b...)
			b[len(b)/2] ^= 0xff
		}
		w.Header().Set("Content-Type", "application/octet-stream")
		_, _ = w.Write(b)
		return
	}
	http.NotFound(w, req)
}

// Entry is one file in a test layer.
type Entry struct {
	Name     string
	Type     byte // tar.TypeReg (default), TypeDir, TypeSymlink, TypeLink, TypeChar...
	Mode     int64
	Body     []byte
	Linkname string
	UID, GID int
}

// File is a regular file entry.
func File(name string, mode int64, body string) Entry {
	return Entry{Name: name, Type: tar.TypeReg, Mode: mode, Body: []byte(body)}
}

// Dir is a directory entry.
func Dir(name string, mode int64) Entry { return Entry{Name: name, Type: tar.TypeDir, Mode: mode} }

// Symlink is a symbolic link entry.
func Symlink(name, target string) Entry {
	return Entry{Name: name, Type: tar.TypeSymlink, Mode: 0o777, Linkname: target}
}

// Hardlink is a hard link entry.
func Hardlink(name, target string) Entry {
	return Entry{Name: name, Type: tar.TypeLink, Mode: 0o644, Linkname: target}
}

// Whiteout deletes path from lower layers (AUFS-style ".wh." marker).
func Whiteout(path string) Entry {
	dir, base := splitPath(path)
	return File(dir+".wh."+base, 0o644, "")
}

// Opaque hides everything lower layers put in dir.
func Opaque(dir string) Entry {
	return File(strings.TrimSuffix(dir, "/")+"/.wh..wh..opq", 0o644, "")
}

func splitPath(p string) (string, string) {
	i := strings.LastIndexByte(p, '/')
	if i < 0 {
		return "", p
	}
	return p[:i+1], p[i+1:]
}

// Layer builds an uncompressed tar from entries.
func Layer(entries ...Entry) []byte {
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	mtime := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	for _, e := range entries {
		typ := e.Type
		if typ == 0 {
			typ = tar.TypeReg
		}
		hdr := &tar.Header{
			Name: e.Name, Typeflag: typ, Mode: e.Mode, Linkname: e.Linkname,
			Uid: e.UID, Gid: e.GID, ModTime: mtime, Format: tar.FormatPAX,
		}
		if typ == tar.TypeReg {
			hdr.Size = int64(len(e.Body))
		}
		if err := tw.WriteHeader(hdr); err != nil {
			panic(err)
		}
		if typ == tar.TypeReg {
			if _, err := tw.Write(e.Body); err != nil {
				panic(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		panic(err)
	}
	return buf.Bytes()
}

// Gzip compresses b.
func Gzip(b []byte) []byte {
	var buf bytes.Buffer
	zw := gzip.NewWriter(&buf)
	_, _ = zw.Write(b)
	_ = zw.Close()
	return buf.Bytes()
}

// Image is a test image under construction.
type Image struct {
	Config   oci.ContainerConfig
	Platform oci.Platform
	Layers   [][]byte // uncompressed tars, bottom first

	built [][]byte
}

// NewImage returns an image for the host platform with the given layers.
func NewImage(cfg oci.ContainerConfig, layers ...[]byte) *Image {
	return &Image{Config: cfg, Platform: oci.HostPlatform(), Layers: layers}
}

// Build returns the config blob and manifest; compressed layers are kept for
// Push.
func (img *Image) Build() ([]byte, oci.Manifest) {
	cfg := oci.ImageConfig{
		Architecture: img.Platform.Architecture, OS: img.Platform.OS, Variant: img.Platform.Variant,
		Config: img.Config, RootFS: oci.RootFS{Type: "layers"},
	}
	m := oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeImageManifest}
	img.built = nil
	for _, l := range img.Layers {
		cfg.RootFS.DiffIDs = append(cfg.RootFS.DiffIDs, digest.FromBytes(l))
		gz := Gzip(l)
		img.built = append(img.built, gz)
		m.Layers = append(m.Layers, oci.Descriptor{MediaType: oci.MediaTypeLayerGzip, Digest: digest.FromBytes(gz), Size: int64(len(gz))})
	}
	cfgBytes, _ := json.Marshal(cfg)
	m.Config = oci.Descriptor{MediaType: oci.MediaTypeImageConfig, Digest: digest.FromBytes(cfgBytes), Size: int64(len(cfgBytes))}
	return cfgBytes, m
}
