package nntpDirectSearch

import (
	"regexp"
	"testing"
	"time"
)

// A post without a file count ("name" yEnc (1/2), no [n/N]) ends the scan once its files
// are complete and the articles around its hits are read, not at the end of the window.
func TestFastScanStopsOnUncountedPost(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	defer func(d time.Duration) { uncountedCheck = d }(uncountedCheck)
	uncountedCheck = time.Millisecond
	for _, stop := range []bool{true, false} {
		f := newFakeNNTP()
		counter := regexp.MustCompile(`^\[\d+/3\] - `)
		for n, s := range f.hits {
			f.hits[n] = counter.ReplaceAllString(s, "")
		}
		ds, done := newTestSearch(t, f)
		nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: stop}, nil)
		read := ds.GetLinesRead()
		done()
		if err != nil {
			t.Fatal(err)
		}
		checkPost(t, nzbs)
		if stop && read > 60_000 || !stop && read < uint64(f.total)-5000 {
			t.Fatalf("stop %v: %d subjects read", stop, read)
		}
		t.Logf("stop %v: %d subjects read", stop, read)
	}
}

func TestCompletenessUncounted(t *testing.T) {
	c := &completeness{posts: map[string]*postFiles{}}
	c.add(`"a.rar" yEnc (1/2)`)
	if c.uncountedDone() {
		t.Fatal("done with one of two segments")
	}
	c.add(`"a.rar" yEnc (2/2)`)
	if !c.uncountedDone() || c.complete() {
		t.Fatalf("uncountedDone %v, complete %v", c.uncountedDone(), c.complete())
	}
}
