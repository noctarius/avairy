package board

import (
	"encoding/json"
	"os"
	"path/filepath"
)

// Snapshotting bounds restart cost (DESIGN.md §10). The task board and blackboard are materialized
// views over the journal; replaying the entire journal to rebuild them is what made a large journal
// unmanageable. Instead we periodically persist both views plus the journal seq they reflect. On
// restart we load the snapshot and replay only the records after that seq — a bounded tail — rather
// than all of history. Replay is idempotent (last-write-wins per task id / note key), so replaying
// a slightly wider tail than strictly needed is harmless.

// stateSnapshot is the on-disk combined snapshot: the resume seq plus each view's serialized state.
type stateSnapshot struct {
	Seq        uint64          `json:"seq"`
	Board      json.RawMessage `json:"board"`
	Blackboard json.RawMessage `json:"blackboard"`
}

// SaveSnapshot atomically writes a combined board+blackboard snapshot to path, tagged with seq (the
// journal head the views reflect — capture it before snapshotting the views so any interleaved
// mutation is merely re-applied on the next replay, never lost).
func SaveSnapshot(path string, seq uint64, b *Board, bb *Blackboard) error {
	bJSON, err := b.Snapshot()
	if err != nil {
		return err
	}
	bbJSON, err := bb.Snapshot()
	if err != nil {
		return err
	}
	blob, err := json.Marshal(stateSnapshot{Seq: seq, Board: bJSON, Blackboard: bbJSON})
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".avairy-snap-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	if _, err := tmp.Write(blob); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return err
	}
	return os.Rename(tmpName, path)
}

// LoadSnapshot restores b and bb from the snapshot at path and returns the seq to resume replay
// from. A missing snapshot returns seq 0 (replay all history), not an error.
func LoadSnapshot(path string, b *Board, bb *Blackboard) (uint64, error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return 0, nil
	}
	if err != nil {
		return 0, err
	}
	var snap stateSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		return 0, err
	}
	if len(snap.Board) > 0 {
		if err := b.LoadSnapshot(snap.Board); err != nil {
			return 0, err
		}
	}
	if len(snap.Blackboard) > 0 {
		if err := bb.LoadSnapshot(snap.Blackboard); err != nil {
			return 0, err
		}
	}
	return snap.Seq, nil
}
