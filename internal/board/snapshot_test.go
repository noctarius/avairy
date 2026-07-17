package board

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"avairy/internal/journal"
)

func mustJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	b, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// A snapshot round-trips board + blackboard state and its resume seq; a fresh pair loads it back to
// the same visible state without replaying the journal.
func TestSnapshotRoundTrip(t *testing.T) {
	jrnl := journal.NewMemory()
	bd := New(jrnl)
	bb := NewBlackboard(jrnl)

	tk := bd.Post("human", "build the thing", map[string]string{"os": "linux"}, nil)
	if _, err := bd.SetState(tk.ID, TaskInProgress); err != nil {
		t.Fatal(err)
	}
	bb.Write("alice", "decision/plan", "ship it")

	path := filepath.Join(t.TempDir(), "snapshot.json")
	if err := SaveSnapshot(path, jrnl.Head(), bd, bb); err != nil {
		t.Fatal(err)
	}

	// Fresh views, no journal replay — just the snapshot.
	jrnl2 := journal.NewMemory()
	bd2 := New(jrnl2)
	bb2 := NewBlackboard(jrnl2)
	resume, err := LoadSnapshot(path, bd2, bb2)
	if err != nil {
		t.Fatal(err)
	}
	if resume != jrnl.Head() {
		t.Fatalf("resume seq = %d, want %d", resume, jrnl.Head())
	}
	got, ok := bd2.Get(tk.ID)
	if !ok || got.State != TaskInProgress || got.Requires["os"] != "linux" {
		t.Fatalf("board not restored from snapshot: %+v ok=%v", got, ok)
	}
	notes := bb2.Read("decision/")
	if len(notes) != 1 || notes[0].Text != "ship it" {
		t.Fatalf("blackboard not restored from snapshot: %+v", notes)
	}

	// The id counter resumed, so a new task gets the next id (no reuse).
	if next := bd2.Post("human", "next", nil, nil); next.ID == tk.ID {
		t.Fatalf("post after snapshot reused id %s", next.ID)
	}
}

// A missing snapshot is not an error — it means "replay everything" (resume seq 0).
func TestLoadSnapshotMissing(t *testing.T) {
	bd := New(journal.NewMemory())
	bb := NewBlackboard(journal.NewMemory())
	resume, err := LoadSnapshot(filepath.Join(t.TempDir(), "nope.json"), bd, bb)
	if err != nil || resume != 0 {
		t.Fatalf("missing snapshot = resume %d err %v, want 0 nil", resume, err)
	}
}

// Loading a snapshot then replaying an overlapping tail is idempotent (last-write-wins), so the
// wider-than-necessary replay the daemon does to refill the ring is safe.
func TestSnapshotThenOverlappingReplay(t *testing.T) {
	jrnl := journal.NewMemory()
	bd := New(jrnl)
	bb := NewBlackboard(jrnl)
	tk := bd.Post("human", "t", nil, nil)
	bb.Write("a", "k", "v1")
	path := filepath.Join(t.TempDir(), "snapshot.json")
	if err := SaveSnapshot(path, jrnl.Head(), bd, bb); err != nil {
		t.Fatal(err)
	}

	bd2 := New(journal.NewMemory())
	bb2 := NewBlackboard(journal.NewMemory())
	if _, err := LoadSnapshot(path, bd2, bb2); err != nil {
		t.Fatal(err)
	}
	// Replay the same records again (as the startup tail would); state must be unchanged, not doubled.
	bd2.Restore([]journal.PersistedRecord{{Seq: 1, Kind: journal.KindTask, Data: mustJSON(t, tk)}})
	bb2.Restore([]journal.PersistedRecord{{Seq: 2, Kind: journal.KindNote, Data: mustJSON(t, Note{Key: "k", Text: "v1", Author: "a"})}})
	if len(bd2.List()) != 1 || len(bb2.Read("")) != 1 {
		t.Fatalf("overlapping replay should be idempotent: tasks=%d notes=%d", len(bd2.List()), len(bb2.Read("")))
	}
}
