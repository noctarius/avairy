package project

import (
	"context"
	"os"
	"path/filepath"
	"testing"
)

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

func read(t *testing.T, path string) string {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return string(b)
}

// Adopting a repo a pre-multi-project core ran in copies its history into the new project (not the
// index, nor the old core's CA/joins), and leaves the original alone.
func TestCreateImportsLegacyState(t *testing.T) {
	ws, repo := t.TempDir(), t.TempDir()
	write(t, filepath.Join(repo, ".avairy", "journal.jsonl"), "j\n")
	write(t, filepath.Join(repo, ".avairy", "journal-1-9.jsonl.gz"), "old")
	write(t, filepath.Join(repo, ".avairy", "snapshot.json"), "{}")
	write(t, filepath.Join(repo, ".avairy", "hub.json"), "{}")
	write(t, filepath.Join(repo, ".avairy", "index.db"), "sqlite")
	write(t, filepath.Join(repo, ".avairy", "ca.key"), "secret")
	store, err := Open(ws)
	if err != nil {
		t.Fatal(err)
	}
	m, err := store.Create(context.Background(), Spec{ID: "old", Path: repo})
	if err != nil {
		t.Fatal(err)
	}
	if m.ImportedFrom != filepath.Join(repo, ".avairy") {
		t.Fatalf("ImportedFrom = %q", m.ImportedFrom)
	}
	st := store.StateDir("old")
	for _, f := range []string{"journal.jsonl", "journal-1-9.jsonl.gz", "snapshot.json", "hub.json", "project.json"} {
		if _, err := os.Stat(filepath.Join(st, f)); err != nil {
			t.Errorf("%s not in the new project: %v", f, err)
		}
	}
	for _, f := range []string{"index.db", "ca.key"} {
		if _, err := os.Stat(filepath.Join(st, f)); err == nil {
			t.Errorf("%s was imported", f)
		}
	}
	if read(t, filepath.Join(repo, ".avairy", "journal.jsonl")) != "j\n" {
		t.Fatal("original journal changed")
	}
}

// A project from an older workspace there (.avairy/projects/<id>) is imported with its whole tree.
func TestCreateImportsWorkspaceProject(t *testing.T) {
	ws, repo := t.TempDir(), t.TempDir()
	old := filepath.Join(repo, ".avairy", "projects", "api")
	write(t, filepath.Join(old, "project.json"), `{"id":"api"}`)
	write(t, filepath.Join(old, "journal.jsonl"), "j\n")
	write(t, filepath.Join(old, "hub", "index.json"), "{}")
	write(t, filepath.Join(old, "hub", "blobs", "ab", "abcd"), "blob")
	store, _ := Open(ws)
	m, err := store.Create(context.Background(), Spec{ID: "api", Path: repo})
	if err != nil {
		t.Fatal(err)
	}
	if m.ImportedFrom != old {
		t.Fatalf("ImportedFrom = %q, want %s", m.ImportedFrom, old)
	}
	if read(t, filepath.Join(store.StateDir("api"), "hub", "blobs", "ab", "abcd")) != "blob" {
		t.Fatal("hub blobs not imported")
	}
	if got, _ := store.Get("api"); got.ID != "api" {
		t.Fatal("not registered")
	}
}

func TestCreateNoImport(t *testing.T) {
	ws, repo := t.TempDir(), t.TempDir()
	write(t, filepath.Join(repo, ".avairy", "journal.jsonl"), "j\n")
	store, _ := Open(ws)
	m, err := store.Create(context.Background(), Spec{ID: "x", Path: repo, NoImport: true})
	if err != nil {
		t.Fatal(err)
	}
	if m.ImportedFrom != "" {
		t.Fatal("imported despite NoImport")
	}
	if _, err := os.Stat(filepath.Join(store.StateDir("x"), "journal.jsonl")); err == nil {
		t.Fatal("journal copied despite NoImport")
	}
}

// A workspace with several projects, none named like the new one, isn't guessed from.
func TestFindImportAmbiguous(t *testing.T) {
	repo := t.TempDir()
	write(t, filepath.Join(repo, ".avairy", "projects", "a", "journal.jsonl"), "")
	write(t, filepath.Join(repo, ".avairy", "projects", "b", "journal.jsonl"), "")
	if src := FindImport(repo, "c"); src != nil {
		t.Fatalf("FindImport = %+v, want none", src)
	}
	if src := FindImport(repo, "b"); src == nil || filepath.Base(src.Dir) != "b" {
		t.Fatalf("FindImport(b) = %+v", src)
	}
}
