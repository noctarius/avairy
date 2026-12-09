package journal

import (
	"path/filepath"
	"testing"
	"time"
)

func seqs(t *testing.T, dir string) []uint64 {
	t.Helper()
	recs, err := ReadSegments(dir)
	if err != nil {
		t.Fatal(err)
	}
	var out []uint64
	for _, r := range recs {
		out = append(out, r.Seq)
	}
	return out
}

func filled(t *testing.T, n int) (*File, string) {
	t.Helper()
	dir := t.TempDir()
	f, err := OpenFile(filepath.Join(dir, HotName))
	if err != nil {
		t.Fatal(err)
	}
	f.maxBytes = 600 // several sealed segments
	for i := 0; i < n; i++ {
		f.Append(KindSystem, "t", map[string]any{"i": i})
	}
	return f, dir
}

// Truncating mid-history keeps exactly the records from keepFrom on (rewriting the segment that
// straddles it), in the ring too, and the sequence continues — also across a reopen.
func TestTruncateKeepsTail(t *testing.T) {
	f, dir := filled(t, 100)
	dropped, err := f.Truncate(60)
	if err != nil {
		t.Fatal(err)
	}
	if dropped != 59 {
		t.Fatalf("dropped %d, want 59", dropped)
	}
	marker := f.Append(KindSystem, "human", map[string]any{"event": "history_cleared"})
	if marker.Seq != 101 {
		t.Fatalf("marker seq %d, want 101", marker.Seq)
	}
	got := seqs(t, dir)
	if len(got) != 42 || got[0] != 60 || got[len(got)-1] != 101 {
		t.Fatalf("on disk: %d records %v…", len(got), got[:3])
	}
	if recs := f.Records(); recs[0].Seq != 60 {
		t.Fatalf("ring starts at %d", recs[0].Seq)
	}
	st, _ := DirStats(dir)
	if st.First != 60 || st.Head != 101 || st.Records != 42 {
		t.Fatalf("stats = %+v", st)
	}
	f.Close()
	g, err := OpenFile(filepath.Join(dir, HotName))
	if err != nil {
		t.Fatal(err)
	}
	if r := g.Append(KindSystem, "t", nil); r.Seq != 102 {
		t.Fatalf("after reopen seq %d, want 102", r.Seq)
	}
}

// Clearing everything leaves only the marker, and the head seq survives a restart.
func TestTruncateAll(t *testing.T) {
	f, dir := filled(t, 50)
	if _, err := f.Truncate(f.Head() + 1); err != nil {
		t.Fatal(err)
	}
	f.Append(KindSystem, "human", map[string]any{"event": "history_cleared"})
	if got := seqs(t, dir); len(got) != 1 || got[0] != 51 {
		t.Fatalf("on disk: %v", got)
	}
	if h, _ := HeadSeq(dir); h != 51 {
		t.Fatalf("head %d", h)
	}
	f.Close()
	g, _ := OpenFile(filepath.Join(dir, HotName))
	if r := g.Append(KindSystem, "t", nil); r.Seq != 52 {
		t.Fatalf("after reopen seq %d, want 52", r.Seq)
	}
}

func TestFirstSeqSince(t *testing.T) {
	f, dir := filled(t, 10)
	cut := time.Now()
	time.Sleep(5 * time.Millisecond)
	f.Append(KindSystem, "t", nil)
	if s, _ := FirstSeqSince(dir, cut); s != 11 {
		t.Fatalf("first since = %d, want 11", s)
	}
}
