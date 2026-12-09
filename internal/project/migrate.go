package project

import (
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

// legacyPatterns match the per-project state files a pre-multi-project core kept directly in its
// state dir: journal segments (hot + sealed + gzipped), the board snapshot, the file-sync hub and
// the SQLite journal index (with its WAL/SHM side files).
var legacyPatterns = []string{
	"journal.jsonl",
	"journal-*.jsonl",
	"journal-*.jsonl.gz",
	"snapshot.json",
	"hub.json",
	"index.db",
	"index.db-*",
}

// legacyFiles lists the legacy single-project state files directly in <root>/.avairy.
func legacyFiles(root string) ([]string, error) {
	var files []string
	for _, pat := range legacyPatterns {
		matches, err := filepath.Glob(filepath.Join(root, StateDirName, pat))
		if err != nil {
			return nil, err
		}
		files = append(files, matches...)
	}
	return files, nil
}

// HasLegacyState reports whether the workspace still holds state from a pre-multi-project core
// (journal, snapshot, hub, index directly in .avairy), which AdoptLegacy turns into a project.
func (s *Store) HasLegacyState() bool {
	files, err := legacyFiles(s.root)
	return err == nil && len(files) > 0
}

// AdoptLegacy turns a pre-multi-project core's state into project id with project dir dir, moving
// the legacy state files into the project's state dir. dir may be the workspace root itself — the
// legacy layout, where core ran inside the repo it served. Such a project spans the whole root, so
// no further subfolder projects fit next to it (they'd overlap); external-path projects still do.
//
// Renames stay within one filesystem, so each move is atomic; after a crash midway the remaining
// files are still legacy state and the next start adopts them into the same project.
func (s *Store) AdoptLegacy(id, dir string) (Meta, error) {
	if !ValidID(id) {
		return Meta{}, ErrInvalidID
	}
	dir, err := filepath.Abs(dir)
	if err != nil {
		return Meta{}, err
	}
	files, err := legacyFiles(s.root)
	if err != nil {
		return Meta{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.meta[id]; ok {
		return Meta{}, fmt.Errorf("%w: %s", ErrExists, id)
	}
	m := Meta{ID: id, Path: dir}
	if dir == filepath.Join(s.root, id) {
		m.Path = ""
	}
	for _, other := range s.meta {
		if od := s.WorkDir(other); overlaps(s.WorkDir(m), od) {
			return Meta{}, fmt.Errorf("%w: %s overlaps project %s (%s)", ErrOverlap, dir, other.ID, od)
		}
	}
	if err := os.MkdirAll(s.StateDir(id), 0o700); err != nil {
		return Meta{}, err
	}
	for _, f := range files {
		if err := os.Rename(f, filepath.Join(s.StateDir(id), filepath.Base(f))); err != nil {
			return Meta{}, err
		}
	}
	return s.register(m)
}

// ImportSource is avairy history found in a project dir's own .avairy: either a pre-multi-project
// core's state (journal, snapshot, hub directly in .avairy — "legacy") or one project of an older
// workspace there (.avairy/projects/<id> — "workspace").
type ImportSource struct {
	Dir  string // the directory the state is copied from
	Kind string // "legacy" | "workspace"
}

// FindImport looks for importable history in dir/.avairy for a project being created as id: legacy
// state first, else that workspace's project <id>, else its only project. nil when there is none.
func FindImport(dir, id string) *ImportSource {
	state := filepath.Join(dir, StateDirName)
	if files, err := legacyFiles(dir); err == nil {
		for _, f := range files {
			if importable(filepath.Base(f)) {
				return &ImportSource{Dir: state, Kind: "legacy"}
			}
		}
	}
	projects := filepath.Join(state, "projects")
	if fi, err := os.Stat(filepath.Join(projects, id)); err == nil && fi.IsDir() {
		return &ImportSource{Dir: filepath.Join(projects, id), Kind: "workspace"}
	}
	entries, err := os.ReadDir(projects)
	if err != nil {
		return nil
	}
	var only string
	for _, e := range entries {
		if e.IsDir() && ValidID(e.Name()) {
			if only != "" {
				return nil // several projects: none of them is obviously this one
			}
			only = e.Name()
		}
	}
	if only == "" {
		return nil
	}
	return &ImportSource{Dir: filepath.Join(projects, only), Kind: "workspace"}
}

// importable reports whether a state entry is copied on import: everything but the search index
// (rebuilt from the journal), the old project's registration, leftovers and dotfiles.
func importable(name string) bool {
	switch {
	case name == "project.json", strings.HasPrefix(name, "index.db"), strings.HasPrefix(name, "."),
		strings.HasSuffix(name, ".tmp"), strings.HasSuffix(name, ".migrated"):
		return false
	}
	return true
}

// copyState copies an import source into a fresh dir dst: for "legacy" the matching state files,
// for "workspace" the project's whole state tree (journal segments, snapshot, hub blob store).
func copyState(src *ImportSource, dst string) error {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return err
	}
	if src.Kind == "legacy" {
		files, err := legacyFiles(filepath.Dir(src.Dir))
		if err != nil {
			return err
		}
		for _, f := range files {
			if importable(filepath.Base(f)) {
				if err := copyFile(f, filepath.Join(dst, filepath.Base(f))); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return filepath.WalkDir(src.Dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src.Dir, path)
		if err != nil || rel == "." {
			return err
		}
		if !importable(d.Name()) {
			if d.IsDir() {
				return filepath.SkipDir
			}
			return nil
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			return os.MkdirAll(target, 0o700)
		}
		if !d.Type().IsRegular() {
			return nil
		}
		return copyFile(path, target)
	})
}

func copyFile(from, to string) error {
	in, err := os.Open(from)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(to, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	return out.Close()
}
