package journal

import (
	"bufio"
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// PersistedRecord is the on-disk form of a Record (Data as raw JSON for audit/replay).
type PersistedRecord struct {
	Seq   uint64          `json:"seq"`
	Time  time.Time       `json:"time"`
	Kind  Kind            `json:"kind"`
	Actor string          `json:"actor"`
	Data  json.RawMessage `json:"data"`
}

// File is a Log that also appends every record to a segmented, append-only JSONL store (DESIGN.md
// §10 durability + audit trail). Live reads keep typed Data via the embedded Memory; the hot
// segment ("journal.jsonl") is the durable artifact, sealed to gzipped cold archives as it grows
// (see segment.go). Full history is read back with ReadSegments/ScanSegments.
type File struct {
	*Memory
	mu       sync.Mutex
	dir      string   // state dir holding the segments
	hotPath  string   // path to the active hot segment
	w        *os.File // append handle on the hot segment
	hotBytes int64    // bytes written to the hot segment (for the rotation threshold)
	first    uint64   // first record seq in the hot segment (0 when empty)
	last     uint64   // last record seq in the hot segment
	maxBytes int64    // seal+rotate once the hot segment reaches this size
}

// OpenFile opens (creating parent dirs) the hot journal segment at path, resuming its byte count
// and seq range so a rotation after restart names the sealed archive correctly.
func OpenFile(path string) (*File, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, err
	}
	w, err := os.OpenFile(path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return nil, err
	}
	f := &File{Memory: NewMemory(), dir: filepath.Dir(path), hotPath: path, w: w, maxBytes: defaultMaxSegmentBytes}
	if err := f.initHotStats(); err != nil {
		w.Close()
		return nil, err
	}
	return f, nil
}

// initHotStats seeds hotBytes and the seq range from the existing hot segment (a one-time scan of a
// file bounded by maxBytes), so rotation names archives from the right first/last seq.
func (f *File) initHotStats() error {
	if fi, err := os.Stat(f.hotPath); err == nil {
		f.hotBytes = fi.Size()
	}
	fh, err := os.Open(f.hotPath)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer fh.Close()
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var pr PersistedRecord
		if json.Unmarshal(sc.Bytes(), &pr) != nil {
			continue
		}
		if f.first == 0 {
			f.first = pr.Seq
		}
		f.last = pr.Seq
	}
	// Continue seq from the hot file's last record, so appends after OpenFile don't restart at 1 and
	// collide even if the caller never calls Restore. (Restore later bumps it to the tail's max, which
	// is ≥ this, so the two are consistent.)
	if f.last > f.Memory.seq {
		f.Memory.seq = f.last
	}
	return sc.Err()
}

// Append records in memory and durably appends a JSONL line to the hot segment, sealing it to a
// cold archive once it crosses the size threshold.
func (f *File) Append(kind Kind, actor string, data any) Record {
	rec := f.Memory.Append(kind, actor, data)
	raw, err := json.Marshal(data)
	if err != nil {
		raw = []byte("null")
	}
	line, _ := json.Marshal(PersistedRecord{Seq: rec.Seq, Time: rec.Time, Kind: rec.Kind, Actor: rec.Actor, Data: raw})
	line = append(line, '\n')
	f.mu.Lock()
	_, _ = f.w.Write(line)
	f.hotBytes += int64(len(line))
	if f.first == 0 {
		f.first = rec.Seq
	}
	f.last = rec.Seq
	if f.maxBytes > 0 && f.hotBytes >= f.maxBytes {
		f.rotateLocked()
	}
	f.mu.Unlock()
	return rec
}

// rotateLocked seals the hot segment by renaming it to a seq-range-unique name (which can never
// clobber an existing file), opens a fresh empty hot segment, then gzip-compresses the sealed plain
// file to a cold archive. Called with f.mu held. On any failure it keeps appending to the existing
// hot file rather than losing records — the seal retries on the next threshold crossing.
//
// f.mu guards only the durable write path; f.Memory.Append (and thus live subscribers) already ran
// before the caller took the lock, so a rotation stalls disk writes briefly but never the live bus.
func (f *File) rotateLocked() {
	if f.first == 0 {
		return // nothing to seal
	}
	_ = f.w.Sync()
	if err := f.w.Close(); err != nil {
		f.reopenHot()
		return
	}
	plain := filepath.Join(f.dir, sealedPlainName(f.first, f.last))
	if err := os.Rename(f.hotPath, plain); err != nil {
		f.reopenHot() // rename failed: keep the hot file as-is
		return
	}
	// Fresh hot segment; appends can resume against it immediately.
	f.reopenHot()
	f.hotBytes = 0
	f.first = 0
	f.last = 0
	// Compress the sealed plain segment into its cold archive. The plain form stays fully readable
	// until this succeeds, so a failure (or crash) here loses nothing.
	_, _ = compressSealed(plain)
}

// reopenHot reopens the hot-segment append handle after a rotate (or a failed one).
func (f *File) reopenHot() {
	f.w, _ = os.OpenFile(f.hotPath, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
}

// Close closes the underlying hot-segment file.
func (f *File) Close() error { return f.w.Close() }

// ReadFile reads a persisted journal back in order (Data as raw JSON).
func ReadFile(path string) ([]PersistedRecord, error) {
	fh, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer fh.Close()
	var out []PersistedRecord
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var pr PersistedRecord
		if err := json.Unmarshal(sc.Bytes(), &pr); err != nil {
			return out, err
		}
		out = append(out, pr)
	}
	return out, sc.Err()
}
