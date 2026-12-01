package project

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestValidID(t *testing.T) {
	for _, id := range []string{"default", "api", "a", "web-2", "0x"} {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "-api", "API", "a_b", "a/b", "a.b", string(make([]byte, 64))} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
	}
}

func TestOpenCreatesDefault(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	list := s.List()
	if len(list) != 1 || list[0].ID != DefaultID {
		t.Fatalf("List() = %+v, want only the default project", list)
	}
}

func TestLifecycle(t *testing.T) {
	dir := t.TempDir()
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(Meta{ID: "Bad ID"}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("Create(invalid) err = %v, want ErrInvalidID", err)
	}
	if _, err := s.Create(Meta{ID: "api", Name: "API", Workspace: "/src/api"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(Meta{ID: "api"}); !errors.Is(err, ErrExists) {
		t.Fatalf("Create(dup) err = %v, want ErrExists", err)
	}

	desc := "the REST service"
	m, err := s.Update("api", Patch{Description: &desc})
	if err != nil || m.Description != desc || m.Name != "API" {
		t.Fatalf("Update = %+v, %v", m, err)
	}

	// Delete requires archiving first; archived projects are read-only.
	if err := s.Delete("api"); !errors.Is(err, ErrNotArchived) {
		t.Fatalf("Delete(active) err = %v, want ErrNotArchived", err)
	}
	if m, err = s.Archive("api"); err != nil || !m.Archived || m.ArchivedAt == nil {
		t.Fatalf("Archive = %+v, %v", m, err)
	}
	if _, err := s.Update("api", Patch{Description: &desc}); !errors.Is(err, ErrArchived) {
		t.Fatalf("Update(archived) err = %v, want ErrArchived", err)
	}

	// Metadata survives a reopen.
	s2, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	got, ok := s2.Get("api")
	if !ok || got.Workspace != "/src/api" || got.Description != desc || !got.Archived {
		t.Fatalf("reopened Get = %+v, %v", got, ok)
	}
	if ids := s2.List(); len(ids) != 2 || ids[0].ID != DefaultID || ids[1].ID != "api" {
		t.Fatalf("List order = %+v", ids)
	}

	if m, err = s2.Unarchive("api"); err != nil || m.Archived {
		t.Fatalf("Unarchive = %+v, %v", m, err)
	}
	if _, err := s2.Archive("api"); err != nil {
		t.Fatal(err)
	}
	if err := s2.Delete("api"); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Get("api"); ok {
		t.Fatal("deleted project still listed")
	}
	if _, err := os.Stat(s2.Dir("api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project dir left behind: %v", err)
	}
}

func TestDefaultIsProtected(t *testing.T) {
	s, err := Open(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive(DefaultID); !errors.Is(err, ErrDefault) {
		t.Fatalf("Archive(default) err = %v, want ErrDefault", err)
	}
	if err := s.Delete(DefaultID); !errors.Is(err, ErrDefault) {
		t.Fatalf("Delete(default) err = %v, want ErrDefault", err)
	}
}

func TestMigrateLegacy(t *testing.T) {
	dir := t.TempDir()
	legacy := []string{"journal.jsonl", "journal-1-10.jsonl.gz", "journal-11-20.jsonl", "snapshot.json", "hub.json", "index.db", "index.db-wal"}
	global := []string{"ca.crt", "ca.key", "server.log", "join", "operator-join", ".gitignore"}
	for _, f := range append(append([]string{}, legacy...), global...) {
		if err := os.WriteFile(filepath.Join(dir, f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s, err := Open(dir)
	if err != nil {
		t.Fatal(err)
	}
	def := s.Dir(DefaultID)
	for _, f := range legacy {
		if _, err := os.Stat(filepath.Join(def, f)); err != nil {
			t.Errorf("%s not moved into the default project: %v", f, err)
		}
		if _, err := os.Stat(filepath.Join(dir, f)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("%s still in the state dir", f)
		}
	}
	for _, f := range global {
		if _, err := os.Stat(filepath.Join(dir, f)); err != nil {
			t.Errorf("core-global %s moved away: %v", f, err)
		}
	}

	// A second open must not move anything again (e.g. a fresh global file named like legacy state
	// written by an older binary is left alone once the default project exists).
	if err := os.WriteFile(filepath.Join(dir, "hub.json"), []byte("stray"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(dir); err != nil {
		t.Fatal(err)
	}
	if raw, _ := os.ReadFile(filepath.Join(def, "hub.json")); string(raw) != "hub.json" {
		t.Fatalf("migration ran twice: default hub.json = %q", raw)
	}
}
