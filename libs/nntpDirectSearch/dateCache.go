package nntpDirectSearch

import (
	"sort"
	"time"
)

// DatePoint: the (median) date of the articles around an article number. Article numbers
// never change on a server, so a point stays valid until the article expires.
type DatePoint struct {
	Article uint
	Date    time.Time
}

// DateCache stores date points per group between searches. FastBoundaries only uses them
// to place its first probes and checks every cached point it relies on, so a stale or wrong
// entry costs at most a round, never a wrong result. Implementations must be safe for
// concurrent use (groups are planned in parallel).
type DateCache interface {
	Points(group string) []DatePoint // any order
	Add(group string, points []DatePoint)
}

// SetDateCache enables a date cache for FastBoundaries (nil disables it).
func (ds *DirectSearch) SetDateCache(c DateCache) {
	ds.dateCache = c
}

// cachedNeighbours returns, for each target, the cached points just before and at/after it
// inside first..last (zero Article = none on that side).
func cachedNeighbours(points []DatePoint, first, last uint, targets []time.Time) (lo, hi []DatePoint) {
	var pts []DatePoint
	for _, p := range points {
		if p.Article > first && p.Article < last && !p.Date.IsZero() {
			pts = append(pts, p)
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	lo, hi = make([]DatePoint, len(targets)), make([]DatePoint, len(targets))
	for i, t := range targets {
		for _, p := range pts { // same rule as bracket(): first point at/after t bounds it above
			if !p.Date.Before(t) {
				hi[i] = p
				break
			}
			lo[i] = p
		}
	}
	return lo, hi
}
