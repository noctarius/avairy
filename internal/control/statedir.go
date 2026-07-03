package control

import (
	"os"
	"path/filepath"
)

// EnsureStateDir creates avairy's local state directory (e.g. ".avairy") and drops a self-ignoring
// .gitignore ("*") so the directory — which holds the CA private key, the event journal, the
// file-sync hub, and session state — can never be accidentally committed to the surrounding repo.
// Idempotent: an existing .gitignore is left untouched (so a user override survives).
//
// Note: this only prevents *new* accidental tracking. If .avairy was already committed, the operator
// still needs `git rm -r --cached .avairy` once to untrack it.
func EnsureStateDir(dir string) error {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	gi := filepath.Join(dir, ".gitignore")
	if _, err := os.Stat(gi); err == nil {
		return nil // already present — don't clobber
	}
	return os.WriteFile(gi, []byte("# avairy local state — never commit (CA key, journal, hub, sessions)\n*\n"), 0o644)
}
