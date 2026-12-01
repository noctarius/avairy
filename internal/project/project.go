// Package project is the registry of the projects one avairy core runs in parallel (see
// PROPOSAL-MULTI-PROJECT.md). A project owns its own canonical workspace, git repo, task board,
// blackboard and journal; agents are shared across projects and run one session per project.
//
// The registry persists each project's metadata as <stateDir>/projects/<id>/project.json, next to
// that project's own state (journal segments, snapshot, hub, index). Core-global state — the CA,
// join bundles, server log — stays directly under <stateDir>.
package project

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"sync"
	"time"
)

// DefaultID is the project every core has: an existing single-project state dir migrates into it,
// and commands that don't name a project act on it.
const DefaultID = "default"

// dirName is the subdirectory of the state dir holding one directory per project.
const dirName = "projects"

// metaFile is the per-project metadata file name.
const metaFile = "project.json"

var (
	// ErrNotFound is returned when the named project doesn't exist.
	ErrNotFound = errors.New("project not found")
	// ErrExists is returned when creating a project whose id is already taken.
	ErrExists = errors.New("project already exists")
	// ErrInvalidID is returned for an id that isn't a lowercase slug.
	ErrInvalidID = errors.New("invalid project id: use lowercase letters, digits and dashes (1-63 chars, not starting with a dash)")
	// ErrArchived is returned when an operation needs an active project but it's archived.
	ErrArchived = errors.New("project is archived")
	// ErrNotArchived is returned when deleting a project that hasn't been archived first.
	ErrNotArchived = errors.New("project must be archived before it can be deleted")
	// ErrDefault is returned when trying to archive or delete the default project.
	ErrDefault = errors.New("the default project cannot be archived or deleted")
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether id is a usable project id. Ids are immutable: they appear in state-dir
// paths, journal records, MCP URLs and node directories.
func ValidID(id string) bool {
	return idPattern.MatchString(id)
}

// Meta is a project's persisted metadata. ID and Workspace are fixed at creation; the rest is
// editable.
type Meta struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`        // human-readable display name
	Description string `json:"description,omitempty"` // brief handed to the project's sessions
	// Workspace is the operator's project dir: seeded into the canonical hub, synced both ways, and
	// (when it's a git repo) the canonical repo. Empty = no seed dir.
	Workspace  string     `json:"workspace,omitempty"`
	Created    time.Time  `json:"created"`
	Archived   bool       `json:"archived,omitempty"`
	ArchivedAt *time.Time `json:"archived_at,omitempty"`
}

// DisplayName is the name to show for the project: its Name, else its id.
func (m Meta) DisplayName() string {
	if m.Name != "" {
		return m.Name
	}
	return m.ID
}

// Store is the on-disk project registry. It is safe for concurrent use.
type Store struct {
	root string // <stateDir>/projects

	mu   sync.Mutex
	meta map[string]Meta
	now  func() time.Time
}

// Open loads the registry under stateDir, migrating a legacy single-project layout into the default
// project and making sure the default project exists.
func Open(stateDir string) (*Store, error) {
	s := &Store{root: filepath.Join(stateDir, dirName), meta: map[string]Meta{}, now: time.Now}
	if err := os.MkdirAll(s.root, 0o700); err != nil {
		return nil, err
	}
	if err := migrateLegacy(stateDir, s.Dir(DefaultID)); err != nil {
		return nil, fmt.Errorf("migrate legacy state into project %q: %w", DefaultID, err)
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	if _, ok := s.meta[DefaultID]; !ok {
		if _, err := s.Create(Meta{ID: DefaultID}); err != nil {
			return nil, err
		}
	}
	return s, nil
}

// Dir is the directory holding project id's state (journal, snapshot, hub, index, project.json).
func (s *Store) Dir(id string) string {
	return filepath.Join(s.root, id)
}

func (s *Store) load() error {
	entries, err := os.ReadDir(s.root)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.root, e.Name(), metaFile))
		if errors.Is(err, os.ErrNotExist) {
			continue // a dir without metadata isn't a project (e.g. a half-finished delete)
		}
		if err != nil {
			return err
		}
		var m Meta
		if err := json.Unmarshal(raw, &m); err != nil {
			return fmt.Errorf("project %s: %w", e.Name(), err)
		}
		m.ID = e.Name() // the directory name is authoritative
		s.meta[m.ID] = m
	}
	return nil
}

// List returns all projects (active and archived), sorted by id with the default project first.
func (s *Store) List() []Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Meta, 0, len(s.meta))
	for _, m := range s.meta {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
		if (out[i].ID == DefaultID) != (out[j].ID == DefaultID) {
			return out[i].ID == DefaultID
		}
		return out[i].ID < out[j].ID
	})
	return out
}

// Get returns project id's metadata.
func (s *Store) Get(id string) (Meta, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.meta[id]
	return m, ok
}

// Create registers a new project. Created is stamped; Archived is ignored.
func (s *Store) Create(m Meta) (Meta, error) {
	if !ValidID(m.ID) {
		return Meta{}, ErrInvalidID
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.meta[m.ID]; ok {
		return Meta{}, fmt.Errorf("%w: %s", ErrExists, m.ID)
	}
	m.Created = s.now().UTC()
	m.Archived, m.ArchivedAt = false, nil
	if err := os.MkdirAll(s.Dir(m.ID), 0o700); err != nil {
		return Meta{}, err
	}
	if err := s.save(m); err != nil {
		return Meta{}, err
	}
	s.meta[m.ID] = m
	return m, nil
}

// Patch is an edit of a project's mutable metadata; nil fields are left unchanged.
type Patch struct {
	Name        *string `json:"name,omitempty"`
	Description *string `json:"description,omitempty"`
}

// Update applies p to project id and returns the result. Archived projects are read-only.
func (s *Store) Update(id string, p Patch) (Meta, error) {
	return s.mutate(id, func(m *Meta) error {
		if m.Archived {
			return ErrArchived
		}
		if p.Name != nil {
			m.Name = *p.Name
		}
		if p.Description != nil {
			m.Description = *p.Description
		}
		return nil
	})
}

// SetWorkspace sets the seed dir of an existing project. Only meant for the default project, whose
// workspace comes from the legacy --workspace flag; other projects fix it at creation.
func (s *Store) SetWorkspace(id, dir string) (Meta, error) {
	return s.mutate(id, func(m *Meta) error {
		m.Workspace = dir
		return nil
	})
}

// Archive makes project id read-only. Its state stays on disk and viewable; Unarchive reverses it.
func (s *Store) Archive(id string) (Meta, error) {
	if id == DefaultID {
		return Meta{}, ErrDefault
	}
	return s.mutate(id, func(m *Meta) error {
		if m.Archived {
			return nil
		}
		t := s.now().UTC()
		m.Archived, m.ArchivedAt = true, &t
		return nil
	})
}

// Unarchive makes an archived project active again.
func (s *Store) Unarchive(id string) (Meta, error) {
	return s.mutate(id, func(m *Meta) error {
		m.Archived, m.ArchivedAt = false, nil
		return nil
	})
}

// Delete permanently removes an archived project and all of its state.
func (s *Store) Delete(id string) error {
	if id == DefaultID {
		return ErrDefault
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.meta[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if !m.Archived {
		return ErrNotArchived
	}
	// Drop the metadata first: if removing the rest fails midway, the leftover dir is no longer a
	// project (load skips dirs without project.json) instead of a half-deleted one.
	if err := os.Remove(filepath.Join(s.Dir(id), metaFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.meta, id)
	return os.RemoveAll(s.Dir(id))
}

func (s *Store) mutate(id string, fn func(*Meta) error) (Meta, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.meta[id]
	if !ok {
		return Meta{}, fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if err := fn(&m); err != nil {
		return Meta{}, err
	}
	if err := s.save(m); err != nil {
		return Meta{}, err
	}
	s.meta[id] = m
	return m, nil
}

// save writes m's metadata atomically (temp + rename). Callers hold s.mu.
func (s *Store) save(m Meta) error {
	raw, err := json.MarshalIndent(m, "", "  ")
	if err != nil {
		return err
	}
	path := filepath.Join(s.Dir(m.ID), metaFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
