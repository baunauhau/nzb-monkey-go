package nntpDirectSearch

import (
	"sync"
	"testing"
	"time"
)

type memDateCache struct {
	mu  sync.Mutex
	pts map[string][]DatePoint
}

func (c *memDateCache) Points(group string) []DatePoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	return append([]DatePoint(nil), c.pts[group]...)
}

func (c *memDateCache) Add(group string, points []DatePoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.pts == nil {
		c.pts = map[string][]DatePoint{}
	}
	c.pts[group] = append(c.pts[group], points...)
}

func checkBrackets(t *testing.T, res []FastBoundary, want []uint) {
	t.Helper()
	for i, r := range res {
		if r.Low.MessageID > want[i]+bracketSlack || r.High.MessageID+bracketSlack < want[i] || r.High.MessageID-r.Low.MessageID > 200 {
			t.Errorf("target %d: bracket %d-%d for %d", i, r.Low.MessageID, r.High.MessageID, want[i])
		}
	}
}

// waitQuiet waits until the fake server got no request for 100 ms.
func waitQuiet(f *fakeNNTP) {
	for last := f.xhdrCalls.Load(); ; {
		time.Sleep(100 * time.Millisecond)
		n := f.xhdrCalls.Load()
		if n == last {
			return
		}
		last = n
	}
}

// a second search with the points of the first one needs fewer probes, same result
func TestFastBoundariesDateCache(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	c := &memDateCache{}
	ds.SetDateCache(c)
	targets := []time.Time{fakeEpoch.Add(50000 * time.Second), fakeEpoch.Add(150000 * time.Second)}
	want := []uint{50000, 150000}

	start := f.xhdrCalls.Load()
	res, err := ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	cold := f.xhdrCalls.Load() - start
	checkBrackets(t, res, want)
	if len(c.Points(ds.group)) == 0 {
		t.Fatal("nothing cached")
	}

	// nearby targets, as for the next search in the same days; probes of the first search
	// still running finish first (they are left to finish and must not count here)
	waitQuiet(f)
	targets = []time.Time{fakeEpoch.Add(52000 * time.Second), fakeEpoch.Add(148000 * time.Second)}
	want = []uint{52000, 148000}
	start = f.xhdrCalls.Load()
	res, err = ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	warm := f.xhdrCalls.Load() - start
	checkBrackets(t, res, want)
	t.Logf("probes: %d without cache, %d with cache", cold, warm)
	// the count without cache depends on the order the answers come in (66-280 seen),
	// with cache mostly 44-78, once in about 100 runs up to 118: check that the second
	// search starts from the cache and stays low
	for i, r := range res {
		if !r.FromCache {
			t.Errorf("target %d: not started from the cache", i)
		}
	}
	if warm > 160 {
		t.Errorf("cache did not save probes: %d with cache, %d without", warm, cold)
	}
}

// wrong cached dates (shifted by a day) must not change the result
func TestFastBoundariesWrongDateCache(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	c := &memDateCache{}
	for n := uint(10000); n < 200000; n += 10000 {
		c.Add("alt.binaries.test", []DatePoint{{Article: n, Date: fakeEpoch.Add(time.Duration(n)*time.Second + 24*time.Hour)}})
	}
	ds.SetDateCache(c)
	targets := []time.Time{fakeEpoch.Add(50000 * time.Second), fakeEpoch.Add(150000 * time.Second)}
	res, err := ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkBrackets(t, res, []uint{50000, 150000})
}

// bracketSlack: dates scatter (skewed articles), so a bracket may sit a few articles off
const bracketSlack = 20
