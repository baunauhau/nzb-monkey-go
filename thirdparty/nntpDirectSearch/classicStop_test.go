package nntpDirectSearch

import (
	"reflect"
	"testing"
	"time"
)

func TestOutwardRanges(t *testing.T) {
	cases := []struct {
		first, last, center, step uint
		want                      [][2]uint
	}{
		{1, 10, 5, 3, [][2]uint{{5, 7}, {2, 4}, {8, 10}, {1, 1}}},
		{1, 10, 1, 3, [][2]uint{{1, 3}, {4, 6}, {7, 9}, {10, 10}}}, // center = first: in order
		{1, 10, 10, 4, [][2]uint{{10, 10}, {6, 9}, {2, 5}, {1, 1}}},
		{5, 10, 99, 10, [][2]uint{{10, 10}, {5, 9}}}, // center outside: clamped
	}
	for _, c := range cases {
		if got := outwardRanges(c.first, c.last, c.center, c.step); !reflect.DeepEqual(got, c.want) {
			t.Errorf("outwardRanges(%d, %d, %d, %d) = %v, want %v", c.first, c.last, c.center, c.step, got, c.want)
		}
	}
	// every article once
	seen := map[uint]int{}
	for _, r := range outwardRanges(3, 1003, 517, 20) {
		for a := r[0]; a <= r[1]; a++ {
			seen[a]++
		}
	}
	for a := uint(3); a <= 1003; a++ {
		if seen[a] != 1 {
			t.Fatalf("article %d read %d times", a, seen[a])
		}
	}
}

// The classic scanner read outward from the post's date stops once the post is complete:
// a few of the 200 ranges instead of all of them.
func TestMessageScannerStopsWhenComplete(t *testing.T) {
	for _, stop := range []bool{true, false} {
		f := newFakeNNTP()
		f.noCompress = true
		ds, done := newTestSearch(t, f)
		ds.config.Step = 1000
		nzbs, err := ds.MessageScannerFrom("SECRET", 1, uint(f.total), 75000, stop, nil)
		done()
		if err != nil {
			t.Fatalf("stop %v: %v", stop, err)
		}
		checkPost(t, nzbs)
		n := f.xoverReqs.Load()
		if stop && n > 60 || !stop && n < 200 {
			t.Fatalf("stop %v: %d XOVER requests", stop, n)
		}
		t.Logf("stop %v: %d XOVER requests", stop, n)
	}
}

// A scan that may stop early reads small ranges, whatever the configured step.
func TestMessageScannerSmallStepWhenStopping(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress = true
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.MessageScannerFrom("SECRET", 1, uint(f.total), 75000, true, nil) // step 20,000
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	f.xoverMu.Lock()
	defer f.xoverMu.Unlock()
	for _, r := range f.xoverRanges {
		if r[1]-r[0]+1 > int(classicSearchStep) {
			t.Fatalf("range %v larger than %d", r, classicSearchStep)
		}
	}
	if !ds.FoundComplete() {
		t.Fatal("FoundComplete false after a complete post")
	}
}

// A range that keeps timing out is skipped, not the whole scan; the ranges reuse the
// connections' group instead of sending GROUP each time.
func TestMessageScannerSkipsFailingRange(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress = true
	f.xoverHook = func(a, b int) (bool, time.Duration) {
		if a <= 150_500 && 150_500 <= b {
			return false, 3 * time.Second // never a first line within the timeout
		}
		return false, 0
	}
	ds, done := newTestSearch(t, f)
	defer done()
	ds.config.Step, ds.config.OverviewTimeout = 1000, 1
	nzbs, err := ds.MessageScannerFrom("SECRET", 1, uint(f.total), 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if n := ds.GetDroppedRanges(); n != 1 {
		t.Fatalf("%d dropped ranges, want 1", n)
	}
	// 200 ranges on 8 connections (plus the reconnects after the timeouts)
	if n := f.groupCmds.Load(); n > 30 {
		t.Fatalf("%d GROUP commands", n)
	}
}
