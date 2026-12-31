package nntpDirectSearch

import "testing"

// A post spanning fewer articles than the coarse spacing is found by the finer grids: from
// 500,000 the coarse probes (every 40,000) pass the post at 70,010-70,195, the grid of
// half the pitch after that lands at 70,000.
func TestFastScanFinerProbeGrid(t *testing.T) {
	f := newFakeNNTP()
	f.total = 600000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 500000, StopWhenComplete: true, ProbeSpacing: 40000,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if a := f.xhdrArts.Load(); a > 250000 {
		t.Fatalf("read %d articles via XHDR: no probe hit", a)
	}
	t.Logf("XHDR articles %d", f.xhdrArts.Load())
}

// A link with a day only: the scan reads outward from the morning as well, and the post
// near it is found long before the outward scan from the afternoon gets there.
func TestFastScanSecondStart(t *testing.T) {
	for _, also := range []uint{72000, 0} {
		f := newFakeNNTP()
		f.hangChunk = 0
		ds, done := newTestSearch(t, f)
		nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
			Center: 150000, Also: also, StopWhenComplete: true,
		}, nil)
		done()
		if err != nil {
			t.Fatal(err)
		}
		checkPost(t, nzbs)
		a := f.xhdrArts.Load()
		if also > 0 && a > 60000 || also == 0 && a < 120000 {
			t.Fatalf("also %d: read %d articles via XHDR", also, a)
		}
		t.Logf("also %d: XHDR articles %d", also, a)
	}
}

// On a huge window (a busy group over two days) the coarse grid stays near the start: the
// post next to Center is read after a few hundred probes, not after a grid over the whole
// window (20,000 probes, 2 M articles).
func TestFastScanCoarseGridCapped(t *testing.T) {
	f := newFakeNNTP()
	f.total = 200_000_000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 70000, StopWhenComplete: true, ProbeSpacing: 10000,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if a := f.xhdrArts.Load(); a > 300000 {
		t.Fatalf("read %d articles via XHDR before the post next to the start", a)
	}
	t.Logf("XHDR articles %d", f.xhdrArts.Load())
}

// The coarse grid goes on past the probeCoarseMax probes near the center, out to the window's
// ends: with a spacing of 1,000 the first 400 probes reach 200,000 articles from 500,000,
// the post at 70,010 lies 430,000 away.
func TestFastScanCoarseGridToTheEnds(t *testing.T) {
	f := newFakeNNTP()
	f.total = 600000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 500000, StopWhenComplete: true, ProbeSpacing: 1000,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if a := f.xhdrArts.Load(); a > 250000 {
		t.Fatalf("read %d articles via XHDR: no probe hit", a)
	}
	t.Logf("XHDR articles %d", f.xhdrArts.Load())
}

// With the post's exact time, no connection waits for the coarse grid: the post at the
// center is read with fewer subjects than when every connection probes first.
func TestFastScanExactCenter(t *testing.T) {
	read := func(exact bool) int64 {
		f := newFakeNNTP()
		f.total = 2_000_000
		f.hangChunk = 0
		ds, done := newTestSearch(t, f)
		defer done()
		nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
			Center: 70000, StopWhenComplete: true, ProbeSpacing: 1000, ExactCenter: exact,
		}, nil)
		if err != nil {
			t.Fatal(err)
		}
		checkPost(t, nzbs)
		return f.xhdrArts.Load()
	}
	guess, exact := read(false), read(true)
	t.Logf("XHDR articles: center a guess %d, exact %d", guess, exact)
	if exact >= guess {
		t.Fatalf("exact center read %d articles, a guessed one %d", exact, guess)
	}
}

// After the coarse grid near the center, the rest of the coarse grid and the finer grids
// take turns: a narrow post near the center (met only by a half-pitch probe) does not
// wait for the coarse grid out to a long window's far end, nor a post at the far end for
// all of the finer grids.
func TestProbeGridTakesTurns(t *testing.T) {
	const sp = 20000
	center := uint(1_060_000)
	probes, coarse := probeGrid(center, 1, 20_000_000, sp, 400)
	if coarse != 200+52 {
		t.Fatalf("coarse grid near the center: %d probes, want 252", coarse)
	}
	idx := func(a uint) int {
		for i, p := range probes {
			if p.first <= a && a <= p.last {
				return i - coarse
			}
		}
		t.Fatalf("no probe covers article %d", a)
		return 0
	}
	near := idx(center - 990_000)   // a half-pitch probe, the 50th of its grid
	far := idx(center + 10_000_000) // the coarse grid, 300 pitches beyond its near part
	t.Logf("after the near coarse grid: near narrow post at probe %d, far post at probe %d (of %d)", near, far, len(probes)-coarse)
	if near > 250 {
		t.Errorf("the half-pitch probe near the center comes as probe %d after the coarse grid", near)
	}
	if far > 650 {
		t.Errorf("the coarse probe at the far end comes as probe %d after the coarse grid", far)
	}
}

// Skip: what an earlier round searched is neither probed nor read again, the rest is.
func TestFastScanSkip(t *testing.T) {
	f := newFakeNNTP()
	f.total = 600000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 350000, StopWhenComplete: true, ProbeSpacing: 10000, Skip: [2]uint{100001, 600000},
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if a := f.xhdrArts.Load(); a > 110000 {
		t.Fatalf("read %d articles via XHDR, only 100,000 are not skipped", a)
	}

	// the post lies in the skipped part: nothing is found
	nzbs, err = ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 350000, StopWhenComplete: true, ProbeSpacing: 10000, Skip: [2]uint{1, 590000},
	}, nil)
	if err != nil || len(nzbs) != 0 {
		t.Fatalf("%d NZBs, %v from a skipped range", len(nzbs), err)
	}
}
