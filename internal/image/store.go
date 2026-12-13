// Package image stores pulled images on disk: verified config blobs, one
// unpacked directory per layer (keyed by its uncompressed diff ID, so layers
// are shared between images) and an index of references.
package image

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mananbatraa/mini-container-runtime/internal/archive"
	"github.com/mananbatraa/mini-container-runtime/internal/digest"
	"github.com/mananbatraa/mini-container-runtime/internal/fsutil"
	"github.com/mananbatraa/mini-container-runtime/internal/oci"
	"github.com/mananbatraa/mini-container-runtime/internal/reference"
	"github.com/mananbatraa/mini-container-runtime/internal/registry"
)

// ErrNotFound is returned when no stored image matches.
var ErrNotFound = errors.New("image not found")

// Image is a pulled image.
type Image struct {
	// ID is the config digest, as with Docker.
	ID             digest.Digest       `json:"id"`
	Refs           []string            `json:"refs"`
	ManifestDigest digest.Digest       `json:"manifestDigest"`
	Platform       oci.Platform        `json:"platform"`
	Config         oci.ContainerConfig `json:"config"`
	DiffIDs        []digest.Digest     `json:"diffIDs"` // bottom layer first
	Size           int64               `json:"size"`    // compressed bytes
	PulledAt       time.Time           `json:"pulledAt"`
}

type index struct {
	Images []*Image `json:"images"`
}

// Store is an on-disk image store rooted at a directory.
type Store struct {
	root string
	// Unpack options; tests running without root turn SameOwner off.
	UnpackOptions archive.Options
	// Concurrency bounds parallel layer downloads (default 3).
	Concurrency int
}

// Open creates the store layout under root if needed.
func Open(root string) (*Store, error) {
	for _, d := range []string{"blobs/sha256", "layers", "tmp"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o700); err != nil {
			return nil, err
		}
	}
	opts := archive.Options{Whiteouts: archive.WhiteoutOverlay, SameOwner: true}
	if os.Geteuid() != 0 {
		opts = archive.Options{Whiteouts: archive.WhiteoutApply}
	}
	return &Store{root: root, UnpackOptions: opts, Concurrency: 3}, nil
}

// LayerDir is the unpacked directory of the layer with diffID.
func (s *Store) LayerDir(diffID digest.Digest) string {
	return filepath.Join(s.root, "layers", diffID.Hex(), "diff")
}

// LayerDirs returns img's layer directories, bottom first.
func (s *Store) LayerDirs(img *Image) []string {
	dirs := make([]string, len(img.DiffIDs))
	for i, d := range img.DiffIDs {
		dirs[i] = s.LayerDir(d)
	}
	return dirs
}

func (s *Store) indexPath() string { return filepath.Join(s.root, "images.json") }

func (s *Store) lock() (*fsutil.Lock, error) { return fsutil.LockFile(filepath.Join(s.root, ".lock")) }

func (s *Store) load() (*index, error) {
	var idx index
	err := fsutil.ReadJSON(s.indexPath(), &idx)
	if errors.Is(err, os.ErrNotExist) {
		return &idx, nil
	}
	return &idx, err
}

// List returns all images, newest first.
func (s *Store) List() ([]*Image, error) {
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	sort.Slice(idx.Images, func(i, j int) bool { return idx.Images[i].PulledAt.After(idx.Images[j].PulledAt) })
	return idx.Images, nil
}

// Get finds an image by reference ("alpine", "alpine:3.20", canonical) or
// by an ID prefix of at least 4 hex characters.
func (s *Store) Get(name string) (*Image, error) {
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	return find(idx, name)
}

func find(idx *index, name string) (*Image, error) {
	if ref, err := reference.Parse(name); err == nil {
		canonical := ref.String()
		for _, img := range idx.Images {
			for _, r := range img.Refs {
				if r == canonical {
					return img, nil
				}
			}
			if ref.Digest != "" && ref.Tag == "" && img.ManifestDigest == ref.Digest {
				return img, nil
			}
		}
	}
	prefix := strings.TrimPrefix(name, digest.Algorithm+":")
	if len(prefix) >= 4 && isHex(prefix) {
		var match *Image
		for _, img := range idx.Images {
			if strings.HasPrefix(img.ID.Hex(), prefix) {
				if match != nil {
					return nil, fmt.Errorf("image ID prefix %q is ambiguous", name)
				}
				match = img
			}
		}
		if match != nil {
			return match, nil
		}
	}
	return nil, fmt.Errorf("%w: %s", ErrNotFound, name)
}

