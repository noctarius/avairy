package workspace

import (
	"bytes"
	"compress/gzip"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// blobStore keeps file contents on disk, content-addressed: each distinct content is one
// gzip-compressed file named by its SHA-256 (<dir>/<h[:2]>/<h>.gz). Identical contents are stored
// once, writes are atomic (temp + rename), and nothing is held in memory.
type blobStore struct {
	dir string
}

// blobHash is the content address of b.
func blobHash(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func (s *blobStore) path(hash string) string {
	return filepath.Join(s.dir, hash[:2], hash+".gz")
}

// put stores b under its hash and returns the hash. If the blob already exists its mtime is
// refreshed, so a concurrent gc (which only removes blobs older than its grace period) can't drop
// a blob that is about to be referenced.
func (s *blobStore) put(b []byte) (string, error) {
	hash := blobHash(b)
	p := s.path(hash)
	if _, err := os.Stat(p); err == nil {
		now := time.Now()
		return hash, os.Chtimes(p, now, now)
	}
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	tmp, err := os.CreateTemp(filepath.Dir(p), ".blob-*")
	if err != nil {
		return "", err
	}
	gz := gzip.NewWriter(tmp)
	_, werr := gz.Write(b)
	cerr := gz.Close()
	ferr := tmp.Close()
	if err := errors.Join(werr, cerr, ferr); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	if err := os.Rename(tmp.Name(), p); err != nil {
		os.Remove(tmp.Name())
		return "", err
	}
	return hash, nil
}

// get returns the content stored under hash.
func (s *blobStore) get(hash string) ([]byte, error) {
	f, err := os.Open(s.path(hash))
	if err != nil {
		return nil, err
	}
	defer f.Close()
	gz, err := gzip.NewReader(f)
	if err != nil {
		return nil, err
	}
	defer gz.Close()
	var buf bytes.Buffer
	if _, err := io.Copy(&buf, gz); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// gc removes blobs not in keep that are older than grace (so blobs written for a push that
// hasn't landed in the index yet survive), returning how many it removed.
func (s *blobStore) gc(keep map[string]bool, grace time.Duration) (int, error) {
	cutoff := time.Now().Add(-grace)
	removed := 0
	err := filepath.WalkDir(s.dir, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				return nil
			}
			return err
		}
		if d.IsDir() {
			return nil
		}
		name := d.Name()
		hash, isBlob := strings.CutSuffix(name, ".gz")
		stale := strings.HasPrefix(name, ".blob-") // a temp file from an interrupted put
		if (!isBlob || keep[hash]) && !stale {
			return nil
		}
		info, err := d.Info()
		if err != nil || info.ModTime().After(cutoff) {
			return nil
		}
		if err := os.Remove(p); err == nil {
			removed++
		}
		return nil
	})
	return removed, err
}
