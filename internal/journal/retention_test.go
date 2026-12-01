package journal

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func writeSeg(t *testing.T, dir, name string, size int, age time.Duration) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, make([]byte, size), 0o644); err != nil {
		t.Fatal(err)
	}
	mt := time.Now().Add(-age)
	if err := os.Chtimes(p, mt, mt); err != nil {
		t.Fatal(err)
	}
	return p
}

func TestPruneSegments(t *testing.T) {
	dir := t.TempDir()
	a := writeSeg(t, dir, "journal-1-10.jsonl.gz", 100, 48*time.Hour)
	b := writeSeg(t, dir, "journal-11-20.jsonl.gz", 100, 30*time.Hour)
	c := writeSeg(t, dir, "journal-21-30.jsonl.gz", 100, time.Hour)
	hot := writeSeg(t, dir, HotName, 1000, 72*time.Hour)

	// Disabled → nothing.
	if n, err := PruneSegments(dir, Retention{}, 100); err != nil || n != 0 {
		t.Fatalf("disabled prune = %d, %v", n, err)
	}
	// Age: a and b are older than a day — but the snapshot only covers up to seq 15, so b stays.
	if n, err := PruneSegments(dir, Retention{MaxAge: 24 * time.Hour}, 15); err != nil || n != 10 {
		t.Fatalf("age prune = %d, %v", n, err)
	}
	if exists(a) || !exists(b) {
		t.Fatal("age prune removed the wrong segments")
	}
	// Size: sealed total 200 > 150 → drop the oldest (b); c stays; the hot file never counts.
	if n, err := PruneSegments(dir, Retention{MaxBytes: 150}, 100); err != nil || n != 20 {
		t.Fatalf("size prune = %d, %v", n, err)
	}
	if exists(b) || !exists(c) || !exists(hot) {
		t.Fatal("size prune removed the wrong segments")
	}
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
