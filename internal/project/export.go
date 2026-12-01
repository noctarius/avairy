package project

import (
	"archive/tar"
	"compress/gzip"
	"context"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"

	"avairy/internal/git"
)

// BundleName is the git bundle of the project's repo inside an export.
const BundleName = "repo.bundle"

// Export writes project id as a gzipped tar: its metadata, journal segments, board snapshot and hub
// (the state core keeps), plus repo.bundle — a git bundle of every ref of the project dir — when
// it's a git repo with commits, so the work survives a purge outside avairy. The journal index is
// left out: it's derived and rebuilt from the journal.
func (s *Store) Export(ctx context.Context, id string, w io.Writer) error {
	m, ok := s.Get(id)
	if !ok {
		return fmt.Errorf("%w: %s", ErrNotFound, id)
	}
	gz := gzip.NewWriter(w)
	tw := tar.NewWriter(gz)

	state := s.StateDir(id)
	err := filepath.WalkDir(state, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		name := d.Name()
		if d.IsDir() {
			return nil
		}
		if strings.HasPrefix(name, "index.db") || strings.HasSuffix(name, ".tmp") ||
			strings.HasSuffix(name, ".migrated") || strings.HasPrefix(name, ".") {
			return nil
		}
		rel, err := filepath.Rel(state, p)
		if err != nil {
			return err
		}
		return addFile(tw, p, filepath.ToSlash(rel))
	})
	if err != nil {
		return err
	}

	if s.WorkDir(m) == "" {
		// A node owns the repo: the export holds core's state (incl. the hub's current tree) only.
		if err := tw.Close(); err != nil {
			return err
		}
		return gz.Close()
	}
	tmp, err := os.MkdirTemp("", "avairy-export-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(tmp)
	bundle := filepath.Join(tmp, BundleName)
	if ok, err := git.BundleAll(ctx, s.WorkDir(m), bundle); err != nil {
		return fmt.Errorf("bundle %s: %w", s.WorkDir(m), err)
	} else if ok {
		if err := addFile(tw, bundle, BundleName); err != nil {
			return err
		}
	}

	if err := tw.Close(); err != nil {
		return err
	}
	return gz.Close()
}

// addFile copies the file at path into the archive as name.
func addFile(tw *tar.Writer, path, name string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	// A file still being appended to (the hot journal) may grow while we copy: archive the size we
	// saw, which ends on a complete record boundary for an append-only JSONL file written whole.
	hdr := &tar.Header{Name: name, Mode: 0o600, Size: fi.Size(), ModTime: fi.ModTime().UTC().Truncate(time.Second)}
	if err := tw.WriteHeader(hdr); err != nil {
		return err
	}
	_, err = io.CopyN(tw, f, fi.Size())
	return err
}
