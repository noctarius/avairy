package project

import (
	"errors"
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

// migrateLegacy moves a legacy single-project layout (state files directly in stateDir) into
// defaultDir. It runs only while the default project has no metadata yet, so it's a one-time move;
// Open then creates the default project's metadata. Renames stay within one filesystem, so each move
// is atomic, and a crash midway leaves the remaining files to be moved on the next start.
func migrateLegacy(stateDir, defaultDir string) error {
	if _, err := os.Stat(filepath.Join(defaultDir, metaFile)); err == nil {
		return nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	var files []string
	for _, pat := range legacyPatterns {
		matches, err := filepath.Glob(filepath.Join(stateDir, pat))
		if err != nil {
			return err
		}
		files = append(files, matches...)
	}
	if len(files) == 0 {
		return nil
	}
	if err := os.MkdirAll(defaultDir, 0o700); err != nil {
		return err
	}
	for _, f := range files {
		if err := os.Rename(f, filepath.Join(defaultDir, filepath.Base(f))); err != nil {
			return err
		}
	}
	return nil
}
