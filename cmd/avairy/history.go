package main

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"avairy/internal/board"
	"avairy/internal/index"
	"avairy/internal/journal"
	"avairy/internal/operator"
	"avairy/internal/project"
)

// parseKeep reads how much history to keep: "" → none, "<n>" → the last n records, "<n>d" or a
// Go duration ("12h") → records from that long ago on.
func parseKeep(keep string) (records uint64, since time.Duration, err error) {
	keep = strings.TrimSpace(keep)
	switch {
	case keep == "":
		return 0, 0, nil
	case strings.HasSuffix(keep, "d"):
		n, err := strconv.Atoi(strings.TrimSuffix(keep, "d"))
		if err != nil || n <= 0 {
			return 0, 0, fmt.Errorf("bad --keep %q", keep)
		}
		return 0, time.Duration(n) * 24 * time.Hour, nil
	}
	if n, err := strconv.ParseUint(keep, 10, 64); err == nil {
		return n, 0, nil
	}
	d, err := time.ParseDuration(keep)
	if err != nil || d <= 0 {
		return 0, 0, fmt.Errorf("bad --keep %q: want a record count (2000), days (7d) or a duration (12h)", keep)
	}
	return 0, d, nil
}

// clearHistory drops project p's journal history (all of it, or all but what keep says), keeping
// its materialized state: the board snapshot is saved at the current head first, so tasks and notes
// no longer depend on the dropped records. A marker record notes who did it; the sequence goes on.
func clearHistory(p *coreProject, ix *index.Index, keep, by string) (operator.ClearResult, error) {
	if p.jf == nil {
		return operator.ClearResult{}, errors.New("this project's journal is memory-only (it couldn't be opened on disk)")
	}
	n, since, err := parseKeep(keep)
	if err != nil {
		return operator.ClearResult{}, err
	}
	head := p.jrnl.Head()
	if err := board.SaveSnapshot(p.snapshotPath(), head, p.board, p.mcpSrv.Blackboard()); err != nil {
		return operator.ClearResult{}, fmt.Errorf("save the board snapshot first: %w", err)
	}
	p.snapSeq.Store(head)

	keepFrom := head + 1
	switch {
	case n > 0 && n < head:
		keepFrom = head - n + 1
	case n > 0:
		keepFrom = 1 // keep more than there is: nothing to drop
	case since > 0:
		s, err := journal.FirstSeqSince(p.dir, time.Now().Add(-since))
		if err != nil {
			return operator.ClearResult{}, err
		}
		if s > 0 {
			keepFrom = s
		}
	}
	dropped, err := p.jf.Truncate(keepFrom)
	if err != nil {
		return operator.ClearResult{Dropped: dropped}, err
	}
	if ix != nil {
		_ = ix.Prune(keepFrom - 1)
	}
	p.jrnl.Append(journal.KindSystem, "human", map[string]any{"event": "history_cleared", "by": by, "dropped": dropped, "keptFrom": keepFrom})
	return operator.ClearResult{Dropped: dropped, KeptFrom: keepFrom}, nil
}

// clearHistoryOffline clears a project's history with no core running: it opens the project's
// state like core would (resuming the board), clears, and closes it.
func clearHistoryOffline(store *project.Store, id, keep string) (operator.ClearResult, error) {
	m, ok := store.Get(id)
	if !ok {
		return operator.ClearResult{}, fmt.Errorf("%w: %s", project.ErrNotFound, id)
	}
	p, err := openCoreProjectState(store, m)
	if err != nil {
		return operator.ClearResult{}, err
	}
	defer p.Close()
	ix, err := index.Open(p.indexPath())
	if err == nil {
		defer ix.Close()
	}
	return clearHistory(p, ix, keep, operator.OwnerName)
}

// projectHistory reads a project's journal stats (running or not).
func projectHistory(store *project.Store, id string) (journal.Stats, error) {
	if _, ok := store.Get(id); !ok {
		return journal.Stats{}, fmt.Errorf("%w: %s", project.ErrNotFound, id)
	}
	return journal.DirStats(store.StateDir(id))
}
