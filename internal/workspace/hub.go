// Package workspace implements avairy's file-sync hub (DESIGN.md §9): core holds the
// canonical workspace and per-file versions; nodes push their changes and pull others'.
// Concurrent divergent edits are detected and surfaced for agent reconciliation (never
// silently merged). avairy owns propagation and conflicts — there is no git in the loop
// (git lives only on core; node trees are synced, with .git excluded).
//
// Versioning: each file carries a monotonically increasing hub version. Because the hub is
// the single linearization point (hub topology, not peer mesh), this per-file counter is
// the collapsed form of the design's version vectors — sufficient to detect when two nodes
// edited the same file from the same base.
package workspace

import (
	"bytes"
	"io/fs"
	"sync"
	"time"
)

// FileState is the canonical state of one path at the hub. The json tags pin the on-disk
// snapshot format (see persist.go) so it stays stable across Go field renames.
type FileState struct {
	Path     string      `json:"path"`
	Content  []byte      `json:"content,omitempty"`
	Mode     fs.FileMode `json:"mode"`
	Version  uint64      `json:"version"` // hub version; bumps on every accepted write
	Writer   string      `json:"writer,omitempty"`
	Deleted  bool        `json:"deleted,omitempty"`
	Modified time.Time   `json:"modified,omitempty"` // when this version was stored (for "age" in a resync overview)

	hash string // blob-backed hub: the content's address in the blob store (Content is nil in the map)
	sum  uint64 // HashContent of the content, kept so a manifest needn't read every blob
}

// Change is a node's proposed write to one path, edited from base version Base
// (0 = the node believes the file is new).
type Change struct {
	Path    string
	Content []byte
	Mode    fs.FileMode
	Deleted bool
	Base    uint64
}

// Conflict reports a divergent concurrent edit: the node edited Path from Base, but the hub
// has since moved to Hub.Version. Both sides are returned for agent reconciliation.
type Conflict struct {
	Path     string
	Base     uint64
	Hub      FileState
	Incoming Change
}

// PushResult is the outcome of a Push.
type PushResult struct {
	Applied  bool
	Version  uint64 // new hub version, when Applied
	Conflict *Conflict
}

// Hub is the canonical, in-memory workspace store. It can be snapshotted to / restored from
// disk (see persist.go) so a core restart doesn't lose canonical state.
type Hub struct {
	mu    sync.Mutex
	files map[string]*FileState
	dirty bool // a write occurred since the last successful Save (skip idle persistence)

	// Blob-backed hubs (OpenHub) keep only metadata in memory; contents live in blobs, and the
	// index is persisted under dir. nil → contents in memory (NewHub/LoadHub).
	blobs  *blobStore
	dir    string
	lastGC time.Time
}

// NewHub returns an empty hub.
func NewHub() *Hub { return &Hub{files: make(map[string]*FileState)} }

// Push applies a node's change if it was edited from the current hub version; otherwise it
// returns a Conflict and leaves the hub unchanged. Text content is LF-normalized in transit.
func (h *Hub) Push(node string, c Change) PushResult {
	c.Content = normalizeForTransit(c.Content)
	hash, err := h.putBlob(c)
	if err != nil {
		// The content can't be stored durably: refuse it as a conflict-free no-op the node retries.
		return PushResult{}
	}

	h.mu.Lock()
	defer h.mu.Unlock()

	cur, exists := h.files[c.Path]
	if !exists {
		// New file. Accept unless the node thinks it's editing an existing version.
		if c.Base != 0 {
			return PushResult{Conflict: &Conflict{Path: c.Path, Base: c.Base, Incoming: c}}
		}
		return PushResult{Applied: true, Version: h.store(node, c, 1, hash)}
	}
	if c.Base != cur.Version {
		// Hub moved since the node's base → concurrent edit.
		return PushResult{Conflict: &Conflict{Path: c.Path, Base: c.Base, Hub: h.materialize(cur), Incoming: c}}
	}
	// Idempotent: an unchanged re-push must NOT bump the version (else versions inflate every
	// sync tick and every node perpetually re-pulls the whole tree).
	if (c.Deleted && cur.Deleted) || (!c.Deleted && !cur.Deleted && h.sameContent(cur, c.Content, hash)) {
		return PushResult{Applied: true, Version: cur.Version}
	}
	return PushResult{Applied: true, Version: h.store(node, c, cur.Version+1, hash)}
}

// putBlob stores a change's content in the blob store (blob-backed hubs only), before the hub lock
// is taken, and returns its address.
func (h *Hub) putBlob(c Change) (string, error) {
	if h.blobs == nil || c.Deleted {
		return "", nil
	}
	return h.blobs.put(c.Content)
}