func isHex(s string) bool {
	for _, c := range s {
		if (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}

// Pull downloads ref for platform (unless every layer is already present),
// records it and returns it. Progress lines go to progress if not nil.
func (s *Store) Pull(ctx context.Context, c *registry.Client, ref reference.Reference, platform oci.Platform, progress io.Writer) (*Image, error) {
	if progress == nil {
		progress = io.Discard
	}
	res, err := c.Resolve(ctx, ref, platform)
	if err != nil {
		return nil, err
	}
	cfg, cfgBytes, err := c.FetchConfig(ctx, ref, res.Manifest.Config)
	if err != nil {
		return nil, err
	}
	if cfg.OS != "" && cfg.OS != platform.OS {
		return nil, fmt.Errorf("%s: image is for %s, not %s", ref, cfg.OS, platform.OS)
	}
	if len(cfg.RootFS.DiffIDs) != len(res.Manifest.Layers) {
		return nil, fmt.Errorf("%s: config lists %d diff IDs for %d layers", ref, len(cfg.RootFS.DiffIDs), len(res.Manifest.Layers))
	}
	for i, d := range cfg.RootFS.DiffIDs {
		if err := d.Validate(); err != nil {
			return nil, fmt.Errorf("%s: diff ID %d: %w", ref, i, err)
		}
	}
	if err := fsutil.WriteFileAtomic(filepath.Join(s.root, "blobs/sha256", res.Manifest.Config.Digest.Hex()), cfgBytes, 0o600); err != nil {
		return nil, err
	}
	_, _ = fmt.Fprintf(progress, "%s: resolved to %s (%d layers)\n", ref.Familiar(), res.ManifestDigest.Short(), len(res.Manifest.Layers))

	var size int64
	for _, l := range res.Manifest.Layers {
		size += l.Size
	}
	if err := s.fetchLayers(ctx, c, ref, res.Manifest.Layers, cfg.RootFS.DiffIDs, progress); err != nil {
		return nil, err
	}

	img := &Image{
		ID:             res.Manifest.Config.Digest,
		ManifestDigest: res.ManifestDigest,
		Platform:       oci.Platform{OS: cfg.OS, Architecture: cfg.Architecture, Variant: cfg.Variant},
		Config:         cfg.Config,
		DiffIDs:        cfg.RootFS.DiffIDs,
		Size:           size,
		PulledAt:       time.Now().UTC(),
	}
	return s.record(img, ref.String())
}

// record adds img to the index under refName, moving the reference off any
// image that held it before.
func (s *Store) record(img *Image, refName string) (*Image, error) {
	l, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Unlock() }()
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	var existing *Image
	kept := idx.Images[:0]
	for _, other := range idx.Images {
		other.Refs = without(other.Refs, refName)
		if other.ID == img.ID {
			existing = other
		}
		if len(other.Refs) > 0 || other.ID == img.ID {
			kept = append(kept, other)
		}
	}
	idx.Images = kept
	if existing == nil {
		idx.Images = append(idx.Images, img)
		existing = img
	} else {
		existing.ManifestDigest, existing.PulledAt = img.ManifestDigest, img.PulledAt
	}
	existing.Refs = append(existing.Refs, refName)
	sort.Strings(existing.Refs)
	if err := fsutil.WriteJSON(s.indexPath(), idx, 0o600); err != nil {
		return nil, err
	}
	return existing, nil
}

func without(list []string, s string) []string {
	out := list[:0]
	for _, v := range list {
		if v != s {
			out = append(out, v)
		}
	}
	return out
}

func (s *Store) layerDone(diffID digest.Digest) bool {
	_, err := os.Stat(filepath.Join(s.root, "layers", diffID.Hex(), ".done"))
	return err == nil
}

func (s *Store) fetchLayers(ctx context.Context, c *registry.Client, ref reference.Reference, layers []oci.Descriptor, diffIDs []digest.Digest, progress io.Writer) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	conc := s.Concurrency
	if conc <= 0 {
		conc = 1
	}
	sem := make(chan struct{}, conc)
	var (
		wg       sync.WaitGroup
		mu       sync.Mutex
		firstErr error
	)
	for i, desc := range layers {
		diffID := diffIDs[i]
		if s.layerDone(diffID) {
			_, _ = fmt.Fprintf(progress, "  %s: already present\n", diffID.Short())
			continue
		}
		wg.Add(1)
		go func() {
			defer wg.Done()
			select {
			case sem <- struct{}{}:
			case <-ctx.Done():
				return
			}
			defer func() { <-sem }()
			if err := s.fetchLayer(ctx, c, ref, desc, diffID); err != nil {
				mu.Lock()
				if firstErr == nil {
					firstErr = fmt.Errorf("layer %s: %w", desc.Digest.Short(), err)
					cancel()
				}
				mu.Unlock()
				return
			}
			mu.Lock()
			_, _ = fmt.Fprintf(progress, "  %s: pulled %s\n", diffID.Short(), humanBytes(desc.Size))
			mu.Unlock()
		}()
	}
	wg.Wait()
	return firstErr
}

