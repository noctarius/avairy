package journal

import (
	"encoding/json"
	"os"
	"path/filepath"
	"time"
)

// Stats summarizes a journal's on-disk history.
type Stats struct {
	Head     uint64    `json:"head"`     // highest seq
	First    uint64    `json:"first"`    // lowest seq still on disk (0 when empty)
	Records  uint64    `json:"records"`  // records on disk (Head-First+1, ignoring gaps)
	Bytes    int64     `json:"bytes"`    // segment bytes on disk (gzip-compressed archives count as stored)
	Segments int       `json:"segments"` // segment files
	Oldest   time.Time `json:"oldest"`   // time of the oldest record on disk
}

// DirStats reads Stats for the journal in dir without loading its history: the seq range comes
// from segment names (and the hot file), the oldest time from the first record.
func DirStats(dir string) (Stats, error) {
	segs, err := ListSegments(dir)
	if err != nil {
		return Stats{}, err
	}
	var st Stats
	for _, s := range segs {
		if fi, err := os.Stat(s.Path); err == nil {
			st.Bytes += fi.Size()
			st.Segments++
		}
	}
	// The oldest record: the first one in the first segment that has any.
	var maxSeq uint64
	for _, s := range segs {
		if err := scanSegmentFile(s.Path, s.GZ, &maxSeq, func(pr PersistedRecord) error {
			st.First, st.Oldest = pr.Seq, pr.Time
			return errStop{}
		}); err != nil {
			break
		}
	}
	st.Head, _ = HeadSeq(dir)
	if st.First > 0 && st.Head >= st.First {
		st.Records = st.Head - st.First + 1
	}
	return st, nil
}

type errStop struct{}

func (errStop) Error() string { return "stop" }

// FirstSeqSince returns the seq of the first record in dir at or after t (0 when there's none).
func FirstSeqSince(dir string, t time.Time) (uint64, error) {
	var found uint64
	stop := errStop{}
	err := ScanSegments(dir, func(pr PersistedRecord) error {
		if !pr.Time.Before(t) {
			found = pr.Seq
			return stop
		}
		return nil
	})
	if err == stop {
		err = nil
	}
	return found, err
}

// Truncate drops the journal's history before seq keepFrom: the hot segment is sealed, sealed
// segments entirely before keepFrom are deleted, and the one straddling it is rewritten to start at
// keepFrom. The live ring drops those records too. It returns how many records were dropped. The
// sequence continues (the next Append gets the next seq) — callers append a marker record right
// after, which also keeps the head seq on disk when everything was dropped.
//
// Callers must first save whatever materialized views depend on the dropped records (the board
// snapshot), since replay can no longer reach them.
func (f *File) Truncate(keepFrom uint64) (uint64, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.rotateLocked() // seal everything written so far; appends continue in a fresh hot segment
	segs, err := ListSegments(f.dir)
	if err != nil {
		return 0, err
	}
	var dropped uint64
	for _, s := range segs {
		if !s.Sealed || s.First == 0 || s.First >= keepFrom {
			continue
		}
		if s.Last < keepFrom {
			if err := os.Remove(s.Path); err != nil {
				return dropped, err
			}
			dropped += s.Last - s.First + 1
			continue
		}
		n, err := rewriteFrom(s, keepFrom)
		if err != nil {
			return dropped, err
		}
		dropped += n
	}
	f.Memory.dropBefore(keepFrom)
	return dropped, nil
}

// rewriteFrom replaces sealed segment s with one holding only its records at or after keepFrom,
// returning how many it dropped. The new segment is written (and compressed) under its own range
// name before the old one is removed, so a crash leaves at worst a duplicate range readers dedupe.
func rewriteFrom(s SegmentInfo, keepFrom uint64) (uint64, error) {
	var kept []PersistedRecord
	var dropped, maxSeq uint64
	if err := scanSegmentFile(s.Path, s.GZ, &maxSeq, func(pr PersistedRecord) error {
		if pr.Seq >= keepFrom {
			kept = append(kept, pr)
		} else {
			dropped++
		}
		return nil
	}); err != nil {
		return 0, err
	}
	if len(kept) == 0 {
		return dropped, os.Remove(s.Path)
	}
	dir := filepath.Dir(s.Path)
	plain := filepath.Join(dir, sealedPlainName(kept[0].Seq, kept[len(kept)-1].Seq))
	tmp, err := os.CreateTemp(dir, ".avairy-seg-*.jsonl")
	if err != nil {
		return 0, err
	}
	enc := json.NewEncoder(tmp)
	for _, pr := range kept {
		if err := enc.Encode(pr); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return 0, err
		}
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	if err := os.Rename(tmp.Name(), plain); err != nil {
		os.Remove(tmp.Name())
		return 0, err
	}
	if _, err := compressSealed(plain); err != nil {
		return 0, err
	}
	return dropped, os.Remove(s.Path)
}

// dropBefore removes ring records with Seq < seq.
func (m *Memory) dropBefore(seq uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := 0
	for i < len(m.records) && m.records[i].Seq < seq {
		i++
	}
	m.records = append([]Record(nil), m.records[i:]...)
}
