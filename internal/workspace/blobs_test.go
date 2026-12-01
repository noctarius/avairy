package workspace

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func countBlobs(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	_ = filepath.WalkDir(filepath.Join(dir, blobsDir), func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".gz" {
			n++
		}
		return nil
	})
	return n
}

// A blob-backed hub behaves like the in-memory one, keeps contents out of memory and on disk once
// per distinct content, and survives a reopen from its index.
func TestBlobHub(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHub(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if r := h.Push("a", Change{Path: "x.go", Content: []byte("package x\n")}); !r.Applied || r.Version != 1 {
		t.Fatalf("push = %+v", r)
	}
	h.Push("a", Change{Path: "copy.go", Content: []byte("package x\n")}) // same content → same blob
	if got := countBlobs(t, dir); got != 1 {
		t.Fatalf("%d blobs for one distinct content", got)
	}
	if h.files["x.go"].Content != nil {
		t.Fatal("blob-backed hub kept content in memory")
	}
	// An unchanged re-push doesn't bump the version.
	if r := h.Push("a", Change{Path: "x.go", Content: []byte("package x\n"), Base: 1}); r.Version != 1 {
		t.Fatalf("idempotent re-push bumped to v%d", r.Version)
	}
	// A stale push conflicts and carries the hub's content.
	h.Push("b", Change{Path: "x.go", Content: []byte("package x // b\n"), Base: 1})
	r := h.Push("a", Change{Path: "x.go", Content: []byte("package x // a\n"), Base: 1})
	if r.Conflict == nil || string(r.Conflict.Hub.Content) != "package x // b\n" {
		t.Fatalf("conflict = %+v", r.Conflict)
	}
	if f, ok := h.Get("x.go"); !ok || string(f.Content) != "package x // b\n" || f.Version != 2 {
		t.Fatalf("Get = %+v", f)
	}
	if files := h.Pull(map[string]uint64{}); len(files) != 2 || len(files[0].Content) == 0 {
		t.Fatalf("Pull = %+v", files)
	}
	man := h.Manifest()
	for _, e := range man {
		f, _ := h.Get(e.Path)
		if e.Checksum != HashContent(f.Content) {
			t.Fatalf("manifest checksum for %s doesn't match its content", e.Path)
		}
	}

	if err := h.Save("ignored"); err != nil {
		t.Fatal(err)
	}
	h2, err := OpenHub(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := h2.Get("x.go"); !ok || string(f.Content) != "package x // b\n" || f.Version != 2 || f.Writer != "b" {
		t.Fatalf("reopened Get = %+v", f)
	}
	if got := len(h2.Manifest()); got != 2 {
		t.Fatalf("reopened manifest has %d entries", got)
	}
}

// Saving deletes blobs nothing references any more — but only once they're past the grace period.
func TestBlobHubGC(t *testing.T) {
	dir := t.TempDir()
	h, err := OpenHub(dir, "")
	if err != nil {
		t.Fatal(err)
	}
	h.Push("a", Change{Path: "x", Content: []byte("v1")})
	h.Push("a", Change{Path: "x", Content: []byte("v2"), Base: 1}) // v1's blob is now unreferenced
	if got := countBlobs(t, dir); got != 2 {
		t.Fatalf("%d blobs before gc", got)
	}
	if err := h.Save(""); err != nil { // first save gcs, but v1 is too young
		t.Fatal(err)
	}
	if got := countBlobs(t, dir); got != 2 {
		t.Fatalf("young unreferenced blob collected: %d left", got)
	}
	old := time.Now().Add(-2 * gcGrace)
	v1 := h.blobs.path(blobHash([]byte("v1")))
	if err := os.Chtimes(v1, old, old); err != nil {
		t.Fatal(err)
	}
	h.lastGC = time.Time{} // gc due again
	h.dirty = true
	if err := h.Save(""); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(v1); !os.IsNotExist(err) {
		t.Fatalf("old unreferenced blob kept: %v", err)
	}
	if f, _ := h.Get("x"); string(f.Content) != "v2" {
		t.Fatalf("current content lost: %q", f.Content)
	}
}

// An existing single-file hub snapshot is imported into the blob store on first open.
func TestOpenHubMigratesLegacySnapshot(t *testing.T) {
	state := t.TempDir()
	legacy := filepath.Join(state, "hub.json")
	old := NewHub()
	old.Push("a", Change{Path: "main.go", Content: []byte("package main\n")})
	old.Push("a", Change{Path: "gone.go", Content: []byte("x")})
	old.Push("a", Change{Path: "gone.go", Deleted: true, Base: 1})
	if err := old.Save(legacy); err != nil {
		t.Fatal(err)
	}
	h, err := OpenHub(filepath.Join(state, "hub"), legacy)
	if err != nil {
		t.Fatal(err)
	}
	if f, ok := h.Get("main.go"); !ok || string(f.Content) != "package main\n" || f.Version != 1 {
		t.Fatalf("migrated Get = %+v", f)
	}
	if f, ok := h.Get("gone.go"); !ok || !f.Deleted || f.Version != 2 {
		t.Fatalf("migrated tombstone = %+v", f)
	}
	if _, err := os.Stat(legacy); !os.IsNotExist(err) {
		t.Fatal("legacy snapshot left in place")
	}
	if _, err := os.Stat(legacy + ".migrated"); err != nil {
		t.Fatalf("legacy snapshot not kept as .migrated: %v", err)
	}
	// A reopen reads the index, not the (renamed) legacy file.
	h2, err := OpenHub(filepath.Join(state, "hub"), legacy)
	if err != nil {
		t.Fatal(err)
	}
	if f, _ := h2.Get("main.go"); string(f.Content) != "package main\n" {
		t.Fatalf("reopened after migration = %+v", f)
	}
}
