package index

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"avairy/internal/journal"
)

// Backfill indexes on-disk journal records; Search finds them by content and tags each with the
// segment file it lives in.
func TestBackfillAndSearch(t *testing.T) {
	dir := t.TempDir()
	jf, err := journal.OpenFile(filepath.Join(dir, journal.HotName))
	if err != nil {
		t.Fatal(err)
	}
	jf.Append(journal.KindMessage, "alice", map[string]any{"Body": "hello world"})
	jf.Append(journal.KindMessage, "bob", map[string]any{"Body": "goodbye now"})
	jf.Append(journal.KindNote, "carol", map[string]any{"Key": "k", "Text": "hello again"})
	jf.Close()

	ix, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.backfill(dir)
	ix.syncSegments(dir)

	hits, err := ix.Search("hello", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 2 {
		t.Fatalf("search 'hello' returned %d hits, want 2: %+v", len(hits), hits)
	}
	// Most-recent-first: the note (seq 3) precedes alice's message (seq 1).
	if hits[0].Seq != 3 || hits[0].Actor != "carol" {
		t.Fatalf("expected newest hit first (seq 3 carol), got %+v", hits[0])
	}
	// Everything is still in the hot file (nothing sealed), so the segment is journal.jsonl.
	for _, h := range hits {
		if h.Segment != journal.HotName {
			t.Fatalf("unsealed record should map to the hot file, got %q", h.Segment)
		}
	}
}

// Live records appended after backfill are indexed by putRecord (the path Run drives).
func TestLiveInsertAndSearch(t *testing.T) {
	ix, err := Open(filepath.Join(t.TempDir(), "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.putRecord(5, time.Now(), "message", "dave", "findme please")
	hits, err := ix.Search("findme", 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(hits) != 1 || hits[0].Seq != 5 || hits[0].Actor != "dave" {
		t.Fatalf("live insert not searchable: %+v", hits)
	}
}

// The segments table maps a seq to the sealed archive that holds it; a seq past every sealed range
// resolves to the hot file.
func TestSegmentForSeq(t *testing.T) {
	dir := t.TempDir()
	// A sealed segment name encodes its range; ListSegments reads the range from the name only, so an
	// empty file is enough to register the mapping.
	if err := os.WriteFile(filepath.Join(dir, "journal-1-100.jsonl.gz"), []byte{}, 0o644); err != nil {
		t.Fatal(err)
	}
	ix, err := Open(filepath.Join(dir, "index.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer ix.Close()
	ix.syncSegments(dir)

	if name, _ := ix.SegmentForSeq(50); name != "journal-1-100.jsonl.gz" {
		t.Fatalf("seq 50 should map to the sealed archive, got %q", name)
	}
	if name, _ := ix.SegmentForSeq(500); name != journal.HotName {
		t.Fatalf("seq past every sealed range should map to the hot file, got %q", name)
	}
}

// Backfill is incremental: re-running it after new records only indexes the new ones (idempotent via
// the seq primary key), and the max-seq watermark advances.
func TestBackfillIncremental(t *testing.T) {
	dir := t.TempDir()
	jf, _ := journal.OpenFile(filepath.Join(dir, journal.HotName))
	jf.Append(journal.KindMessage, "a", map[string]any{"Body": "one"})
	jf.Close()

	ix, _ := Open(filepath.Join(dir, "index.db"))
	defer ix.Close()
	ix.backfill(dir)
	if got := ix.maxSeq(); got != 1 {
		t.Fatalf("after first backfill maxSeq = %d, want 1", got)
	}

	jf2, _ := journal.OpenFile(filepath.Join(dir, journal.HotName))
	jf2.Append(journal.KindMessage, "b", map[string]any{"Body": "two"})
	jf2.Close()
	ix.backfill(dir)
	if got := ix.maxSeq(); got != 2 {
		t.Fatalf("after second backfill maxSeq = %d, want 2", got)
	}
	if hits, _ := ix.Search("two", 10); len(hits) != 1 {
		t.Fatalf("incremental backfill missed the new record: %+v", hits)
	}
}
