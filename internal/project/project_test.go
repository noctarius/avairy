package project

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestValidID(t *testing.T) {
	for _, id := range []string{"default", "api", "a", "web-2", "0x"} {
		if !ValidID(id) {
			t.Errorf("ValidID(%q) = false, want true", id)
		}
	}
	for _, id := range []string{"", "-api", "API", "a_b", "a/b", "a.b", ".avairy", strings.Repeat("a", 64)} {
		if ValidID(id) {
			t.Errorf("ValidID(%q) = true, want false", id)
		}
	}
}

func TestSlugID(t *testing.T) {
	for in, want := range map[string]string{
		"My Repo":               "my-repo",
		"api_server.v2":         "api-server-v2",
		"--x--":                 "x",
		"...":                   "project",
		strings.Repeat("a", 70): strings.Repeat("a", 63),
	} {
		if got := SlugID(in); got != want {
			t.Errorf("SlugID(%q) = %q, want %q", in, got, want)
		}
	}
}

func mustOpen(t *testing.T, root string) *Store {
	t.Helper()
	s, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	return s
}

func TestCreateModes(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := mustOpen(t, root)
	if len(s.List()) != 0 {
		t.Fatalf("fresh workspace has projects: %+v", s.List())
	}

	// Adopting needs the subfolder to exist.
	if _, err := s.Create(ctx, Spec{ID: "api"}); !errors.Is(err, ErrNoDir) {
		t.Fatalf("adopt missing dir err = %v, want ErrNoDir", err)
	}
	if err := os.Mkdir(filepath.Join(root, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	m, err := s.Create(ctx, Spec{ID: "api", Name: "API"})
	if err != nil || m.Path != "" || s.WorkDir(m) != filepath.Join(s.Root(), "api") {
		t.Fatalf("adopt = %+v (dir %s), %v", m, s.WorkDir(m), err)
	}
	if _, err := s.Create(ctx, Spec{ID: "api"}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate err = %v, want ErrExists", err)
	}
	if _, err := s.Create(ctx, Spec{ID: "Bad"}); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("invalid id err = %v, want ErrInvalidID", err)
	}
	if _, err := s.Create(ctx, Spec{ID: "x", Init: true, Clone: "u"}); err == nil {
		t.Fatal("init+clone accepted")
	}

	// External path: absolute only, must not overlap a project or the state dir.
	ext := t.TempDir()
	if _, err := s.Create(ctx, Spec{ID: "rel", Path: "relative"}); err == nil {
		t.Fatal("relative path accepted")
	}
	if _, err := s.Create(ctx, Spec{ID: "inner", Path: filepath.Join(s.Root(), "api", "sub")}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("nested path err = %v, want ErrOverlap", err)
	}
	if _, err := s.Create(ctx, Spec{ID: "outer", Path: filepath.Dir(s.Root())}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("ancestor path err = %v, want ErrOverlap", err)
	}
	if m, err := s.Create(ctx, Spec{ID: "lib", Path: ext}); err != nil || s.WorkDir(m) != ext {
		t.Fatalf("external = %+v, %v", m, err)
	}

	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	if _, err := s.Create(ctx, Spec{ID: "fresh", Init: true}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "fresh", ".git")); err != nil {
		t.Fatalf("init didn't create a repo: %v", err)
	}
	if _, err := s.Create(ctx, Spec{ID: "copy", Clone: filepath.Join(s.Root(), "fresh")}); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "copy", ".git")); err != nil {
		t.Fatalf("clone didn't create a repo: %v", err)
	}
	if _, err := s.Create(ctx, Spec{ID: "evil", Clone: "--upload-pack=x"}); err == nil {
		t.Fatal("flag-like clone url accepted")
	}
}

func TestLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	s := mustOpen(t, root)
	if err := os.Mkdir(filepath.Join(root, "api"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, Spec{ID: "api", Name: "API"}); err != nil {
		t.Fatal(err)
	}
	desc := "the REST service"
	m, err := s.Update("api", Patch{Description: &desc})
	if err != nil || m.Description != desc || m.Name != "API" {
		t.Fatalf("Update = %+v, %v", m, err)
	}

	// Delete requires archiving first; archived projects are read-only.
	if err := s.Delete(context.Background(), "api", false, false); !errors.Is(err, ErrNotArchived) {
		t.Fatalf("Delete(active) err = %v, want ErrNotArchived", err)
	}
	if m, err = s.Archive("api"); err != nil || !m.Archived || m.ArchivedAt == nil {
		t.Fatalf("Archive = %+v, %v", m, err)
	}
	if _, err := s.Update("api", Patch{Description: &desc}); !errors.Is(err, ErrArchived) {
		t.Fatalf("Update(archived) err = %v, want ErrArchived", err)
	}

	// Metadata survives a reopen.
	s2 := mustOpen(t, root)
	if got, ok := s2.Get("api"); !ok || got.Description != desc || !got.Archived {
		t.Fatalf("reopened Get = %+v, %v", got, ok)
	}
	if m, err = s2.Unarchive("api"); err != nil || m.Archived {
		t.Fatalf("Unarchive = %+v, %v", m, err)
	}
	if _, err := s2.Archive("api"); err != nil {
		t.Fatal(err)
	}

	// Deleting keeps the project dir (the operator's code) unless asked to purge it.
	if err := s2.Delete(context.Background(), "api", false, false); err != nil {
		t.Fatal(err)
	}
	if _, ok := s2.Get("api"); ok {
		t.Fatal("deleted project still listed")
	}
	if _, err := os.Stat(s2.StateDir("api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("project state left behind: %v", err)
	}
	if _, err := os.Stat(filepath.Join(root, "api")); err != nil {
		t.Fatalf("project dir removed without purge: %v", err)
	}

	// Re-adopt the same dir, then delete with purge.
	if _, err := s2.Create(ctx, Spec{ID: "api"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s2.Archive("api"); err != nil {
		t.Fatal(err)
	}
	if err := s2.Delete(context.Background(), "api", true, false); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("purge left the project dir: %v", err)
	}
}

func TestDeleteNeverPurgesExternalDir(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	ext := t.TempDir()
	if _, err := s.Create(context.Background(), Spec{ID: "lib", Path: ext}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive("lib"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(context.Background(), "lib", true, false); err == nil {
		t.Fatal("purging an external dir succeeded")
	}
	if _, ok := s.Get("lib"); !ok {
		t.Fatal("refused purge still deleted the project")
	}
	if _, err := os.Stat(ext); err != nil {
		t.Fatalf("external dir touched: %v", err)
	}
}

func TestCurrent(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	if s.Current() != "" {
		t.Fatalf("Current() = %q on a fresh workspace", s.Current())
	}
	if err := s.SetCurrent("api"); err != nil {
		t.Fatal(err)
	}
	if got := mustOpen(t, s.Root()).Current(); got != "api" {
		t.Fatalf("Current() = %q, want api", got)
	}
}

func TestAdoptLegacy(t *testing.T) {
	root := t.TempDir()
	state := filepath.Join(root, StateDirName)
	if err := os.Mkdir(state, 0o700); err != nil {
		t.Fatal(err)
	}
	legacy := []string{"journal.jsonl", "journal-1-10.jsonl.gz", "journal-11-20.jsonl", "snapshot.json", "hub.json", "index.db", "index.db-wal"}
	global := []string{"ca.crt", "ca.key", "server.log", "join", "operator-join", ".gitignore"}
	for _, f := range append(append([]string{}, legacy...), global...) {
		if err := os.WriteFile(filepath.Join(state, f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	s := mustOpen(t, root)
	if !s.HasLegacyState() {
		t.Fatal("legacy state not detected")
	}
	// Legacy layout: core ran inside the repo, so the root itself is the project dir.
	m, err := s.AdoptLegacy("repo", root)
	if err != nil || s.WorkDir(m) != s.Root() {
		t.Fatalf("AdoptLegacy = %+v (dir %s), %v", m, s.WorkDir(m), err)
	}
	if s.HasLegacyState() {
		t.Fatal("legacy state still detected after adoption")
	}
	for _, f := range legacy {
		if _, err := os.Stat(filepath.Join(s.StateDir("repo"), f)); err != nil {
			t.Errorf("%s not moved into the project: %v", f, err)
		}
	}
	for _, f := range global {
		if _, err := os.Stat(filepath.Join(state, f)); err != nil {
			t.Errorf("core-global %s moved away: %v", f, err)
		}
	}

	// A project spanning the root leaves no room for subfolder projects.
	if err := os.Mkdir(filepath.Join(root, "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(context.Background(), Spec{ID: "web"}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("subfolder next to a root-spanning project err = %v, want ErrOverlap", err)
	}
}

func TestRootAsSingleProject(t *testing.T) {
	s := mustOpen(t, t.TempDir())
	m, err := s.Create(context.Background(), Spec{ID: "repo", Path: s.Root()})
	if err != nil || s.WorkDir(m) != s.Root() {
		t.Fatalf("root project = %+v, %v", m, err)
	}
	if err := os.Mkdir(filepath.Join(s.Root(), "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(context.Background(), Spec{ID: "web"}); !errors.Is(err, ErrOverlap) {
		t.Fatalf("subfolder in a single-project workspace err = %v, want ErrOverlap", err)
	}
}

// Purging a project dir refuses to lose uncommitted changes or commits no remote has, unless forced.
func TestPurgeRefusesUnsavedWork(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	s := mustOpen(t, t.TempDir())
	if _, err := s.Create(ctx, Spec{ID: "api", Init: true}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(s.Root(), "api", "wip.go"), []byte("package api"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Archive("api"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "api", true, false); !errors.Is(err, ErrUnsavedWork) || !strings.Contains(err.Error(), "uncommitted") {
		t.Fatalf("purge with uncommitted work err = %v", err)
	}
	if _, ok := s.Get("api"); !ok {
		t.Fatal("refused purge still deleted the project")
	}
	if err := s.Delete(ctx, "api", true, true); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("forced purge left the dir: %v", err)
	}
}

// An export holds the project's state (not the derived index) and a bundle of its repo.
func TestExport(t *testing.T) {
	if _, err := exec.LookPath("git"); err != nil {
		t.Skip("git not installed")
	}
	ctx := context.Background()
	s := mustOpen(t, t.TempDir())
	if _, err := s.Create(ctx, Spec{ID: "api", Init: true}); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(s.Root(), "api")
	if err := os.WriteFile(filepath.Join(dir, "main.go"), []byte("package main"), 0o644); err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"add", "."}, {"-c", "user.name=t", "-c", "user.email=t@t", "-c", "commit.gpgsign=false", "commit", "-qm", "init"}} {
		if out, err := exec.Command("git", append([]string{"-C", dir}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	for _, f := range []string{"journal.jsonl", "snapshot.json", "index.db"} {
		if err := os.WriteFile(filepath.Join(s.StateDir("api"), f), []byte(f), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	var buf bytes.Buffer
	if err := s.Export(ctx, "api", &buf); err != nil {
		t.Fatal(err)
	}
	gz, err := gzip.NewReader(&buf)
	if err != nil {
		t.Fatal(err)
	}
	tr := tar.NewReader(gz)
	var names []string
	for {
		h, err := tr.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names = append(names, h.Name)
	}
	got := strings.Join(names, ",")
	for _, want := range []string{"project.json", "journal.jsonl", "snapshot.json", BundleName} {
		if !strings.Contains(got, want) {
			t.Errorf("export lacks %s (has %s)", want, got)
		}
	}
	if strings.Contains(got, "index.db") {
		t.Errorf("export includes the derived index: %s", got)
	}
}

// A node-owned project has no dir on core, can change owner between nodes, and can't be purged.
func TestOwnedProject(t *testing.T) {
	ctx := context.Background()
	s := mustOpen(t, t.TempDir())
	if _, err := s.Create(ctx, Spec{ID: "api", Owner: "laptop", Init: true}); err == nil {
		t.Fatal("owner combined with init accepted")
	}
	m, err := s.Create(ctx, Spec{ID: "api", Owner: "laptop"})
	if err != nil || m.Owner != "laptop" || s.WorkDir(m) != "" {
		t.Fatalf("owned create = %+v (dir %q), %v", m, s.WorkDir(m), err)
	}
	if _, err := os.Stat(filepath.Join(s.Root(), "api")); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("an owned project got a dir on core")
	}
	other := "desktop"
	if m, err = s.Update("api", Patch{Owner: &other}); err != nil || m.Owner != "desktop" {
		t.Fatalf("change owner = %+v, %v", m, err)
	}
	if err := os.Mkdir(filepath.Join(s.Root(), "web"), 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Create(ctx, Spec{ID: "web"}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Update("web", Patch{Owner: &other}); err == nil {
		t.Fatal("a core-dir project was handed to a node")
	}
	var buf bytes.Buffer
	if err := s.Export(ctx, "api", &buf); err != nil {
		t.Fatalf("export of an owned project: %v", err)
	}
	if _, err := s.Archive("api"); err != nil {
		t.Fatal(err)
	}
	if err := s.Delete(ctx, "api", true, true); err == nil {
		t.Fatal("purging an owned project's (non-existent) dir succeeded")
	}
	if err := s.Delete(ctx, "api", false, false); err != nil {
		t.Fatal(err)
	}
}
