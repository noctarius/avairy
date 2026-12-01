package project

import (
	"fmt"
	"os"
	"path/filepath"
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
