package journal

import (
	"os"
	"time"
)

// Retention bounds how much sealed journal history a state dir keeps. Zero fields don't limit.
type Retention struct {
	MaxAge   time.Duration // sealed segments older than this (by seal time) are pruned
	MaxBytes int64         // oldest sealed segments are pruned while their total exceeds this
}

// Enabled reports whether r limits anything.
func (r Retention) Enabled() bool {
	return r.MaxAge > 0 || r.MaxBytes > 0
}

// PruneSegments deletes the oldest sealed segments in dir while one is older than r.MaxAge or the
// sealed total exceeds r.MaxBytes — but never a segment holding records after upTo (callers pass
// the seq their durable snapshot covers, so a restart never needs pruned history), and never the
// hot segment. It returns the highest seq pruned (0 if none).
func PruneSegments(dir string, r Retention, upTo uint64) (uint64, error) {
	if !r.Enabled() {
		return 0, nil
	}
	segs, err := ListSegments(dir)
	if err != nil {
		return 0, err
	}
	type sealed struct {
		SegmentInfo
		size int64
		mod  time.Time
	}
	var olds []sealed
	var total int64
	for _, s := range segs {
		if !s.Sealed {
			continue
		}
		fi, err := os.Stat(s.Path)
		if err != nil {
			continue
		}
		olds = append(olds, sealed{s, fi.Size(), fi.ModTime()})
		total += fi.Size()
	}
	// ListSegments returns sealed segments oldest first.
	var pruned uint64
	cutoff := time.Now().Add(-r.MaxAge)
	for i, s := range olds {
		if i == len(olds)-1 {
			// Keep the newest sealed segment: with an empty hot file it's what holds the head seq on
			// disk, and without it a restart would hand out seqs again from an older one.
			break
		}
		tooOld := r.MaxAge > 0 && s.mod.Before(cutoff)
		tooBig := r.MaxBytes > 0 && total > r.MaxBytes
		if !tooOld && !tooBig {
			break
		}
		if s.Last == 0 || s.Last > upTo {
			break // the snapshot doesn't cover it yet
		}
		if err := os.Remove(s.Path); err != nil {
			return pruned, err
		}
		total -= s.size
		pruned = s.Last
	}
	return pruned, nil
}
