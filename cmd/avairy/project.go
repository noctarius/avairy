package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"avairy/internal/board"
	"avairy/internal/bus"
	"avairy/internal/journal"
	"avairy/internal/mcp"
	"avairy/internal/project"
)

// journalRingCapacity is the live in-memory journal tail per project; older history is read from the
// on-disk segments on demand.
const journalRingCapacity = 20000

// coreProject is one project's runtime on core: its journal, bus, task board, blackboard and MCP
// server, all backed by the project's own state dir (PROPOSAL-MULTI-PROJECT.md §1). Agents reach a
// project through its MCP server, so addressing, inboxes and tools are scoped to the project.
type coreProject struct {
	meta    project.Meta
	dir     string // state dir: journal segments, snapshot.json, hub.json, index.db
	workDir string // the project dir: seeded into the hub, synced both ways, the canonical repo

	jrnl   journal.Log
	jf     *journal.File // nil when the journal couldn't be opened on disk (memory-only)
	bus    *bus.Bus
	board  *board.Board
	mcpSrv *mcp.Server

	snapSeq atomic.Uint64 // journal seq the last saved (or loaded) board snapshot covers
}

func (p *coreProject) snapshotPath() string {
	return filepath.Join(p.dir, "snapshot.json")
}

// hubPath is the pre-blob-store single-file hub snapshot, imported into hubDir on first open.
func (p *coreProject) hubPath() string {
	return filepath.Join(p.dir, "hub.json")
}

// hubDir holds the blob-backed hub: its index and the content-addressed blobs.
func (p *coreProject) hubDir() string {
	return filepath.Join(p.dir, "hub")
}

func (p *coreProject) indexPath() string {
	return filepath.Join(p.dir, "index.db")
}

// Close releases the project's durable journal.
func (p *coreProject) Close() {
	if p.jf != nil {
		p.jf.Close()
	}
}

// selectProject decides which project core opens, in order:
//
//  1. leftover pre-multi-project state in .avairy is adopted into a project first (named by
//     --project, else after the --workspace dir or the workspace root). Its project dir is
//     --workspace if given, else the root itself when the root is a git repo (core ran inside the
//     repo it served), else <root>/<id>;
//  2. --project <id>;
//  3. --workspace <dir>: the project whose dir that is, else a new one for it (id from the dir name;
//     a subfolder of the root, or an external path);
//  4. the project core opened last;
//  5. the only active project.
func selectProject(store *project.Store, projectID, workspaceDir string) (project.Meta, error) {
	ctx := context.Background()
	var wsAbs string
	if workspaceDir != "" {
		abs, err := filepath.Abs(workspaceDir)
		if err != nil {
			return project.Meta{}, err
		}
		wsAbs = abs
	}

	if store.HasLegacyState() {
		id, dir := projectID, wsAbs
		if dir == "" {
			if id == "" {
				id = project.SlugID(filepath.Base(store.Root()))
			}
			dir = filepath.Join(store.Root(), id)
			if isGitRepo(store.Root()) {
				dir = store.Root()
			} else if err := os.MkdirAll(dir, 0o755); err != nil {
				return project.Meta{}, err
			}
		} else if id == "" {
			id = project.SlugID(filepath.Base(dir))
		}
		m, err := store.AdoptLegacy(id, dir)
		if err != nil {
			return project.Meta{}, fmt.Errorf("adopt legacy state into project %s: %w", id, err)
		}
		fmt.Fprintf(os.Stderr, "avairy: moved this core's existing state into project %q (dir %s)\n", m.ID, store.WorkDir(m))
		return m, nil
	}

	if projectID != "" {
		m, ok := store.Get(projectID)
		if !ok {
			return project.Meta{}, fmt.Errorf("%w: %s", project.ErrNotFound, projectID)
		}
		if wsAbs != "" && store.WorkDir(m) != wsAbs {
			return project.Meta{}, fmt.Errorf("project %s lives in %s, not --workspace %s", m.ID, store.WorkDir(m), wsAbs)
		}
		return m, nil
	}

	if wsAbs != "" {
		for _, m := range store.List() {
			if store.WorkDir(m) == wsAbs {
				return m, nil
			}
		}
		m, err := store.Create(ctx, project.Spec{ID: project.SlugID(filepath.Base(wsAbs)), Path: wsAbs})
		if err != nil {
			return project.Meta{}, fmt.Errorf("register --workspace %s as a project: %w", wsAbs, err)
		}
		fmt.Fprintf(os.Stderr, "avairy: registered %s as project %q\n", wsAbs, m.ID)
		return m, nil
	}

	if cur := store.Current(); cur != "" {
		if m, ok := store.Get(cur); ok && !m.Archived {
			return m, nil
		}
	}
	var active []string
	var only project.Meta
	for _, m := range store.List() {
		if !m.Archived {
			active = append(active, m.ID)
			only = m
		}
	}
	switch len(active) {
	case 1:
		return only, nil
	case 0:
		return project.Meta{}, fmt.Errorf("no project to open in %s — create one here with `avairy project create <id> --init | --clone <url> | --path <dir>`, or pass --workspace <dir>", store.Root())
	default:
		return project.Meta{}, fmt.Errorf("several projects in %s (%s) — pick one with --project <id>", store.Root(), strings.Join(active, ", "))
	}
}

