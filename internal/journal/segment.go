package journal

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// The journal is stored as a series of segment files in the state dir (DESIGN.md §10). The active
// ("hot") segment is a plain append-only JSONL file, "journal.jsonl". When it crosses a size
// threshold it is sealed by RENAMING it to a seq-range-unique name, "journal-<firstSeq>-<lastSeq>.jsonl"
// — a rename can't clobber, so no data is ever overwritten and the hot file is never truncated —
// then a fresh "journal.jsonl" is opened and the sealed plain file is gzip-compressed to a cold
// archive, "journal-<firstSeq>-<lastSeq>.jsonl.gz". The seq range in the sealed name lets a reader
// (and the SQLite index) locate the segment holding any given seq without decompressing every
// archive.
//
// A crash can leave a sealed segment in its transient plain form (renamed but not yet gzipped); both
// forms are read, and ListSegments coalesces a plain/gz pair for the same range (preferring the gz).
// Records are also deduplicated by seq (monotonic skip) as a final safety net so no record is ever
// counted twice.

// HotName is the active (uncompressed) segment's file name.
const HotName = "journal.jsonl"

// defaultMaxSegmentBytes is the hot-segment size that triggers a seal+rotate (32 MiB).
const defaultMaxSegmentBytes = 32 << 20

// SegmentInfo describes one journal segment on disk.
type SegmentInfo struct {
	Path   string // path to the segment file
	First  uint64 // first record seq in the segment (0 if unknown/empty)
	Last   uint64 // last record seq in the segment (0 if unknown/empty)
	Sealed bool   // true for a sealed cold segment, false for the active hot file
	GZ     bool   // true if the segment is gzip-compressed
}

// sealedPlainName renders the sealed (pre-gzip) file name for a segment covering [first,last].
func sealedPlainName(first, last uint64) string {
	return fmt.Sprintf("journal-%d-%d.jsonl", first, last)
}

// sealedGZName renders the gzipped cold-archive file name for a segment covering [first,last].
func sealedGZName(first, last uint64) string {
	return sealedPlainName(first, last) + ".gz"
}

// parseSealedName extracts the seq range and compression from a sealed segment file name, reporting
// whether it matched "journal-<first>-<last>.jsonl" or "…​.jsonl.gz". The hot "journal.jsonl" has no
// range and does not match.
func parseSealedName(name string) (first, last uint64, gz, ok bool) {
	base, isGZ := strings.CutSuffix(name, ".jsonl.gz")
	if !isGZ {
		var isPlain bool
		if base, isPlain = strings.CutSuffix(name, ".jsonl"); !isPlain {
			return 0, 0, false, false
		}
	}
	rest, hasPrefix := strings.CutPrefix(base, "journal-")
	if !hasPrefix {
		return 0, 0, false, false
	}
	if _, err := fmt.Sscanf(rest, "%d-%d", &first, &last); err != nil {
		return 0, 0, false, false
	}
	return first, last, isGZ, true
}

// ListSegments returns the journal segments in dir, sealed cold segments first (ascending by first
// seq) then the hot file if present — the order full history replays in. When a range exists in both
// its plain and gzipped forms (a crash mid-gzip, or the brief window before the plain file is
// removed), the gzip is preferred and the plain duplicate dropped.
func ListSegments(dir string) ([]SegmentInfo, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byRange := make(map[[2]uint64]SegmentInfo)
	for _, e := range entries {
		if e.IsDir() {
			continue
		}
		first, last, gz, ok := parseSealedName(e.Name())
		if !ok {
			continue
		}
		key := [2]uint64{first, last}
		// Prefer the gzip form when both exist for the same range.
		if prev, dup := byRange[key]; dup && prev.GZ && !gz {
			continue
		}
		byRange[key] = SegmentInfo{Path: filepath.Join(dir, e.Name()), First: first, Last: last, Sealed: true, GZ: gz}
	}
	sealed := make([]SegmentInfo, 0, len(byRange))
	for _, s := range byRange {
		sealed = append(sealed, s)
	}
	sort.Slice(sealed, func(i, j int) bool {
		return sealed[i].First < sealed[j].First
	})
	if hot := filepath.Join(dir, HotName); fileExists(hot) {
		sealed = append(sealed, SegmentInfo{Path: hot, Sealed: false})
	}
	return sealed, nil
}

func fileExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// HeadSeq returns the highest record seq stored in dir's segments (0 if none) without loading full
// history: the hot file's last seq, or — if the hot file is absent/empty — the newest sealed
// segment's Last (from its name).
func HeadSeq(dir string) (uint64, error) {
	segs, err := ListSegments(dir)
	if err != nil {
		return 0, err
	}
	if len(segs) == 0 {
		return 0, nil
	}
	last := segs[len(segs)-1]
	if last.Sealed {
		return last.Last, nil
	}
	var maxSeq uint64
	err = scanSegmentFile(last.Path, false, &maxSeq, func(PersistedRecord) error { return nil })
	if maxSeq == 0 && len(segs) >= 2 {
		return segs[len(segs)-2].Last, nil // hot file empty → fall back to the last sealed range
	}
	return maxSeq, err
}

