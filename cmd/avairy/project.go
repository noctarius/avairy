package main

import (
	"fmt"
	"os"
	"path/filepath"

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
	meta project.Meta
	dir  string // state dir: journal segments, snapshot.json, hub.json, index.db

	jrnl   journal.Log
	jf     *journal.File // nil when the journal couldn't be opened on disk (memory-only)
	bus    *bus.Bus
	board  *board.Board
	mcpSrv *mcp.Server
}

func (p *coreProject) snapshotPath() string {
	return filepath.Join(p.dir, "snapshot.json")
}

func (p *coreProject) hubPath() string {
	return filepath.Join(p.dir, "hub.json")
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

// openCoreProject opens project id's durable, segmented journal (DESIGN.md §10; memory-only if that
// fails), builds its bus/board/MCP server on it, and resumes the board + blackboard from the last
// snapshot plus the journal tail after it.
func openCoreProject(store *project.Store, id string) (*coreProject, error) {
	meta, ok := store.Get(id)
	if !ok {
		return nil, fmt.Errorf("%w: %s", project.ErrNotFound, id)
	}
	p := &coreProject{meta: meta, dir: store.Dir(id)}

	p.jrnl = journal.NewMemory()
	if f, err := journal.OpenFile(filepath.Join(p.dir, journal.HotName)); err == nil {
		f.Memory.SetCapacity(journalRingCapacity) // bound RAM: keep only the recent tail live
		p.jf = f
		p.jrnl = f
	} else {
		fmt.Fprintf(os.Stderr, "avairy: project %s: open journal (memory-only): %v\n", id, err)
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
	resumeSeq, err := board.LoadSnapshot(p.snapshotPath(), p.board, bb)
	if err != nil {
		fmt.Fprintf(os.Stderr, "avairy: project %s: load snapshot (replaying full journal): %v\n", id, err)
		resumeSeq = 0
	}
	readFrom := resumeSeq
	if head, _ := journal.HeadSeq(p.dir); head > journalRingCapacity && head-journalRingCapacity < readFrom {
		readFrom = head - journalRingCapacity
	}
	tail, _ := journal.ReadSegmentsSince(p.dir, readFrom)
	p.board.Restore(tail) // rebuild the task board from the snapshot tail (§4)
	bb.Restore(tail)      // resume durable shared memory (§4/§8)
	if p.jf != nil {
		p.jf.Memory.Restore(decodeRecords(tail)) // seed the live ring from the tail
	}
	return p, nil
}
