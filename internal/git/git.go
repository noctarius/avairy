// Package git wraps the git CLI over avairy's single canonical repository, which lives only on
// core (DESIGN.md §9). Remote nodes hold synced working trees with no .git, so all history
// reads are proxied here via MCP and all history writes (commits) run here, signed with the
// operator's key — which never leaves this machine. There is no go-git dependency; we shell
// out to the user's git so its config, signing, and hooks apply exactly as on the CLI.
package git

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"sync"
)

// Repo is the canonical repository at Dir. Sign requires commits to be cryptographically
// signed (git -S); it is true in production (the design mandates signed history) and may be
// disabled in tests where no signing key is configured. WorktreeBase is where disposable
// scratch worktrees are checked out (default: a temp dir) — kept off the synced canonical tree.
type Repo struct {
	Dir          string
	Sign         bool
	WorktreeBase string

	wmu       sync.Mutex
	wseq      int
	worktrees map[string]Worktree
}

// Open returns a Repo for dir, verifying dir is inside a git work tree.
func Open(ctx context.Context, dir string, sign bool) (*Repo, error) {
	r := &Repo{Dir: dir, Sign: sign}
	if out, err := r.run(ctx, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return nil, fmt.Errorf("git: %q is not a git work tree: %v", dir, err)
	}
	return r, nil
}

// HistoryMode selects a read-only history query.
type HistoryMode string

const (
	Log   HistoryMode = "log"
	Show  HistoryMode = "show"
	Diff  HistoryMode = "diff"
	Blame HistoryMode = "blame"
)

// History runs a read-only query against the repo (DESIGN.md §9: available to any node agent
// for root-cause analysis, independent of commit rights). ref/path are optional except where
// noted; both are validated so an agent can't smuggle in flags or escape the repo.
func (r *Repo) History(ctx context.Context, mode HistoryMode, ref, path string, limit int) (string, error) {
	if err := safeArg("ref", ref); err != nil {
		return "", err
	}
	if err := safeArg("path", path); err != nil {
		return "", err
	}
	if limit <= 0 || limit > 500 {
		limit = 50
	}

	var args []string
	switch mode {
	case Log:
		args = []string{"log", "--oneline", "--decorate", "-n", strconv.Itoa(limit)}
		if ref != "" {
			args = append(args, ref)
		}
	case Show:
		if ref == "" {
			ref = "HEAD"
		}
		args = []string{"show", "--stat", ref}
	case Diff:
		args = []string{"diff"}
		if ref != "" {
			args = append(args, ref)
		}
	case Blame:
		if path == "" {
			return "", fmt.Errorf("git: blame requires a path")
		}
		args = []string{"blame", "--date=short"}
		if ref != "" {
			args = append(args, ref)
		}
	default:
		return "", fmt.Errorf("git: unknown history mode %q (want log|show|diff|blame)", mode)
	}
	if path != "" {
		args = append(args, "--", path) // "--" stops path being read as a revision/flag
	}
	return r.run(ctx, args...)
}

// Commit stages paths (or everything, when paths is empty) and creates one commit, signed when
// Sign is set (DESIGN.md §9: core-only & signed). It returns the new short hash. A no-op commit
// (nothing staged) is reported as an error rather than creating an empty commit.
func (r *Repo) Commit(ctx context.Context, paths []string, message string) (string, error) {
	if strings.TrimSpace(message) == "" {
		return "", fmt.Errorf("git: commit message is required")
	}
	add := []string{"add", "--"}
	if len(paths) == 0 {
		add = []string{"add", "-A"}
	} else {
		for _, p := range paths {
			if err := safeArg("path", p); err != nil {
				return "", err
			}
		}
		add = append(add, paths...)
	}
	if _, err := r.run(ctx, add...); err != nil {
		return "", err
	}
	if out, err := r.run(ctx, "diff", "--cached", "--quiet"); err == nil && out == "" {
		return "", fmt.Errorf("git: nothing staged to commit")
	}
	commit := []string{"commit", "-m", message}
	if r.Sign {
		commit = append(commit, "-S")
	}
	if _, err := r.run(ctx, commit...); err != nil {
		return "", err
	}
	hash, err := r.run(ctx, "rev-parse", "--short", "HEAD")
	return strings.TrimSpace(hash), err
}

// run executes git in the repo dir and returns stdout (stderr is folded into the error).
func (r *Repo) run(ctx context.Context, args ...string) (string, error) {
	return runGit(ctx, r.Dir, args...)
}