func isGitRepo(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, ".git"))
	return err == nil
}

// openCoreProject opens project m's durable, segmented journal (DESIGN.md §10; memory-only if that
// fails), builds its bus/board/MCP server on it, and resumes the board + blackboard from the last
// snapshot plus the journal tail after it.
func openCoreProject(store *project.Store, m project.Meta, pr *progress) (*coreProject, error) {
	if m.Archived {
		return nil, fmt.Errorf("%w: %s (unarchive it first)", project.ErrArchived, m.ID)
	}
	p := &coreProject{meta: m, dir: store.StateDir(m.ID), workDir: store.WorkDir(m)}
	if m.Owner != "" {
		// A node owns the repo: core keeps the hub only, there's no dir to check.
	} else if fi, err := os.Stat(p.workDir); err != nil || !fi.IsDir() {
		return nil, errors.Join(fmt.Errorf("project %s: dir %s is missing", m.ID, p.workDir), err)
	}
	return openProjectState(store, m, pr)
}

// openCoreProjectState opens a project's journal and views without running it — also an archived
// one, or one whose dir is gone (offline history clearing).
func openCoreProjectState(store *project.Store, m project.Meta) (*coreProject, error) {
	return openProjectState(store, m, nil)
}

// openProjectState opens project m's journal, bus, board and MCP server from its state dir.
func openProjectState(store *project.Store, m project.Meta, pr *progress) (*coreProject, error) {
	p := &coreProject{meta: m, dir: store.StateDir(m.ID), workDir: store.WorkDir(m)}

	p.jrnl = journal.NewMemory()
	if f, err := journal.OpenFile(filepath.Join(p.dir, journal.HotName)); err == nil {
		f.Memory.SetCapacity(journalRingCapacity) // bound RAM: keep only the recent tail live
		p.jf = f
		p.jrnl = f
	} else {
		fmt.Fprintf(os.Stderr, "avairy: project %s: open journal (memory-only): %v\n", m.ID, err)
	}
	p.bus = bus.New(p.jrnl)
	p.board = board.New(p.jrnl)
	p.mcpSrv = mcp.NewServer(p.bus, p.board, p.jrnl)
	bb := p.mcpSrv.Blackboard()

	// Resume the materialized views from the last snapshot, then replay only the journal tail after
	// it (DESIGN.md §10) rather than the whole history — this is what bounds restart cost. Replay is
	// idempotent (last-write-wins), so when the snapshot is very recent we widen the tail back to
	// ~ring capacity, which harmlessly re-applies a few records and refills the live in-memory tail
	// for the TUI/console backfill.
	done := pr.step("%s: reading journal", m.ID)
	resumeSeq, err := board.LoadSnapshot(p.snapshotPath(), p.board, bb)
	if err != nil {
		fmt.Fprintf(os.Stderr, "avairy: project %s: load snapshot (replaying full journal): %v\n", m.ID, err)
		resumeSeq = 0
	}
	p.snapSeq.Store(resumeSeq)
	// Always reach back a full ring's worth (or to the start), however recent the snapshot: the
	// views ignore what they already hold, and the console backfill needs the live tail filled.
	readFrom := resumeSeq
	var floor uint64
	if head, _ := journal.HeadSeq(p.dir); head > journalRingCapacity {
		floor = head - journalRingCapacity
	}
	if floor < readFrom {
		readFrom = floor
	}
	tail, _ := journal.ReadSegmentsSince(p.dir, readFrom)
	p.board.Restore(tail) // rebuild the task board from the snapshot tail (§4)
	bb.Restore(tail)      // resume durable shared memory (§4/§8)
	if p.jf != nil {
		p.jf.Memory.Restore(decodeRecords(tail)) // seed the live ring from the tail
	}
	head, _ := journal.HeadSeq(p.dir)
	done("%s records, loaded the last %s", thousands(int(head)), thousands(len(tail)))
	return p, nil
}

// coreJournalCapacity is the live tail kept of the core-wide journal.
const coreJournalCapacity = 2000

// openCoreJournal opens the core-wide journal (.avairy/core/): the audit trail of what isn't any
// one project's — project lifecycle, node attach/detach, node enroll/offline. It resumes its
// sequence from the on-disk tail. nil if it can't be opened (callers treat it as optional).
func openCoreJournal() *journal.File {
	dir := filepath.Join(project.StateDirName, "core")
	f, err := journal.OpenFile(filepath.Join(dir, journal.HotName))
	if err != nil {
		fmt.Fprintln(os.Stderr, "avairy: open core journal (not recorded):", err)
		return nil
	}
	f.Memory.SetCapacity(coreJournalCapacity)
	var from uint64
	if head, _ := journal.HeadSeq(dir); head > coreJournalCapacity {
		from = head - coreJournalCapacity
	}
	tail, _ := journal.ReadSegmentsSince(dir, from)
	f.Memory.Restore(decodeRecords(tail))
	return f
}

// logOf turns an optional *journal.File into a journal.Log that is nil when the file is (avoiding a
// non-nil interface holding a nil pointer).
func logOf(f *journal.File) journal.Log {
	if f == nil {
		return nil
	}
	return f
}
