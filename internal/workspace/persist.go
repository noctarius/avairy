package workspace

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// Hub persistence (DESIGN.md §9): the canonical workspace is held in memory, but a core
// restart must not lose it (and leave every node re-syncing against an empty hub). We
// snapshot the full file set — content, mode, version, writer, deletion tombstones — to a
// single JSON file, written atomically and reloaded on startup. (A future git-backed store
// would replace this; the snapshot is the simple, correct MVP.)

type hubSnapshot struct {
	Files []FileState `json:"files"`
}

// LoadHub restores a hub from a snapshot at path. A missing file yields an empty hub (first
// run); a corrupt one is an error so the operator notices rather than silently losing state.
func LoadHub(path string) (*Hub, error) {
	b, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return NewHub(), nil
	}
	if err != nil {
		return nil, err
	}
	var snap hubSnapshot
	if err := json.Unmarshal(b, &snap); err != nil {
		return nil, err
	}
	h := NewHub()
	for i := range snap.Files {
		f := snap.Files[i]
		h.files[f.Path] = &f
	}
	return h, nil // loaded straight into the map → not marked dirty (already on disk)
}

// Blob-backed hubs (OpenHub): contents live in a content-addressed blob store under <dir>/blobs, and
// only a metadata index (<dir>/index.json: path, mode, version, writer, deletion, modified time,
// content address and checksum) is rewritten on save — small, so frequent saves stay cheap, and the
// hub's memory is the index rather than the whole tree.

const (
	indexFile = "index.json"
	blobsDir  = "blobs"
	// gcEvery bounds how often a save also deletes unreferenced blobs (a full walk of the store).
	gcEvery = 10 * time.Minute
	// gcGrace keeps young blobs: one written for a push that hasn't reached the index yet.
	gcGrace = 10 * time.Minute
)

type indexEntry struct {
	Path     string    `json:"path"`
	Mode     uint32    `json:"mode"`
	Version  uint64    `json:"version"`
	Writer   string    `json:"writer,omitempty"`
	Deleted  bool      `json:"deleted,omitempty"`
	Modified time.Time `json:"modified,omitempty"`
	Hash     string    `json:"hash,omitempty"`
	Sum      uint64    `json:"sum,omitempty"`
}

type hubIndex struct {
	Files []indexEntry `json:"files"`
}

// OpenHub opens the blob-backed hub stored under dir. If dir holds no index yet but legacyJSON (a
// single-file snapshot from SaveHub's in-memory format) exists, its files are imported into the
// blob store and the legacy file is renamed to <legacyJSON>.migrated.
func OpenHub(dir, legacyJSON string) (*Hub, error) {
	h := NewHub()
	h.blobs, h.dir = &blobStore{dir: filepath.Join(dir, blobsDir)}, dir
	if err := os.MkdirAll(h.blobs.dir, 0o755); err != nil {
		return nil, err
	}
	b, err := os.ReadFile(filepath.Join(dir, indexFile))
	switch {
	case err == nil:
		var idx hubIndex
		if err := json.Unmarshal(b, &idx); err != nil {
			return nil, fmt.Errorf("hub index: %w", err)
		}
		for _, e := range idx.Files {
			h.files[e.Path] = &FileState{
				Path: e.Path, Mode: os.FileMode(e.Mode), Version: e.Version, Writer: e.Writer,
				Deleted: e.Deleted, Modified: e.Modified, hash: e.Hash, sum: e.Sum,
			}
		}
		return h, nil
	case !errors.Is(err, os.ErrNotExist):
		return nil, err
	}
	if legacyJSON == "" {
		return h, nil
	}
	old, err := LoadHub(legacyJSON)
	if err != nil {
		return nil, fmt.Errorf("migrate %s: %w", legacyJSON, err)
	}
	if _, statErr := os.Stat(legacyJSON); errors.Is(statErr, os.ErrNotExist) {
		return h, nil // nothing to migrate
	}
	for path, f := range old.files {
		nf := &FileState{Path: path, Mode: f.Mode, Version: f.Version, Writer: f.Writer, Deleted: f.Deleted, Modified: f.Modified, sum: HashContent(f.Content)}
		if !f.Deleted {
			hash, err := h.blobs.put(f.Content)
			if err != nil {
				return nil, fmt.Errorf("migrate %s: %w", path, err)
			}
			nf.hash = hash
		}
		h.files[path] = nf
	}
	if err := h.persistIndex(); err != nil {
		return nil, err
	}
	return h, os.Rename(legacyJSON, legacyJSON+".migrated")
}

// SaveIfDirty writes the hub to path only if it changed since the last save, reporting whether
// it wrote. Use it on a timer so an idle hub costs nothing. A blob-backed hub (OpenHub) persists
// its index in its own dir and ignores path.
func (h *Hub) SaveIfDirty(path string) (bool, error) {
	h.mu.Lock()
	dirty := h.dirty
	h.mu.Unlock()
	if !dirty {
		return false, nil
	}
	return true, h.Save(path)
}

// Save atomically writes the hub's current state to path (temp + rename), creating the parent
// dir. The dirty flag is cleared atomically with the snapshot (so a write landing mid-Save
// re-marks dirty for the next tick rather than being lost); on failure it's forced back on. A
// blob-backed hub (OpenHub) persists its index in its own dir and ignores path.
func (h *Hub) Save(path string) error {
	if h.blobs != nil {
		return h.persistIndex()
	}
	h.mu.Lock()
	snap := hubSnapshot{Files: make([]FileState, 0, len(h.files))}
	for _, f := range h.files {
		snap.Files = append(snap.Files, f.clone())
	}
	h.dirty = false
	h.mu.Unlock()

	if err := h.writeSnapshot(path, snap); err != nil {
		h.mu.Lock()
		h.dirty = true // retry next tick
		h.mu.Unlock()
		return err
	}
	return nil
}

// persistIndex writes a blob-backed hub's index (and, at most every gcEvery, deletes blobs no
// entry references any more).
func (h *Hub) persistIndex() error {
	h.mu.Lock()
	idx := hubIndex{Files: make([]indexEntry, 0, len(h.files))}
	keep := make(map[string]bool, len(h.files))
	for _, f := range h.files {
		idx.Files = append(idx.Files, indexEntry{
			Path: f.Path, Mode: uint32(f.Mode), Version: f.Version, Writer: f.Writer,
			Deleted: f.Deleted, Modified: f.Modified, Hash: f.hash, Sum: f.sum,
		})
		if f.hash != "" {
			keep[f.hash] = true
		}
	}
	h.dirty = false
	gcDue := time.Since(h.lastGC) >= gcEvery
	if gcDue {
		h.lastGC = time.Now()
	}
	h.mu.Unlock()

	if err := writeJSONAtomic(filepath.Join(h.dir, indexFile), idx); err != nil {
		h.mu.Lock()
		h.dirty = true // retry next tick
		h.mu.Unlock()
		return err
	}
	if gcDue {
		_, _ = h.blobs.gc(keep, gcGrace) // best-effort; leftovers go next time
	}
	return nil
}

func (h *Hub) writeSnapshot(path string, snap hubSnapshot) error {
	return writeJSONAtomic(path, snap)
}

// writeJSONAtomic writes v as JSON to path via a temp file + rename, creating the parent dir.
func writeJSONAtomic(path string, v any) error {
	b, err := json.Marshal(v)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".avairy-hub-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(b); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	if err := os.Rename(tmpName, path); err != nil {
		os.Remove(tmpName)
		return err
	}
	return nil
}
