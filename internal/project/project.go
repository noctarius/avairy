// Package project is the registry of the projects one avairy core runs in parallel (see
// PROPOSAL-MULTI-PROJECT.md). A project owns its own canonical workspace, git repo, task board,
// blackboard and journal; agents are shared across projects and run one session per project.
//
// Projects live in a workspace, laid out much like git worktrees:
//
//	<root>/                    the workspace root: run core here
//	  .avairy/                 core-global state (CA, join bundles, server log)
//	    projects/<id>/         per-project state: project.json, journal, snapshot, hub, index
//	  <id>/                    a project's dir (its working tree, usually a git repo)
//
// A project's dir is <root>/<id> unless it was registered with an external path. Project dirs never
// overlap each other or the state dir.
package project

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"sync"
	"time"

	"avairy/internal/git"
)

// StateDirName is the workspace-root subdirectory holding avairy's state.
const StateDirName = ".avairy"

// projectsDirName is the state-dir subdirectory holding one directory per project.
const projectsDirName = "projects"

// metaFile is the per-project metadata file name.
const metaFile = "project.json"

// currentFile records the project core opened last, so a bare restart reopens it.
const currentFile = "current-project"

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
	// ErrOverlap is returned when a project's dir would overlap another project's dir or the state dir.
	ErrOverlap = errors.New("project dirs must not overlap")
	// ErrNoDir is returned when adopting a project dir that doesn't exist.
	ErrNoDir = errors.New("project dir does not exist")
)

var idPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9-]{0,62}$`)

// ValidID reports whether id is a usable project id. Ids are immutable: they name the project's
// dir, and appear in journal records, MCP URLs and node directories.
func ValidID(id string) bool {
	return idPattern.MatchString(id)
}

var slugRun = regexp.MustCompile(`[^a-z0-9]+`)

// SlugID turns a name (e.g. a directory's base name) into a valid project id, or "project" if
// nothing usable is left.
func SlugID(name string) string {
	id := strings.Trim(slugRun.ReplaceAllString(strings.ToLower(name), "-"), "-")
	if len(id) > 63 {
		id = strings.TrimRight(id[:63], "-")
	}
	if !ValidID(id) {
		return "project"
	}
	return id
}

// Meta is a project's persisted metadata. ID and Path are fixed at creation; the rest is editable.
type Meta struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`        // human-readable display name
	Description string `json:"description,omitempty"` // brief handed to the project's sessions
	// Path is an external project dir (absolute). Empty means the project lives in <root>/<id>.
	Path string `json:"path,omitempty"`
	// Owner, when set, is the node holding the project's repo: core keeps no project dir, only
	// the canonical hub, and git (history, commits, bundles) runs on the owner's synced dir.
	Owner      string     `json:"owner,omitempty"`
	Created    time.Time  `json:"created"`
	// ImportedFrom is where the project's history was copied from when it was created (an older
	// core's state in its dir), "" when it started empty.
	ImportedFrom string `json:"importedFrom,omitempty"`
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

// Spec describes a project to create. At most one of Init, Clone and Path may be set; with none,
// the existing dir <root>/<id> is adopted.
type Spec struct {
	ID          string `json:"id"`
	Name        string `json:"name,omitempty"`
	Description string `json:"description,omitempty"`
	Init        bool   `json:"init,omitempty"`  // create <root>/<id> as an empty git repo
	Clone       string `json:"clone,omitempty"` // git clone this URL into <root>/<id>
	Path        string `json:"path,omitempty"`  // adopt this existing absolute dir outside the workspace
	Owner       string `json:"owner,omitempty"` // no dir on core: node Owner holds the repo
	// NoImport skips importing avairy history found in the project dir's own .avairy (from a core
	// that ran there before); by default it's copied into the new project (see FindImport).
	NoImport bool `json:"noImport,omitempty"`
}

// Store is the on-disk project registry of one workspace. It is safe for concurrent use.
type Store struct {
	root  string // absolute workspace root
	state string // <root>/.avairy/projects

	mu      sync.Mutex
	meta    map[string]Meta
	pending map[string]string // id -> dir of projects being created (clone in progress)
	now     func() time.Time
}

