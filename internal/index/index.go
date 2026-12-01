// Package index is a read-optimized SQLite projection of the journal (DESIGN.md §10). It is NOT the
// source of truth — the JSONL segments are — but a queryable mirror of it: full-text-ish search over
// message/agent content, per-actor recent activity, and, via the segments table, which cold archive
// holds any given seq. That last part is the point of keeping segment metadata here: an old message
// surfaced by a search also carries the archive file it lives in, so it can be fetched without
// decompressing every archive.
//
// The projection is populated by Run (backfill from the segments, then live from a journal
// subscription) and is fail-soft: if the DB can't open, the daemon simply runs without it.
package index

import (
	"context"
	"database/sql"
	"time"

	"avairy/internal/journal"

	_ "modernc.org/sqlite" // pure-Go driver (no cgo) — cross-compiles to every node
)

const schema = `
PRAGMA journal_mode=WAL;
PRAGMA busy_timeout=5000;
CREATE TABLE IF NOT EXISTS records (
	seq   INTEGER PRIMARY KEY,
	ts    TEXT,
	kind  TEXT,
	actor TEXT,
	text  TEXT
);
CREATE INDEX IF NOT EXISTS idx_records_actor ON records(actor, seq);
CREATE INDEX IF NOT EXISTS idx_records_kind  ON records(kind, seq);
CREATE TABLE IF NOT EXISTS segments (
	name      TEXT PRIMARY KEY,
	first_seq INTEGER,
	last_seq  INTEGER,
	gz        INTEGER
);
`

// Index is the SQLite projection.
type Index struct {
	db *sql.DB
}

// Open opens (creating) the SQLite projection at path. Writes are serialized to a single connection
// — the projection has one writer (Run) and its volume is modest — which sidesteps SQLite's
// concurrent-writer locking entirely.
func Open(path string) (*Index, error) {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if _, err := db.Exec(schema); err != nil {
		db.Close()
		return nil, err
	}
	return &Index{db: db}, nil
}

// Close closes the underlying database.
func (ix *Index) Close() error { return ix.db.Close() }

// Run keeps the projection current: it subscribes to the journal, backfills any records the DB is
// missing from the on-disk segments (skipping cold archives already indexed), then indexes live
// records as they arrive. It also refreshes the seq→segment map on a timer to catch rotations.
// Subscribing before backfilling means no record is missed; INSERT OR IGNORE dedups the overlap.
func (ix *Index) Run(ctx context.Context, dir string, jrnl journal.Log) {
	sub, cancel := jrnl.Subscribe()
	defer cancel()

	ix.syncSegments(dir)
	// Two backfill passes: the first indexes everything on disk; the second catches records appended
	// during the first (which may have overflowed the live subscription's buffer). Both are cheap
	// after the initial build because sealed archives already indexed are skipped by seq range.
	ix.backfill(dir)
	ix.backfill(dir)
	ix.syncSegments(dir)

	tick := time.NewTicker(30 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
			ix.syncSegments(dir)
		case rec, ok := <-sub:
			if !ok {
				return
			}
			ix.putRecord(rec.Seq, rec.Time, string(rec.Kind), rec.Actor, textFromAny(rec.Data))
		}
	}
}

// backfill indexes on-disk records the DB doesn't yet have (seq > current max), in batched
// transactions so a first-run index build over a large journal stays efficient.
func (ix *Index) backfill(dir string) {
	since := ix.maxSeq()
	const batch = 1000
	var tx *sql.Tx
	var stmt *sql.Stmt
	n := 0
	commit := func() {
		if tx != nil {
			stmt.Close()
			tx.Commit()
			tx, stmt = nil, nil
		}
	}
	defer commit()
	_ = journal.ScanSegmentsSince(dir, since, func(pr journal.PersistedRecord) error {
		if tx == nil {
			var err error
			if tx, err = ix.db.Begin(); err != nil {
				return err
			}
			if stmt, err = tx.Prepare(`INSERT OR IGNORE INTO records(seq,ts,kind,actor,text) VALUES(?,?,?,?,?)`); err != nil {
				tx.Rollback()
				tx = nil
				return err
			}
		}
		stmt.Exec(pr.Seq, pr.Time.Format(time.RFC3339Nano), string(pr.Kind), pr.Actor, extractText(pr.Data))
		if n++; n%batch == 0 {
			commit()
		}
		return nil
	})
}