// runGit executes git in dir (cwd if empty) and returns stdout (stderr folded into the error).
func runGit(ctx context.Context, dir string, args ...string) (string, error) {
	cmd := exec.CommandContext(ctx, "git", args...)
	if dir != "" {
		cmd.Dir = dir
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	if err := cmd.Run(); err != nil {
		msg := strings.TrimSpace(stderr.String())
		if msg == "" {
			msg = err.Error()
		}
		return "", fmt.Errorf("git %s: %s", args[0], msg)
	}
	return stdout.String(), nil
}

// Bundle packs repo history into a git bundle (a single transportable file) for nodes to build
// a read-only mirror from (DESIGN.md §9). It is incremental: have is the commit shas the node
// already holds, excluded from the bundle so only new objects ship (the node supplies them as
// prerequisites on fetch). Empty have → a full bundle. Returns (nil, nil) when the node is
// already current (nothing new) or the repo has no commits.
func (r *Repo) Bundle(ctx context.Context, have []string) ([]byte, error) {
	f, err := os.CreateTemp("", "avairy-bundle-*.bundle")
	if err != nil {
		return nil, err
	}
	path := f.Name()
	f.Close()
	defer os.Remove(path)

	args := []string{"bundle", "create", path, "--all"}
	for _, h := range have {
		if safeArg("have", h) == nil && r.hasCommit(ctx, h) { // skip unknown/garbage shas
			args = append(args, "--not", h)
		}
	}
	if _, err := r.run(ctx, args...); err != nil {
		if strings.Contains(err.Error(), "empty bundle") {
			return nil, nil // node already has everything (or repo is empty)
		}
		return nil, err
	}
	return os.ReadFile(path)
}

// hasCommit reports whether sha resolves to a commit in this repo.
func (r *Repo) hasCommit(ctx context.Context, sha string) bool {
	_, err := r.run(ctx, "cat-file", "-e", sha+"^{commit}")
	return err == nil
}

// safeArg rejects empty-allowed values that would be read as flags (a leading '-'), so an agent
// can't pass e.g. ref="--upload-pack=...". Empty is allowed (caller decides if required).
func safeArg(name, v string) error {
	if strings.HasPrefix(v, "-") {
		return fmt.Errorf("git: %s %q must not start with '-'", name, v)
	}
	return nil
}

// Init creates an empty git repository in dir (created if missing).
func Init(ctx context.Context, dir string) error {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	_, err := runGit(ctx, dir, "init", "--quiet")
	return err
}

// Clone clones url into dir, which must not exist yet. Authentication is whatever git on this
// machine is configured with — avairy never handles credentials.
func Clone(ctx context.Context, url, dir string) error {
	if err := safeArg("url", url); err != nil {
		return err
	}
	_, err := runGit(ctx, "", "clone", "--quiet", "--", url, dir)
	return err
}

// UnsavedWork describes what deleting the work tree in dir would lose: uncommitted changes
// (including untracked files) and commits on local branches that no remote has. Empty means
// nothing; a dir that isn't a git work tree reports nothing.
func UnsavedWork(ctx context.Context, dir string) (string, error) {
	if out, err := runGit(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return "", nil
	}
	var parts []string
	status, err := runGit(ctx, dir, "status", "--porcelain")
	if err != nil {
		return "", err
	}
	if n := len(strings.Split(strings.TrimSpace(status), "\n")); strings.TrimSpace(status) != "" {
		parts = append(parts, fmt.Sprintf("%d uncommitted change(s)", n))
	}
	unpushed, err := runGit(ctx, dir, "log", "--branches", "--not", "--remotes", "--oneline")
	if err != nil {
		return "", err
	}
	if s := strings.TrimSpace(unpushed); s != "" {
		parts = append(parts, fmt.Sprintf("%d commit(s) not on any remote", len(strings.Split(s, "\n"))))
	}
	return strings.Join(parts, ", "), nil
}

// BundleAll writes a git bundle of every ref in the repo at dir to path. It reports false (and
// writes nothing) when dir isn't a git work tree or has no commits yet.
func BundleAll(ctx context.Context, dir, path string) (bool, error) {
	if out, err := runGit(ctx, dir, "rev-parse", "--is-inside-work-tree"); err != nil || strings.TrimSpace(out) != "true" {
		return false, nil
	}
	if _, err := runGit(ctx, dir, "rev-parse", "--verify", "--quiet", "HEAD"); err != nil {
		return false, nil // no commits yet
	}
	if _, err := runGit(ctx, dir, "bundle", "create", path, "--all"); err != nil {
		return false, err
	}
	return true, nil
}