// Open loads the registry of the workspace rooted at root.
func Open(root string) (*Store, error) {
	abs, err := filepath.Abs(root)
	if err != nil {
		return nil, err
	}
	s := &Store{
		root:    abs,
		state:   filepath.Join(abs, StateDirName, projectsDirName),
		meta:    map[string]Meta{},
		pending: map[string]string{},
		now:     time.Now,
	}
	if err := os.MkdirAll(s.state, 0o700); err != nil {
		return nil, err
	}
	if err := s.load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Root is the absolute workspace root.
func (s *Store) Root() string {
	return s.root
}

// StateDir is the directory holding project id's state (journal, snapshot, hub, index, project.json).
func (s *Store) StateDir(id string) string {
	return filepath.Join(s.state, id)
}

// WorkDir is project m's dir: its external Path, else <root>/<id> — or "" for a project whose
// repo a node owns (core has no dir for it).
func (s *Store) WorkDir(m Meta) string {
	if m.Owner != "" {
		return ""
	}
	if m.Path != "" {
		return m.Path
	}
	return filepath.Join(s.root, m.ID)
}

func (s *Store) load() error {
	entries, err := os.ReadDir(s.state)
	if err != nil {
		return err
	}
	for _, e := range entries {
		if !e.IsDir() || !ValidID(e.Name()) {
			continue
		}
		raw, err := os.ReadFile(filepath.Join(s.state, e.Name(), metaFile))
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

// List returns all projects (active and archived), sorted by id.
func (s *Store) List() []Meta {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Meta, 0, len(s.meta))
	for _, m := range s.meta {
		out = append(out, m)
	}
	sort.Slice(out, func(i, j int) bool {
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

// Create registers a new project per spec: it git-inits or clones <root>/<id>, adopts an existing
// <root>/<id>, or adopts an external dir (spec.Path). A clone runs without holding the registry
// lock; the id and dir stay reserved meanwhile.
func (s *Store) Create(ctx context.Context, spec Spec) (Meta, error) {
	if !ValidID(spec.ID) {
		return Meta{}, ErrInvalidID
	}
	modes := 0
	for _, set := range []bool{spec.Init, spec.Clone != "", spec.Path != "", spec.Owner != ""} {
		if set {
			modes++
		}
	}
	if modes > 1 {
		return Meta{}, errors.New("choose at most one of init, clone, path and owner")
	}
	m := Meta{ID: spec.ID, Name: spec.Name, Description: spec.Description, Owner: spec.Owner}
	if m.Owner != "" {
		// The repo lives on the owner node; core keeps only the hub, so there's no dir to prepare.
		if err := s.reserve(m.ID, ""); err != nil {
			return Meta{}, err
		}
		defer s.release(m.ID)
		s.mu.Lock()
		defer s.mu.Unlock()
		return s.register(m)
	}
	if spec.Path != "" {
		if !filepath.IsAbs(spec.Path) {
			return Meta{}, fmt.Errorf("path %q must be absolute (a dir on the core machine)", spec.Path)
		}
		m.Path = filepath.Clean(spec.Path)
		if m.Path == filepath.Join(s.root, spec.ID) {
			m.Path = "" // that's just the project's own subfolder
		}
	}
	dir := s.WorkDir(m)

	if err := s.reserve(m.ID, dir); err != nil {
		return Meta{}, err
	}
	defer s.release(m.ID)

	switch {
	case spec.Init:
		if !emptyOrMissing(dir) {
			return Meta{}, fmt.Errorf("cannot init %s: directory exists and is not empty", dir)
		}
		if err := git.Init(ctx, dir); err != nil {
			return Meta{}, err
		}
	case spec.Clone != "":
		if _, err := os.Stat(dir); err == nil {
			return Meta{}, fmt.Errorf("cannot clone into %s: it already exists", dir)
		}
		if err := git.Clone(ctx, spec.Clone, dir); err != nil {
			return Meta{}, err
		}
	default:
		fi, err := os.Stat(dir)
		if errors.Is(err, os.ErrNotExist) {
			return Meta{}, fmt.Errorf("%w: %s (create it with init or clone, or pass an external path)", ErrNoDir, dir)
		}
		if err != nil {
			return Meta{}, err
		}
		if !fi.IsDir() {
			return Meta{}, fmt.Errorf("%s is not a directory", dir)
		}
	}

	// History left in the dir by a core that ran there before is copied in (never merged: this is a
	// new project). It's staged next to the state dir and renamed into place, so a failed or
	// interrupted copy leaves no half-imported project behind.
	if !spec.NoImport && !spec.Init && spec.Clone == "" && dir != s.root {
		if src := FindImport(dir, m.ID); src != nil {
			if err := s.importState(m.ID, src); err != nil {
				return Meta{}, fmt.Errorf("import history from %s: %w", src.Dir, err)
			}
			m.ImportedFrom = src.Dir
		}
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	return s.register(m)
}

// importState copies src into project id's (not yet existing) state dir.
func (s *Store) importState(id string, src *ImportSource) error {
	final := s.StateDir(id)
	if entries, err := os.ReadDir(final); err == nil && len(entries) > 0 {
		return fmt.Errorf("%s already holds state", final)
	}
	_ = os.Remove(final) // an empty leftover
	stage, err := os.MkdirTemp(s.state, ".import-"+id+"-")
	if err != nil {
		return err
	}
	if err := copyState(src, stage); err != nil {
		os.RemoveAll(stage)
		return err
	}
	if err := os.Rename(stage, final); err != nil {
		os.RemoveAll(stage)
		return err
	}
	return os.Chmod(final, 0o700)
}

// reserve claims id and dir for a project being created: the id must be free and the dir must not
// overlap the state dir or any other project's dir (including ones still being created).
func (s *Store) reserve(id, dir string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.meta[id]; ok {
		return fmt.Errorf("%w: %s", ErrExists, id)
	}
	if _, ok := s.pending[id]; ok {
		return fmt.Errorf("%w: %s (being created)", ErrExists, id)
	}
	// The root itself may be a project dir — a single-project workspace, as when core runs inside the
	// repo it serves (project syncs always ignore .avairy). Any other dir containing the state dir
	// can't.
	stateRoot := filepath.Join(s.root, StateDirName)
	if dir == "" {
		s.pending[id] = dir // an owned project has no dir on core: nothing can overlap
		return nil
	}
	if dir != s.root && overlaps(dir, stateRoot) {
		return fmt.Errorf("%w: %s overlaps avairy's state dir %s", ErrOverlap, dir, stateRoot)
	}
	for _, other := range s.meta {
		if od := s.WorkDir(other); od != "" && overlaps(dir, od) {
			return fmt.Errorf("%w: %s overlaps project %s (%s)", ErrOverlap, dir, other.ID, od)
		}
	}
	for oid, od := range s.pending {
		if od != "" && overlaps(dir, od) {
			return fmt.Errorf("%w: %s overlaps project %s being created", ErrOverlap, dir, oid)
		}
	}
	s.pending[id] = dir
	return nil
}

func (s *Store) release(id string) {
	s.mu.Lock()
	delete(s.pending, id)
	s.mu.Unlock()
}

// register persists a new project's metadata. Callers hold s.mu.
func (s *Store) register(m Meta) (Meta, error) {
	m.Created = s.now().UTC()
	m.Archived, m.ArchivedAt = false, nil
	if err := os.MkdirAll(s.StateDir(m.ID), 0o700); err != nil {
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
	// Owner hands an owned project's repo to another node (only between nodes: a project with a
	// dir on core keeps it).
	Owner *string `json:"owner,omitempty"`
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
		if p.Owner != nil {
			switch {
			case m.Owner == "":
				return errors.New("this project's repo is on core; only a node-owned project can change owner")
			case *p.Owner == "":
				return errors.New("an owned project needs an owner")
			}
			m.Owner = *p.Owner
		}
		return nil
	})
}

// Archive makes project id read-only. Its state stays on disk and viewable; Unarchive reverses it.
func (s *Store) Archive(id string) (Meta, error) {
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

// ErrUnsavedWork is returned when purging a project dir would lose uncommitted or unpushed work.
var ErrUnsavedWork = errors.New("project dir has work that isn't saved anywhere else")

// Delete permanently removes an archived project's state. The project dir is the operator's code
// (possibly with unpushed commits), so it's kept unless purgeDir; an external dir is never deleted,
// and a dir holding uncommitted changes or commits no remote has is only deleted with force.
func (s *Store) Delete(ctx context.Context, id string, purgeDir, force bool) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	m, ok := s.meta[id]
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	if !m.Archived {
		return ErrNotArchived
	}
	if purgeDir && m.Path != "" {
		return fmt.Errorf("refusing to delete external project dir %s; remove it yourself", m.Path)
	}
	if purgeDir && m.Owner != "" {
		return fmt.Errorf("project %s has no dir on core (its repo is on node %s)", id, m.Owner)
	}
	if purgeDir && !force {
		unsaved, err := git.UnsavedWork(ctx, s.WorkDir(m))
		if err != nil {
			return fmt.Errorf("check %s for unsaved work (pass force to delete anyway): %w", s.WorkDir(m), err)
		}
		if unsaved != "" {
			return fmt.Errorf("%w: %s has %s (push or commit it, or pass force)", ErrUnsavedWork, s.WorkDir(m), unsaved)
		}
	}
	// Drop the metadata first: if removing the rest fails midway, the leftover dir is no longer a
	// project (load skips dirs without project.json) instead of a half-deleted one.
	if err := os.Remove(filepath.Join(s.StateDir(id), metaFile)); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	delete(s.meta, id)
	if err := os.RemoveAll(s.StateDir(id)); err != nil {
		return err
	}
	if purgeDir {
		return os.RemoveAll(s.WorkDir(m))
	}
	return nil
}

// Current returns the project core opened last ("" if none recorded).
func (s *Store) Current() string {
	raw, err := os.ReadFile(filepath.Join(s.root, StateDirName, currentFile))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(raw))
}

// SetCurrent records id as the project core opened last.
func (s *Store) SetCurrent(id string) error {
	return os.WriteFile(filepath.Join(s.root, StateDirName, currentFile), []byte(id+"\n"), 0o600)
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
	path := filepath.Join(s.StateDir(m.ID), metaFile)
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, append(raw, '\n'), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

// overlaps reports whether a and b are the same dir or one contains the other.
func overlaps(a, b string) bool {
	return within(a, b) || within(b, a)
}

// within reports whether path is dir or inside it.
func within(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	if err != nil {
		return false
	}
	return rel == "." || (rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)))
}

func emptyOrMissing(dir string) bool {
	entries, err := os.ReadDir(dir)
	if errors.Is(err, os.ErrNotExist) {
		return true
	}
	return err == nil && len(entries) == 0
}