// fetchLayer downloads a layer blob to a temp file (verifying its digest),
// unpacks it while hashing the uncompressed stream (verifying the diff ID)
// and atomically renames the result into place.
func (s *Store) fetchLayer(ctx context.Context, c *registry.Client, ref reference.Reference, desc oci.Descriptor, diffID digest.Digest) error {
	blob, err := os.CreateTemp(filepath.Join(s.root, "tmp"), "blob-*")
	if err != nil {
		return err
	}
	defer func() { _ = blob.Close(); _ = os.Remove(blob.Name()) }()
	if err := c.FetchBlob(ctx, ref, desc, blob); err != nil {
		return err
	}
	if _, err := blob.Seek(0, io.SeekStart); err != nil {
		return err
	}

	staging, err := os.MkdirTemp(filepath.Join(s.root, "tmp"), "layer-*")
	if err != nil {
		return err
	}
	defer func() { _ = os.RemoveAll(staging) }()
	diffDir := filepath.Join(staging, "diff")
	if err := os.Mkdir(diffDir, 0o755); err != nil {
		return err
	}
	rc, err := archive.Decompress(blob)
	if err != nil {
		return err
	}
	defer func() { _ = rc.Close() }()
	h := sha256.New()
	if _, err := archive.Unpack(io.TeeReader(rc, h), diffDir, s.UnpackOptions); err != nil {
		return err
	}
	// Hash any trailing padding the tar reader did not consume.
	if _, err := io.Copy(h, rc); err != nil {
		return err
	}
	if got := digest.Digest(digest.Algorithm + ":" + hex.EncodeToString(h.Sum(nil))); got != diffID {
		return fmt.Errorf("%w: uncompressed layer is %s, config says %s", digest.ErrMismatch, got, diffID)
	}
	if err := os.WriteFile(filepath.Join(staging, ".done"), nil, 0o600); err != nil {
		return err
	}
	final := filepath.Join(s.root, "layers", diffID.Hex())
	if err := os.Rename(staging, final); err != nil {
		if s.layerDone(diffID) {
			return nil // another pull won the race
		}
		// A leftover partial directory: replace it.
		if rmErr := os.RemoveAll(final); rmErr != nil {
			return err
		}
		return os.Rename(staging, final)
	}
	return nil
}

// Remove drops name (a reference or ID) from the index. A reference only
// untags the image while it has others; an ID deletes the image with all its
// references. Layers no other image uses are removed unless inUse reports
// them as used by a container.
func (s *Store) Remove(name string, inUse func(diffID digest.Digest) bool) ([]digest.Digest, error) {
	l, err := s.lock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Unlock() }()
	idx, err := s.load()
	if err != nil {
		return nil, err
	}
	img, err := find(idx, name)
	if err != nil {
		return nil, err
	}
	// An ID prefix such as "3f2a9c" also parses as a reference, so untag
	// only when the name really is one of the image's references.
	if ref, perr := reference.Parse(name); perr == nil && len(img.Refs) > 1 && slices.Contains(img.Refs, ref.String()) {
		img.Refs = without(img.Refs, ref.String())
		return nil, fsutil.WriteJSON(s.indexPath(), idx, 0o600)
	}
	kept := idx.Images[:0]
	used := map[digest.Digest]bool{}
	for _, other := range idx.Images {
		if other.ID == img.ID {
			continue
		}
		kept = append(kept, other)
		for _, d := range other.DiffIDs {
			used[d] = true
		}
	}
	idx.Images = kept
	if err := fsutil.WriteJSON(s.indexPath(), idx, 0o600); err != nil {
		return nil, err
	}
	var removed []digest.Digest
	for _, d := range img.DiffIDs {
		if used[d] || (inUse != nil && inUse(d)) {
			continue
		}
		if err := os.RemoveAll(filepath.Join(s.root, "layers", d.Hex())); err != nil {
			return removed, err
		}
		removed = append(removed, d)
	}
	_ = os.Remove(filepath.Join(s.root, "blobs/sha256", img.ID.Hex()))
	return removed, nil
}

func humanBytes(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// HumanBytes formats n like "3.4 MiB".
func HumanBytes(n int64) string { return humanBytes(n) }
