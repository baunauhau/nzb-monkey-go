package nntpDirectSearch

import (
	"sync/atomic"
	"testing"
	"time"
)

func TestWithinBoundaryTolerance(t *testing.T) {
	base := time.Date(2025, time.January, 16, 11, 0, 0, 0, time.FixedZone("CET", 3600))

	tests := []struct {
		name     string
		forFirst bool
		target   time.Time
		mean     time.Time
		tol      uint
		want     bool
	}{
		{
			name:     "first search accepts exact equality",
			forFirst: true,
			target:   base,
			mean:     base,
			tol:      60,
			want:     true,
		},
		{
			name:     "last search accepts exact equality",
			forFirst: false,
			target:   base,
			mean:     base,
			tol:      60,
			want:     true,
		},
		{
			name:     "first search accepts target shortly before mean",
			forFirst: true,
			target:   base,
			mean:     base.Add(30 * time.Second),
			tol:      60,
			want:     true,
		},
		{
			name:     "last search accepts target shortly after mean",
			forFirst: false,
			target:   base,
			mean:     base.Add(-30 * time.Second),
			tol:      60,
			want:     true,
		},
		{
			name:     "wrong side of mean is rejected",
			forFirst: false,
			target:   base,
			mean:     base.Add(30 * time.Second),
			tol:      60,
			want:     false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := withinBoundaryTolerance(tt.forFirst, tt.target, tt.mean, tt.tol)
			if got != tt.want {
				t.Fatalf("withinBoundaryTolerance(%v, %v, %v, %d) = %v, want %v", tt.forFirst, tt.target, tt.mean, tt.tol, got, tt.want)
			}
		})
	}
}

// The copies of a date lookup that lost are not cut: a cut connection keeps its slot for
// seconds, and with 8 connections none was left after a few steps.
func TestBoundariesScannerKeepsConnections(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress, f.overDates = true, true // (the classic scanner reads uncompressed)
	var n atomic.Int64
	f.xoverHook = func(a, b int) (bool, time.Duration) { // the copies answer at different times
		return false, time.Duration(n.Add(1)%3) * 20 * time.Millisecond
	}
	ds, done := newTestSearch(t, f)
	defer done()
	start := time.Now()
	for range 4 {
		if _, err := ds.BoundariesScanner(fakeEpoch.Add(20*time.Hour), fakeEpoch.Add(30*time.Hour), nil); err != nil {
			t.Fatal(err)
		}
	}
	if got := f.accepted.Load(); got > 8 {
		t.Errorf("%d connections opened, want at most the pool's 8", got)
	}
	if took := time.Since(start); took > 4*time.Second {
		t.Errorf("took %v: waited for connections", took)
	}
}
