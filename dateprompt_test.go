package main

import (
	"github.com/Tensai75/nntpDirectSearch"
	"testing"
	"time"
)

func TestParseDateHint(t *testing.T) {
	now := time.Date(2026, 12, 5, 2, 30, 0, 0, time.Local)
	cases := []struct {
		in     string
		center time.Time
		isDay  bool
		bad    bool
	}{
		{"2026-12-03", time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local), true, false},
		{"03.12.2026", time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local), true, false},
		{"yesterday", time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local), true, false},
		{"Heute", time.Date(2026, 12, 5, 12, 0, 0, 0, time.Local), true, false},
		{"3d", now.Add(-72 * time.Hour), false, false},
		{"12h", now.Add(-12 * time.Hour), false, false},
		{"90m", now.Add(-90 * time.Minute), false, false},
		{"2026-02-30", time.Time{}, false, true},
		{"2026-12-07", time.Time{}, false, true}, // future
		{"next week", time.Time{}, false, true},
	}
	for _, c := range cases {
		h, err := parseDateHint(c.in, now)
		if c.bad {
			if err == nil {
				t.Errorf("%q: expected an error, got %+v", c.in, h)
			}
			continue
		}
		if err != nil || !h.set || !h.center.Equal(c.center) || h.isDay != c.isDay {
			t.Errorf("%q: got %+v, %v; want center %v isDay %v", c.in, h, err, c.center, c.isDay)
		}
	}
}

func TestDescribeBoundary(t *testing.T) {
	b := nntpDirectSearch.FastBoundary{FromCache: true, Steps: []int8{-1, -1, -1, 1, -1}}
	if got, want := describeBoundary(b), "from cache -> too early (3x) -> too late -> too early -> fits"; got != want {
		t.Fatalf("got %q, want %q", got, want)
	}
	if got := describeBoundary(nntpDirectSearch.FastBoundary{}); got != "from server -> fits" {
		t.Fatalf("got %q", got)
	}
}
