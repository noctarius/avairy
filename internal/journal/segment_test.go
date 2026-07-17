package journal

import (
	"compress/gzip"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
)

// Writing past the rotation threshold seals cold archives, and ReadSegments recovers the full
// history in seq order across archives + the hot file.
func TestSegmentRotationAndReadback(t *testing.T) {
	dir := t.TempDir()
	f, err := OpenFile(filepath.Join(dir, HotName))
	if err != nil {
		t.Fatal(err)
	}
	f.maxBytes = 512 // tiny threshold so a handful of records rotate

	const n = 200
	for i := range n {
		f.Append(KindMessage, "human", map[string]any{"i": i})
	}
	if err := f.Close(); err != nil {
		t.Fatal(err)
	}

	// At least one cold archive should have been sealed.
	segs, err := ListSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sealed int
	for _, s := range segs {
		if s.Sealed {
			sealed++
			if s.First == 0 || s.Last < s.First {
				t.Fatalf("sealed segment has bad range: %+v", s)
			}
		}
	}
	if sealed == 0 {
		t.Fatal("expected at least one sealed cold archive")
	}

	// Full history reads back in order, every seq exactly once.
	recs, err := ReadSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != n {
		t.Fatalf("read back %d records, want %d", len(recs), n)
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d has seq %d, want %d (order/dedup broken)", i, r.Seq, i+1)
		}
	}
}

// A crash between gzipping a cold archive and removing the plain hot content can leave the same
// seqs in both the hot file and a sealed archive; ReadSegments must emit each exactly once.
func TestReadSegmentsDedupesCrashOverlap(t *testing.T) {
	dir := t.TempDir()

	// A hot file holding seqs 1..3.
	writeJSONL(t, filepath.Join(dir, HotName), 1, 3)
	// A sealed gz archive of the SAME seqs.
	sealGZ(t, dir, 1, 3)

	recs, err := ReadSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	if len(recs) != 3 {
		t.Fatalf("expected 3 deduped records, got %d: %+v", len(recs), recs)
	}
	for i, r := range recs {
		if r.Seq != uint64(i+1) {
			t.Fatalf("record %d seq = %d, want %d", i, r.Seq, i+1)
		}
	}
}

// When a sealed range exists in both plain and gz form (crash mid-compaction), ListSegments keeps
// the gz and drops the plain duplicate, so ReadSegments emits the range once.
func TestListSegmentsPrefersGZOverPlainDuplicate(t *testing.T) {
	dir := t.TempDir()
	writeJSONL(t, filepath.Join(dir, sealedPlainName(1, 3)), 1, 3) // leftover plain
	sealGZ(t, dir, 1, 3)                                           // gz for the same range

	segs, err := ListSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	var sealed int
	for _, s := range segs {
		if s.Sealed {
			sealed++
			if !s.GZ {
				t.Fatalf("expected the gz form to win, got plain: %+v", s)
			}
		}
	}
	if sealed != 1 {
		t.Fatalf("plain+gz for one range should coalesce to 1 segment, got %d", sealed)
	}
}

func TestParseSealedName(t *testing.T) {
	if f, l, gz, ok := parseSealedName("journal-12-345.jsonl.gz"); !ok || f != 12 || l != 345 || !gz {
		t.Fatalf("gz parse = %d,%d,gz=%v,ok=%v", f, l, gz, ok)
	}
	if f, l, gz, ok := parseSealedName("journal-12-345.jsonl"); !ok || f != 12 || l != 345 || gz {
		t.Fatalf("plain parse = %d,%d,gz=%v,ok=%v", f, l, gz, ok)
	}
	for _, bad := range []string{"journal.jsonl", "other-1-2.jsonl.gz", "journal-x-y.jsonl.gz"} {
		if _, _, _, ok := parseSealedName(bad); ok {
			t.Fatalf("%q should not parse as a sealed segment", bad)
		}
	}
}

// writeJSONL writes seqs [first,last] as plain JSONL to path.
func writeJSONL(t *testing.T, path string, first, last uint64) {
	t.Helper()
	fh, err := os.Create(path)
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	for s := first; s <= last; s++ {
		line, _ := json.Marshal(PersistedRecord{Seq: s, Kind: KindMessage, Actor: "human", Data: json.RawMessage(`{}`)})
		fh.Write(append(line, '\n'))
	}
}

// sealGZ writes a gzipped cold archive for [first,last] into dir (plain staged then compressed).
func sealGZ(t *testing.T, dir string, first, last uint64) {
	t.Helper()
	plain := filepath.Join(dir, sealedPlainName(first, last))
	writeJSONL(t, plain, first, last)
	if _, err := compressSealed(plain); err != nil {
		t.Fatal(err)
	}
	fh, err := os.Open(filepath.Join(dir, sealedGZName(first, last)))
	if err != nil {
		t.Fatal(err)
	}
	defer fh.Close()
	if _, err := gzip.NewReader(fh); err != nil {
		t.Fatalf("sealed archive is not valid gzip: %v", err)
	}
}
