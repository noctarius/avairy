package control

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestEnsureStateDir(t *testing.T) {
	dir := filepath.Join(t.TempDir(), ".avairy")
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	// A bare "*" line makes git ignore everything in the dir (CA key, journal, hub, sessions).
	b, err := os.ReadFile(filepath.Join(dir, ".gitignore"))
	if err != nil {
		t.Fatalf("no .gitignore written: %v", err)
	}
	if !slices.Contains(strings.Split(strings.TrimSpace(string(b)), "\n"), "*") {
		t.Fatalf(".gitignore should contain a bare \"*\", got %q", b)
	}

	// Idempotent: an existing (possibly user-edited) .gitignore is not clobbered.
	if err := os.WriteFile(filepath.Join(dir, ".gitignore"), []byte("custom\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := EnsureStateDir(dir); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(filepath.Join(dir, ".gitignore")); string(b) != "custom\n" {
		t.Fatalf("existing .gitignore should be left untouched, got %q", b)
	}
}
