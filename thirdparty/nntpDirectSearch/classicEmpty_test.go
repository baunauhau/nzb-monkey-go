package nntpDirectSearch

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

func startBoundaries(ds *DirectSearch) {
	ctx, cancel := context.WithCancel(ds.ctx)
	ds.boundariesScanner = &boundariesScanner{ctx: ctx, ctxCancel: cancel}
}

// One of the parallel tries answers a range empty (another backend), the others with its
// lines: the lines win, however fast the empty answer came.
func TestBoundariesOverviewEmptyAnswerLoses(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress = true // the classic scanner reads plain overviews
	var first atomic.Bool
	f.xoverHook = func(a, b int) (bool, time.Duration) {
		if first.CompareAndSwap(false, true) {
			return true, 0
		}
		return false, 150 * time.Millisecond
	}
	ds, done := newTestSearch(t, f)
	defer done()
	startBoundaries(ds)
	got, err := ds.overview(1, 1000)
	if err != nil || len(got) != 1000 {
		t.Fatalf("%d overviews, err %v", len(got), err)
	}
	// every try empty: the range is empty
	f.xoverHook = func(a, b int) (bool, time.Duration) { return true, 0 }
	if got, err := ds.overview(1, 1000); err != nil || len(got) != 0 {
		t.Fatalf("%d overviews, err %v", len(got), err)
	}
}

// The first articles of a group are expired although its low mark names them: the edge
// probe moves inward until it finds articles, from both ends.
func TestBoundariesEdgeProbeStepsInward(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress = true // the classic scanner reads plain overviews
	f.xoverHook = func(a, b int) (bool, time.Duration) { return b <= 2500 || a > 197_000, 0 }
	ds, done := newTestSearch(t, f)
	defer done()
	startBoundaries(ds)
	got, err := ds.edgeOverview(ds.groupFirstArticle, ds.groupFirstArticle+999, true)
	if err != nil || len(got) == 0 || got[0].MessageNumber != 2001 {
		t.Fatalf("forward: %d overviews, err %v", len(got), err)
	}
	last := ds.groupLastArticle
	got, err = ds.edgeOverview(last-999, last, false)
	if err != nil || len(got) == 0 || got[len(got)-1].MessageNumber != 197_000 {
		t.Fatalf("backward: %d overviews (last %v), err %v", len(got), got, err)
	}
	// nothing within boundaryEdgeSteps ranges: no articles
	f.xoverHook = func(a, b int) (bool, time.Duration) { return true, 0 }
	if got, err := ds.edgeOverview(1, 1000, true); err != nil || len(got) != 0 {
		t.Fatalf("all empty: %d overviews, err %v", len(got), err)
	}
}

// A server may answer a range with the next existing articles after it. Such a copy does
// not win over one that brings the range, and alone it means the range is empty.
func TestBoundariesOverviewForeignLinesLose(t *testing.T) {
	f := newFakeNNTP()
	f.noCompress = true
	var first atomic.Bool
	f.overForeign = func() bool { return first.CompareAndSwap(false, true) }
	f.xoverHook = func(a, b int) (bool, time.Duration) {
		if !first.Load() {
			return false, 0
		}
		return false, 150 * time.Millisecond
	}
	ds, done := newTestSearch(t, f)
	defer done()
	startBoundaries(ds)
	got, err := ds.overview(1, 1000)
	if err != nil || len(got) != 1000 || got[0].MessageNumber != 1 {
		t.Fatalf("%d overviews, err %v", len(got), err)
	}
	f.overForeign = func() bool { return true }
	if got, err := ds.overview(1, 1000); err != nil || len(got) != 0 {
		t.Fatalf("%d overviews, err %v", len(got), err)
	}
}
