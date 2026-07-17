package journal

import "testing"

func TestMemoryRestoreSeedsHistoryAndContinuesSeq(t *testing.T) {
	m := NewMemory()
	m.Restore([]Record{
		{Seq: 1, Kind: KindSystem, Actor: "x", Data: "a"},
		{Seq: 2, Kind: KindSystem, Actor: "y", Data: "b"},
	})
	if got := m.Records(); len(got) != 2 || got[0].Data != "a" {
		t.Fatalf("restore did not seed history: %+v", got)
	}
	if r := m.Append(KindSystem, "z", "c"); r.Seq != 3 {
		t.Fatalf("append after restore got seq %d, want 3 (continue past restored)", r.Seq)
	}
}

// A bounded log keeps only the recent tail (RAM stays flat regardless of history size), but seq
// keeps advancing so durable segments and downstream consumers see a continuous sequence.
func TestMemoryRingBoundsRetention(t *testing.T) {
	m := NewMemory()
	m.SetCapacity(3)
	for i := range 10 {
		m.Append(KindSystem, "x", i)
	}
	got := m.Records()
	if len(got) != 3 {
		t.Fatalf("ring should retain 3, got %d", len(got))
	}
	if got[0].Seq != 8 || got[2].Seq != 10 {
		t.Fatalf("ring should hold the newest window (seq 8..10), got %d..%d", got[0].Seq, got[2].Seq)
	}
	if r := m.Append(KindSystem, "x", 10); r.Seq != 11 {
		t.Fatalf("seq must keep advancing past evicted records, got %d", r.Seq)
	}
}

// SetCapacity after a full Restore trims to the tail (used at startup so seeding the ring from full
// history keeps only the recent window).
func TestMemoryRestoreThenBoundTrims(t *testing.T) {
	m := NewMemory()
	m.SetCapacity(2)
	m.Restore([]Record{
		{Seq: 1, Data: "a"}, {Seq: 2, Data: "b"}, {Seq: 3, Data: "c"}, {Seq: 4, Data: "d"},
	})
	got := m.Records()
	if len(got) != 2 || got[0].Seq != 3 || got[1].Seq != 4 {
		t.Fatalf("restore into a bounded ring should keep the last 2 (seq 3,4), got %+v", got)
	}
}

// RecordsSince serves reconnect backfill from the ring and flags a gap when the client is further
// behind than the ring retains.
func TestMemoryRecordsSince(t *testing.T) {
	m := NewMemory()
	m.SetCapacity(3) // retains seq 8,9,10 after 10 appends
	for i := range 10 {
		m.Append(KindSystem, "x", i)
	}
	// A client caught up to seq 9 wants just seq 10, and the ring fully covers it.
	recs, complete := m.RecordsSince(9)
	if !complete || len(recs) != 1 || recs[0].Seq != 10 {
		t.Fatalf("since(9) = %+v complete=%v, want [10] complete", recs, complete)
	}
	// A client far behind (seq 2) can't be fully served — the record after it was evicted.
	recs, complete = m.RecordsSince(2)
	if complete {
		t.Fatalf("since(2) should report a gap (oldest retained is seq 8)")
	}
	if len(recs) != 3 || recs[0].Seq != 8 {
		t.Fatalf("since(2) should still return the retained tail 8..10, got %+v", recs)
	}
	// Caught up to the newest → nothing to send, still complete.
	if recs, complete := m.RecordsSince(10); !complete || len(recs) != 0 {
		t.Fatalf("since(10) = %+v complete=%v, want empty+complete", recs, complete)
	}
}