// sameContent reports whether cur holds content (whose blob address is hash, when blob-backed).
func (h *Hub) sameContent(cur *FileState, content []byte, hash string) bool {
	if h.blobs != nil {
		return cur.hash == hash
	}
	return bytes.Equal(cur.Content, content)
}

// materialize returns a copy of f with its content filled in (read from the blob store when the
// hub is blob-backed). A missing blob yields empty content — the index outlived its data, which
// only a damaged state dir can cause.
func (h *Hub) materialize(f *FileState) FileState {
	c := f.clone()
	if h.blobs != nil && !f.Deleted && f.hash != "" {
		if b, err := h.blobs.get(f.hash); err == nil {
			c.Content = b
		}
	}
	return c
}

// materializeAll fills in the contents of metadata copies taken under the lock — outside it, so
// reading blobs doesn't stall pushes.
func (h *Hub) materializeAll(fs []FileState) []FileState {
	if h.blobs == nil {
		return fs
	}
	for i := range fs {
		if !fs[i].Deleted && fs[i].hash != "" {
			if b, err := h.blobs.get(fs[i].hash); err == nil {
				fs[i].Content = b
			}
		}
	}
	return fs
}

// Resolve force-applies agent/human-reconciled content as the next version, clearing a
// conflict. Use after Push returned a Conflict.
func (h *Hub) Resolve(node, path string, merged []byte) PushResult {
	c := Change{Path: path, Content: normalizeForTransit(merged), Mode: 0o644}
	hash, err := h.putBlob(c)
	if err != nil {
		return PushResult{}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	next := uint64(1)
	if cur, ok := h.files[path]; ok {
		next = cur.Version + 1
	}
	return PushResult{Applied: true, Version: h.store(node, c, next, hash)}
}

// store writes a change at version v (caller holds the lock); hash is its blob address when the
// hub is blob-backed (the content then isn't kept in memory).
func (h *Hub) store(node string, c Change, v uint64, hash string) uint64 {
	mode := c.Mode
	if mode == 0 {
		mode = 0o644
	}
	f := &FileState{
		Path:     c.Path,
		Content:  c.Content,
		Mode:     mode,
		Version:  v,
		Writer:   node,
		Deleted:  c.Deleted,
		Modified: time.Now(),
		sum:      HashContent(c.Content),
	}
	if h.blobs != nil {
		f.Content, f.hash = nil, hash
	}
	h.files[c.Path] = f
	h.dirty = true
	return v
}

// ManifestEntry is one path's canonical fingerprint, for a node to reconcile its tree against the
// hub without trusting its tracked versions (item #21): the content checksum drives the delta, the
// version re-syncs the node's base, and Modified gives the operator's overview a real "age".
type ManifestEntry struct {
	Path     string    `json:"path"`
	Checksum uint64    `json:"checksum"`
	Version  uint64    `json:"version"`
	Modified time.Time `json:"modified"`
}

// Manifest returns a fingerprint of every live (non-deleted) path. A node diffs this against its
// local files and pulls only what differs — far cheaper than re-downloading the whole tree.
func (h *Hub) Manifest() []ManifestEntry {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]ManifestEntry, 0, len(h.files))
	for _, f := range h.files {
		if f.Deleted {
			continue
		}
		sum := f.sum
		if h.blobs == nil {
			sum = HashContent(f.Content)
		}
		out = append(out, ManifestEntry{Path: f.Path, Checksum: sum, Version: f.Version, Modified: f.Modified})
	}
	return out
}

// Pull returns the files whose hub version differs from the node's known base (i.e. updates
// the node hasn't seen yet), including deletions.
func (h *Hub) Pull(base map[string]uint64) []FileState {
	h.mu.Lock()
	var out []FileState
	for path, f := range h.files {
		if base[path] != f.Version {
			out = append(out, f.clone())
		}
	}
	h.mu.Unlock()
	return h.materializeAll(out)
}

// Get returns the current state of a path.
func (h *Hub) Get(path string) (FileState, bool) {
	h.mu.Lock()
	f, ok := h.files[path]
	var c FileState
	if ok {
		c = f.clone()
	}
	h.mu.Unlock()
	if !ok {
		return FileState{}, false
	}
	return h.materializeAll([]FileState{c})[0], true
}

// List returns all current file states.
func (h *Hub) List() []FileState {
	h.mu.Lock()
	out := make([]FileState, 0, len(h.files))
	for _, f := range h.files {
		out = append(out, f.clone())
	}
	h.mu.Unlock()
	return h.materializeAll(out)
}

func (f *FileState) clone() FileState {
	c := *f
	c.Content = append([]byte(nil), f.Content...)
	return c
}
