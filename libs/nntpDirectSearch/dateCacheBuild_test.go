package nntpDirectSearch

import (
	"context"
	"sort"
	"testing"
	"time"
)

// building covers the span with points at most Step apart; a second build finds nothing
// left to do and probes (almost) nothing
func TestBuildDateCache(t *testing.T) {
	f := newFakeNNTP() // article n is dated fakeEpoch + n seconds
	ds, done := newTestSearch(t, f)
	defer done()
	c := &memDateCache{}
	ds.SetDateCache(c)
	opts := DateCacheBuildOptions{From: fakeEpoch.Add(20000 * time.Second), To: fakeEpoch.Add(180000 * time.Second), Step: time.Hour}
	rounds := 0
	opts.OnRound = func(points int, widest time.Duration) { rounds++ }
	probed, err := ds.BuildDateCache(ds.group, opts)
	if err != nil {
		t.Fatal(err)
	}
	pts := c.Points(ds.group)
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	var widest time.Duration
	for i := 1; i < len(pts); i++ {
		if pts[i].Date.After(opts.From) && pts[i-1].Date.Before(opts.To) {
			widest = max(widest, pts[i].Date.Sub(pts[i-1].Date))
		}
	}
	// neighbouring points at most in neighbouring hours
	if widest > 2*time.Hour || probed > 200 {
		t.Fatalf("widest gap %s, %d probes in %d rounds", widest, probed, rounds)
	}
	t.Logf("%d probes, %d rounds, %d points, widest gap %s", probed, rounds, len(pts), widest)

	again, err := ds.BuildDateCache(ds.group, opts)
	if err != nil || again > 2 {
		t.Fatalf("resume probed %d (err %v), want almost nothing", again, err)
	}
}

// a cancelled build stops and keeps what it has
func TestBuildDateCacheCancel(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	c := &memDateCache{}
	ds.SetDateCache(c)
	ctx, cancel := context.WithCancel(ds.ctx)
	ds.ctx = ctx
	opts := DateCacheBuildOptions{From: fakeEpoch, To: fakeEpoch.Add(200000 * time.Second), Step: time.Minute,
		OnRound: func(int, time.Duration) { cancel() }}
	_, err := ds.BuildDateCache(ds.group, opts)
	if err == nil || len(c.Points(ds.group)) == 0 {
		t.Fatalf("want cancelled with points kept, err %v, %d points", err, len(c.Points(ds.group)))
	}
}