// ScanSegments streams every persisted record in dir, in seq order across all segments, invoking fn
// for each. Records whose seq is not strictly greater than the highest already seen are skipped, so
// benign duplication from a crash mid-rotate never double-counts. fn returning an error stops the
// scan and is propagated.
func ScanSegments(dir string, fn func(PersistedRecord) error) error {
	segs, err := ListSegments(dir)
	if err != nil {
		return err
	}
	var maxSeq uint64
	for _, seg := range segs {
		if err := scanSegmentFile(seg.Path, seg.GZ, &maxSeq, fn); err != nil {
			return err
		}
	}
	return nil
}

func scanSegmentFile(path string, gz bool, maxSeq *uint64, fn func(PersistedRecord) error) error {
	fh, err := os.Open(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	defer fh.Close()

	var r io.Reader = fh
	if gz {
		gzr, err := gzip.NewReader(fh)
		if err != nil {
			return err
		}
		defer gzr.Close()
		r = gzr
	}
	sc := bufio.NewScanner(r)
	sc.Buffer(make([]byte, 0, 64<<10), 8<<20)
	for sc.Scan() {
		if len(sc.Bytes()) == 0 {
			continue
		}
		var pr PersistedRecord
		if err := json.Unmarshal(sc.Bytes(), &pr); err != nil {
			return err
		}
		if pr.Seq <= *maxSeq {
			continue // duplicate from a crash mid-rotate — already emitted
		}
		*maxSeq = pr.Seq
		if err := fn(pr); err != nil {
			return err
		}
	}
	return sc.Err()
}

// ReadSegments reads all of dir's journal history into a slice, in seq order (sealed archives then
// the hot file), deduplicated by seq. Convenience wrapper over ScanSegments for callers that want
// the whole history at once; streaming consumers should use ScanSegments.
func ReadSegments(dir string) ([]PersistedRecord, error) {
	return ReadSegmentsSince(dir, 0)
}

// ScanSegmentsSince streams dir's journal records with Seq > since, in seq order, invoking fn for
// each. Sealed segments whose whole range is at or below since are skipped without opening (their
// seq range is in the file name), so resuming from a recent point reads only the tail — not the cold
// archives.
func ScanSegmentsSince(dir string, since uint64, fn func(PersistedRecord) error) error {
	segs, err := ListSegments(dir)
	if err != nil {
		return err
	}
	var maxSeq uint64
	for _, seg := range segs {
		if seg.Sealed && seg.Last != 0 && seg.Last <= since {
			continue // entire archive predates the cutoff — skip without decompressing
		}
		err := scanSegmentFile(seg.Path, seg.GZ, &maxSeq, func(pr PersistedRecord) error {
			if pr.Seq > since {
				return fn(pr)
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ReadSegmentsSince reads dir's journal records with Seq > since into a slice, in seq order.
func ReadSegmentsSince(dir string, since uint64) ([]PersistedRecord, error) {
	var out []PersistedRecord
	err := ScanSegmentsSince(dir, since, func(pr PersistedRecord) error {
		out = append(out, pr)
		return nil
	})
	return out, err
}

// compressSealed gzip-compresses an already-sealed plain segment (plainPath, e.g. the renamed
// "journal-<first>-<last>.jsonl") into its ".gz" cold archive, written atomically (temp + rename),
// then removes the plain file. The plain segment is fully readable throughout, so an interrupted
// compaction just leaves the plain form for the next reader — no data is at risk.
func compressSealed(plainPath string) (string, error) {
	final := plainPath + ".gz"
	dir := filepath.Dir(plainPath)

	src, err := os.Open(plainPath)
	if err != nil {
		return "", err
	}
	defer src.Close()

	tmp, err := os.CreateTemp(dir, ".avairy-seg-*.gz")
	if err != nil {
		return "", err
	}
	tmpName := tmp.Name()
	gz := gzip.NewWriter(tmp)
	if _, err := io.Copy(gz, src); err != nil {
		gz.Close()
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := gz.Close(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		os.Remove(tmpName)
		return "", err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	if err := os.Rename(tmpName, final); err != nil {
		os.Remove(tmpName)
		return "", err
	}
	// The gz is durable; drop the plain form. A failure here is harmless — ListSegments prefers the
	// gz and ignores the leftover plain duplicate.
	_ = os.Remove(plainPath)
	return final, nil
}
