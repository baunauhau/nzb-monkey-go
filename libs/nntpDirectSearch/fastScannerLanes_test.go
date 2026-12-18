package nntpDirectSearch

import (
	"testing"
	"time"
)

// two lanes and a cut-off range: large chunks that stream slowly are not mistaken for
// hanging ones, the cut chunk is read in parts
func TestFastScanLanesCutChunk(t *testing.T) {
	f := newFakeNNTP()
	f.cutRange = [2]int{100001, 105000}
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, InnerChunk: 2500, OuterChunk: 10000, HedgeAfter: 100 * time.Millisecond, StallTimeout: 400 * time.Millisecond,
		Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil || stats.ChunksFailed != 0 || stats.SubjectsRead != uint64(f.total) {
		t.Fatalf("want every chunk read, err %v stats %+v", err, stats)
	}
}
