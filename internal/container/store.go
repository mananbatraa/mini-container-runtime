package container

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/mananbatraa/mini-container-runtime/internal/fsutil"
)

// ErrNotFound is returned when no container matches.
var ErrNotFound = errors.New("no such container")

// Store keeps one directory per container under <root>/containers.
type Store struct {
	dir string
}

// OpenStore creates <root>/containers if needed.
func OpenStore(root string) (*Store, error) {
	dir := filepath.Join(root, "containers")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	return &Store{dir: dir}, nil
}

// Dir is the container's directory.
func (s *Store) Dir(id string) string { return filepath.Join(s.dir, id) }

// Paths of a container's files and directories.
func (s *Store) configPath(id string) string { return filepath.Join(s.Dir(id), "config.json") }
func (s *Store) statePath(id string) string  { return filepath.Join(s.Dir(id), "state.json") }

// LogPath is where a detached container's output goes.
func (s *Store) LogPath(id string) string { return filepath.Join(s.Dir(id), "container.log") }

// RootfsPath is the overlay mount point.
func (s *Store) RootfsPath(id string) string { return filepath.Join(s.Dir(id), "rootfs") }

// UpperPath is the container's writable layer.
func (s *Store) UpperPath(id string) string { return filepath.Join(s.Dir(id), "upper") }

// WorkPath is overlayfs's work directory.
func (s *Store) WorkPath(id string) string { return filepath.Join(s.Dir(id), "work") }

// globalLock serialises creation so names stay unique.
func (s *Store) globalLock() (*fsutil.Lock, error) {
	return fsutil.LockFile(filepath.Join(s.dir, ".lock"))
}

func (s *Store) lock(id string) (*fsutil.Lock, error) {
	return fsutil.LockFile(filepath.Join(s.Dir(id), ".lock"))
}

// Create stores a new container in the Created state. The name must be
// unused.
func (s *Store) Create(cfg Config) (*Container, error) {
	l, err := s.globalLock()
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Unlock() }()
	all, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if c.Name == cfg.Name {
			return nil, fmt.Errorf("container name %q is already in use by %s", cfg.Name, c.ShortID())
		}
	}
	if err := os.Mkdir(s.Dir(cfg.ID), 0o700); err != nil {
		return nil, err
	}
	c := &Container{Config: cfg, State: State{Status: Created}}
	if err := fsutil.WriteJSON(s.configPath(cfg.ID), cfg, 0o600); err != nil {
		_ = os.RemoveAll(s.Dir(cfg.ID))
		return nil, err
	}
	if err := fsutil.WriteJSON(s.statePath(cfg.ID), c.State, 0o600); err != nil {
		_ = os.RemoveAll(s.Dir(cfg.ID))
		return nil, err
	}
	return c, nil
}

// Load reads one container by full ID.
func (s *Store) Load(id string) (*Container, error) {
	c := &Container{}
	if err := fsutil.ReadJSON(s.configPath(id), &c.Config); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("%w: %s", ErrNotFound, id)
		}
		return nil, err
	}
	if err := fsutil.ReadJSON(s.statePath(id), &c.State); err != nil {
		return nil, err
	}
	return c, nil
}

// UpdateState applies fn to the stored state under the container's lock.
func (s *Store) UpdateState(id string, fn func(*State)) (State, error) {
	l, err := s.lock(id)
	if err != nil {
		return State{}, err
	}
	defer func() { _ = l.Unlock() }()
	var st State
	if err := fsutil.ReadJSON(s.statePath(id), &st); err != nil {
		return State{}, err
	}
	fn(&st)
	return st, fsutil.WriteJSON(s.statePath(id), st, 0o600)
}

// List returns all containers, newest first. Half-created directories
// (no config yet) are skipped.
func (s *Store) List() ([]*Container, error) {
	entries, err := os.ReadDir(s.dir)
	if err != nil {
		return nil, err
	}
	var out []*Container
	for _, e := range entries {
		if !e.IsDir() {
			continue
		}
		c, err := s.Load(e.Name())
		if err != nil {
			continue
		}
		out = append(out, c)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt.After(out[j].CreatedAt) })
	return out, nil
}

// Find resolves a full ID, a name or a unique ID prefix.
func (s *Store) Find(ref string) (*Container, error) {
	if ref == "" {
		return nil, fmt.Errorf("%w: empty reference", ErrNotFound)
	}
	all, err := s.List()
	if err != nil {
		return nil, err
	}
	for _, c := range all {
		if c.ID == ref || c.Name == ref {
			return c, nil
		}
	}
	var match *Container
	for _, c := range all {
		if strings.HasPrefix(c.ID, ref) {
			if match != nil {
				return nil, fmt.Errorf("container ID prefix %q is ambiguous", ref)
			}
			match = c
		}
	}
	if match == nil {
		return nil, fmt.Errorf("%w: %s", ErrNotFound, ref)
	}
	return match, nil
}

// Delete removes the container's directory.
func (s *Store) Delete(id string) error { return os.RemoveAll(s.Dir(id)) }