// syncSegments upserts the sealed-segment seq→file map from disk (cheap — filenames only). The hot
// file is intentionally omitted: any seq not covered by a sealed range lives in journal.jsonl.
func (ix *Index) syncSegments(dir string) {
	segs, err := journal.ListSegments(dir)
	if err != nil {
		return
	}
	for _, s := range segs {
		if !s.Sealed {
			continue
		}
		gz := 0
		if s.GZ {
			gz = 1
		}
		ix.db.Exec(`INSERT INTO segments(name,first_seq,last_seq,gz) VALUES(?,?,?,?)
			ON CONFLICT(name) DO UPDATE SET first_seq=excluded.first_seq, last_seq=excluded.last_seq, gz=excluded.gz`,
			baseName(s.Path), s.First, s.Last, gz)
	}
}

func (ix *Index) putRecord(seq uint64, ts time.Time, kind, actor, text string) {
	ix.db.Exec(`INSERT OR IGNORE INTO records(seq,ts,kind,actor,text) VALUES(?,?,?,?,?)`,
		seq, ts.Format(time.RFC3339Nano), kind, actor, text)
}

func (ix *Index) maxSeq() uint64 {
	var seq sql.NullInt64
	ix.db.QueryRow(`SELECT MAX(seq) FROM records`).Scan(&seq)
	if seq.Valid {
		return uint64(seq.Int64)
	}
	return 0
}

// Hit is one search/query result. Segment is the file holding the record — a sealed cold archive
// (…​.jsonl.gz) or the hot journal.jsonl — so the full record can be fetched from durable storage.
type Hit struct {
	Seq     uint64    `json:"seq"`
	Time    time.Time `json:"time"`
	Kind    string    `json:"kind"`
	Actor   string    `json:"actor"`
	Text    string    `json:"text"`
	Segment string    `json:"segment"`
}

// Search returns up to limit records whose indexed text contains q (most recent first), each tagged
// with the segment file it lives in.
func (ix *Index) Search(q string, limit int) ([]Hit, error) {
	if limit <= 0 {
		limit = 50
	}
	rows, err := ix.db.Query(`
		SELECT r.seq, r.ts, r.kind, r.actor, r.text,
		       COALESCE((SELECT name FROM segments s WHERE r.seq BETWEEN s.first_seq AND s.last_seq LIMIT 1), ?)
		FROM records r
		WHERE r.text LIKE '%' || ? || '%'
		ORDER BY r.seq DESC LIMIT ?`, journal.HotName, q, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanHits(rows)
}

// SegmentForSeq reports which segment file holds a given seq (the hot file if no sealed archive
// covers it).
func (ix *Index) SegmentForSeq(seq uint64) (string, error) {
	var name string
	err := ix.db.QueryRow(`SELECT name FROM segments WHERE ? BETWEEN first_seq AND last_seq LIMIT 1`, seq).Scan(&name)
	if err == sql.ErrNoRows {
		return journal.HotName, nil
	}
	if err != nil {
		return "", err
	}
	return name, nil
}

func scanHits(rows *sql.Rows) ([]Hit, error) {
	var out []Hit
	for rows.Next() {
		var h Hit
		var ts string
		if err := rows.Scan(&h.Seq, &ts, &h.Kind, &h.Actor, &h.Text, &h.Segment); err != nil {
			return out, err
		}
		h.Time, _ = time.Parse(time.RFC3339Nano, ts)
		out = append(out, h)
	}
	return out, rows.Err()
}

// Prune drops the index rows for records up to seq (their journal segments were pruned), so
// search doesn't return hits whose full records are gone.
func (ix *Index) Prune(seq uint64) error {
	if _, err := ix.db.Exec(`DELETE FROM records WHERE seq <= ?`, seq); err != nil {
		return err
	}
	_, err := ix.db.Exec(`DELETE FROM segments WHERE last_seq <= ?`, seq)
	return err
}
