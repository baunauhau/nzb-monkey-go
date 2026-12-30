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
