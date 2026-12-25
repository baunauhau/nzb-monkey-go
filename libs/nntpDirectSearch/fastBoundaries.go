package nntpDirectSearch

// FastBoundaries: date -> article number for several dates at once, without rounds.
//
// Every connection runs one probe at a time. When an answer comes in, the brackets are
// updated at once and every free connection gets the next probe where it helps most:
//
//  1. a check of the ends of a nearly finished bracket (5 articles, median)
//  2. a probe inside the open bracket with the most room per probe in flight: at the
//     interpolated position of its date first, then in the middle of the widest gap
//     between known points and probes in flight
//
// The first probes: both ends of the group (5 articles each), plus
//   - with cached points around a date: nothing more (the cached points are taken as
//     provisional points; every point a bracket ends on is checked before it counts)
//   - otherwise galloping from the newest article (1k, 4k, 16k, ... back), which brackets
//     a date without knowing the posting rate; for a date older than a year also the
//     remaining connections spread evenly over the group; with a cache, a few probes for
//     the parts of the group the cache has no point in yet (so a group used again gets a
//     coarse map of about 30 points)
//
// A probe reads the Date header of one article: measured on a large provider, one article
// answers about 40 % faster than 20 and gives a quarter of the slow answers (> 3 s). A
// single date can be wrong (a repost, a wrong clock), so the ends of every bracket are
// checked again with a 5-article median before the bracket counts.
//
// Nothing waits for a slow probe: after fastProbeHedge it no longer holds its place, so
// the next free connection may probe next to it. Probes still running at the end are left
// to finish; their dates go to the date cache.
//
// A date is found once its bracket spans at most FastBoundariesMinSpan articles or the
// tolerance of time.

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tensai75/nntp"
)

// BoundariesScannerResult contains the first and last messages of a search window.
type BoundariesScannerResult struct {
	FirstMessage BoundariesScannerResultMessage
	LastMessage  BoundariesScannerResultMessage
}

// BoundariesScannerResultMessage describes a single boundary message result.
type BoundariesScannerResultMessage struct {
	MessageID uint
	Date      time.Time
}

// FastBoundary is the result for one target date: the article bracket around it.
// Use Low for the start of a search window and High for its end.
type FastBoundary struct {
	Target    time.Time
	Low, High BoundariesScannerResultMessage
	// for progress output: whether the search started from cached points, and per new
	// bracket end whether the probe was too early (-1) or too late (+1)
	FromCache bool
	Steps     []int8
}

const (
	fastProbeWindow = 20 // articles per probe of the date cache builder (median of their dates)
	dateCheckWindow = 5  // articles per check of a bracket end (and at the group ends)
	dateMapPoints   = 30 // a group's coarse map in the date cache: about this many points
	dateStall       = 20 * time.Second
	oldDate         = 365 * 24 * time.Hour // from this age on, the first probes also spread
	maxProbeCopies  = 3                    // probes of one article at the same time
)

// ErrNoDates: no probe returned a date.
var ErrNoDates = errors.New("no article dates found")

type probeResult struct {
	num  uint
	date time.Time
	ok   bool
}

// groupScope: the group a boundary search runs in, independent of the selected group, so
// several groups can be looked at in parallel.
type groupScope struct {
	name        string
	first, last uint
}

// BoundaryHooks are optional callbacks of FastBoundariesInGroupWith.
type BoundaryHooks struct {
	// Window gets bounds of the span from the first target to the second as they narrow:
	// at least min and at most max articles.
	Window func(min, max uint)
	// Cap, if set and above 0, lowers the connections used while the lookup runs (a
	// search in another group started).
	Cap *atomic.Int32
}

// FastBoundaries finds the article brackets for all targets in the current group.
func (ds *DirectSearch) FastBoundaries(targets []time.Time, tolerance time.Duration, iterationFunc func()) ([]FastBoundary, error) {
	if ds.group == "" {
		return nil, ErrNoGroupSelected
	}
	sc := groupScope{ds.group, ds.groupFirstArticle, ds.groupLastArticle}
	return ds.fastBoundaries(sc, targets, tolerance, int(ds.config.Connections), iterationFunc, BoundaryHooks{})
}

// FastBoundariesInGroup is FastBoundaries for any group without selecting it: safe to run
// for several groups at the same time. conns limits the connections it uses (0 = all);
// first and last are the group's article range.
func (ds *DirectSearch) FastBoundariesInGroup(group string, targets []time.Time, tolerance time.Duration, conns int, iterationFunc func()) (result []FastBoundary, first, last uint, err error) {
	return ds.FastBoundariesInGroupWith(group, targets, tolerance, conns, BoundaryHooks{})
}

// FastBoundariesInGroupWith is FastBoundariesInGroup with hooks.
func (ds *DirectSearch) FastBoundariesInGroupWith(group string, targets []time.Time, tolerance time.Duration, conns int, hooks BoundaryHooks) (result []FastBoundary, first, last uint, err error) {
	conn, err := ds.pool.Get(ds.ctx)
	if err != nil {
		return nil, 0, 0, err
	}
	_, f, l, err := conn.Group(group)
	ds.pool.Put(conn)
	if err != nil {
		return nil, 0, 0, err
	}
	if f >= l {
		return nil, 0, 0, ErrGroupHasNoArticles
	}
	if conns <= 0 {
		conns = int(ds.config.Connections)
	}
	sc := groupScope{group, uint(f), uint(l)}
	result, err = ds.fastBoundaries(sc, targets, tolerance, conns, nil, hooks)
	return result, sc.first, sc.last, err
}

func (ds *DirectSearch) fastBoundaries(sc groupScope, targets []time.Time, tolerance time.Duration, conns int, iterationFunc func(), hooks BoundaryHooks) ([]FastBoundary, error) {
	if len(targets) == 0 || sc.first > sc.last {
		return nil, nil
	}
	if tolerance <= 0 {
		tolerance = time.Minute
	}
	d := &dateSearch{ds: ds, sc: sc, targets: targets, tolerance: tolerance,
		first: int(sc.first), last: int(sc.last), workers: max(1, conns),
		minSpan:    max(int(ds.config.FastBoundariesMinSpan), dateCheckWindow),
		hedgeAfter: fastProbeHedge, iteration: iterationFunc, hooks: hooks,
		known: map[int]time.Time{}, checked: map[int]bool{}, probed: map[int]bool{},
		noDate: map[int]bool{}, fails: map[int]int{}, flight: map[int]flying{},
		results: make(chan dateResult), finished: make(chan struct{})}
	if d.hedgeAfter <= 0 {
		d.hedgeAfter = 1500 * time.Millisecond
	}
	defer close(d.finished)
	t0 := time.Now()
	out, err := d.run(ds.ctx)
	ds.log(fmt.Sprintf("FastBoundaries %s: %d probes (%d checks, %d map, %d first) in %s, err %v", sc.name,
		d.probes, d.checks, d.maps, d.firstProbes, time.Since(t0).Round(time.Millisecond), err))
	return out, err
}

type dateSearch struct {
	ds                *DirectSearch
	sc                groupScope
	targets           []time.Time
	tolerance         time.Duration
	first, last       int
	workers           int
	minSpan           int
	hedgeAfter        time.Duration
	iteration         func()
	hooks             BoundaryHooks
	known             map[int]time.Time // article -> date (probed, or cached until checked)
	checked           map[int]bool      // dated from a 5-article median
	probed            map[int]bool      // dated by a probe of this search (not only cached)
	noDate            map[int]bool      // probed, no date
	fails             map[int]int       // failed probes per article
	flight            map[int]flying    // probe id -> probe in flight
	nextID            int
	endKey            int // the newest end's probe
	lastMin, lastMax  int
	fromCache         []bool
	steps             [][]int8
	lastLo, lastHi    []int
	probes, checks    int
	maps, firstProbes int
	lastErr           error
	results           chan dateResult
	finished          chan struct{}
}

type flying struct {
	n     int
	start time.Time
	check bool
}

type dateResult struct {
	id, n, a, b int
	dates       []time.Time
	err         error
}

func (d *dateSearch) run(ctx context.Context) ([]FastBoundary, error) {
	cache := d.ds.dateCache
	d.fromCache = make([]bool, len(d.targets))
	d.steps = make([][]int8, len(d.targets))
	d.lastLo, d.lastHi = make([]int, len(d.targets)), make([]int, len(d.targets))
	var seed []int
	needGallop := true
	if cache != nil {
		pts := cache.Points(d.sc.name)
		for _, pt := range pts {
			if int(pt.Article) > d.first && int(pt.Article) < d.last && !pt.Date.IsZero() {
				d.known[int(pt.Article)] = pt.Date
			}
		}
		lo, hi := cachedNeighbours(pts, d.sc.first, d.sc.last, d.targets)
		needGallop = false
		for i := range d.targets {
			if lo[i].Article != 0 && hi[i].Article != 0 {
				d.fromCache[i] = true
			} else {
				needGallop = true
			}
		}
	}
	for i, t := range d.targets {
		d.lastLo[i], d.lastHi[i] = d.bracket(t)
	}
	d.launch(ctx, d.first, d.first, min(d.last, d.first+dateCheckWindow-1), true)
	// the newest end is keyed at the start of its window, so a date after the group gets a
	// bracket ending on the last article without a date ("up to the newest article")
	d.endKey = max(d.first, d.last-dateCheckWindow+1)
	d.launch(ctx, d.endKey, d.endKey, d.last, true)
	if needGallop {
		for g := 1000; g < d.last-d.first; g *= 4 {
			seed = append(seed, d.last-g)
		}
		if spread := d.workers - len(seed) - 2; spread > 0 && hasOld(d.targets, time.Now()) {
			step := float64(d.last-d.first) / float64(spread+1)
			for j := 1; j <= spread; j++ {
				seed = append(seed, d.first+int(step*float64(j)))
			}
		} else if cache != nil {
			for _, n := range d.mapGaps(max(1, d.workers/4)) {
				seed = append(seed, n)
				d.maps++
			}
		}
	}
	for _, n := range seed {
		if len(d.flight) >= d.workers {
			break
		}
		if d.copies(n, false) == 0 && n > d.first && n < d.last {
			d.launch(ctx, n, n, n, false)
		}
	}
	d.firstProbes = d.probes
	if !needGallop {
		d.fill(ctx)
	}
	tick := time.NewTicker(d.hedgeAfter / 2)
	defer tick.Stop()
	for !d.allDone() && len(d.flight) > 0 {
		select {
		case r := <-d.results:
			d.apply(r)
			d.window()
			if d.iteration != nil {
				d.iteration()
			}
		case <-tick.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		d.fill(ctx)
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if len(d.probed) == 0 {
		if d.lastErr != nil {
			return nil, d.lastErr
		}
		return nil, ErrNoDates
	}
	if cache != nil {
		cache.Add(d.sc.name, d.consistent())
	}
	out := make([]FastBoundary, len(d.targets))
	for i, t := range d.targets {
		lo, hi := d.bracket(t)
		out[i] = FastBoundary{Target: t,
			Low:       BoundariesScannerResultMessage{MessageID: uint(lo), Date: d.known[lo]},
			High:      BoundariesScannerResultMessage{MessageID: uint(hi), Date: d.known[hi]},
			FromCache: d.fromCache[i], Steps: d.steps[i]}
	}
	return out, nil
}

func hasOld(targets []time.Time, now time.Time) bool {
	for _, t := range targets {
		if now.Sub(t) > oldDate {
			return true
		}
	}
	return false
}

// window reports the bounds of the span from the first target to the second.
func (d *dateSearch) window() {
	if d.hooks.Window == nil || len(d.targets) < 2 {
		return
	}
	lo0, hi0 := d.bracket(d.targets[0])
	lo1, hi1 := d.bracket(d.targets[1])
	mn, mx := max(0, lo1-hi0), hi1-lo0+1
	if mn != d.lastMin || mx != d.lastMax {
		d.lastMin, d.lastMax = mn, mx
		d.hooks.Window(uint(mn), uint(mx))
	}
}

// width: the probes at the same time now.
func (d *dateSearch) width() int {
	if d.hooks.Cap != nil {
		if c := int(d.hooks.Cap.Load()); c > 0 {
			return min(d.workers, c)
		}
	}
	return d.workers
}

// launch starts a probe of the articles a..b for article n. Its answer goes to the
// search, or, once the search is over, to the date cache.
func (d *dateSearch) launch(ctx context.Context, n, a, b int, check bool) {
	d.nextID++
	id := d.nextID
	d.flight[id] = flying{n, time.Now(), check}
	d.probes++
	go func() {
		dates, err := d.ds.probeDateRange(ctx, d.sc.name, a, b)
		select {
		case d.results <- dateResult{id, n, a, b, dates, err}:
		case <-d.finished:
			if c := d.ds.dateCache; c != nil && err == nil && len(dates) > 0 {
				c.Add(d.sc.name, []DatePoint{{Article: uint(n), Date: medianDate(dates)}})
			}
		}
	}()
}

// probeDateRange reads the Date headers of the articles a..b on a connection of its own; a
// connection that sends nothing for dateStall is cut.
func (ds *DirectSearch) probeDateRange(ctx context.Context, group string, a, b int) ([]time.Time, error) {
	conn, err := ds.getConnIn(ctx, group)
	if err != nil {
		return nil, err
	}
	stall := time.AfterFunc(dateStall, conn.Abort)
	var dates []time.Time
	err = conn.HeaderLines("Date", a, b, func(_ int, v []byte) error {
		if t, err := nntp.ParseDate(string(v)); err == nil {
			dates = append(dates, t)
		}
		return nil
	})
	stall.Stop()
	if err != nil {
		conn.Close()
	}
	ds.pool.Put(conn)
	return dates, err
}

func medianDate(ds []time.Time) time.Time {
	sort.Slice(ds, func(a, b int) bool { return ds[a].Before(ds[b]) })
	return ds[len(ds)/2]
}

func (d *dateSearch) apply(r dateResult) {
	delete(d.flight, r.id)
	check := r.b-r.a+1 >= dateCheckWindow || (r.a == d.first && r.b == d.last)
	if d.checked[r.n] && !check {
		return // a hedged single probe of a point checked meanwhile
	}
	if r.err != nil {
		d.lastErr = r.err
		if d.fails[r.n]++; d.fails[r.n] >= 2 && d.copies(r.n, check) == 0 {
			if _, ok := d.known[r.n]; ok {
				d.checked[r.n] = true // cannot check it: keep what we have
			} else {
				d.noDate[r.n] = true
			}
		}
		return
	}
	if len(r.dates) == 0 {
		if d.probed[r.n] {
			return // another copy found a date
		}
		delete(d.known, r.n) // a cached point that expired
		d.noDate[r.n] = true
		return
	}
	d.known[r.n] = medianDate(r.dates)
	d.probed[r.n] = true
	if check {
		d.checked[r.n] = true
	}
	for i, t := range d.targets { // progress: which side of a date the probe fell on
		lo, hi := d.bracket(t)
		if lo != d.lastLo[i] && lo == r.n {
			d.steps[i] = append(d.steps[i], -1)
		} else if hi != d.lastHi[i] && hi == r.n {
			d.steps[i] = append(d.steps[i], 1)
		}
		d.lastLo[i], d.lastHi[i] = lo, hi
	}
}

// bracket: lo is the last known point before t, hi the first at or after it.
func (d *dateSearch) bracket(t time.Time) (int, int) {
	keys := make([]int, 0, len(d.known))
	for n := range d.known {
		keys = append(keys, n)
	}
	sort.Ints(keys)
	lo, hi := d.first, d.last
	for _, n := range keys {
		if !d.known[n].Before(t) {
			hi = n
			break
		}
		lo = n
	}
	return lo, hi
}

// narrow: the bracket is small enough (its ends may still need a check).
func (d *dateSearch) narrow(t time.Time, lo, hi int) bool {
	dlo, okLo := d.known[lo]
	dhi, okHi := d.known[hi]
	return hi-lo <= d.minSpan || (okLo && okHi && dhi.Sub(dlo) <= d.tolerance) ||
		(lo == d.first && okLo && !dlo.Before(t)) || (hi == d.last && okHi && dhi.Before(t))
}

// toCheck returns the ends of t's bracket that still need a check: once the bracket is
// narrow or close to it (16 x minSpan), so the check runs while the last probes narrow it.
func (d *dateSearch) toCheck(t time.Time, lo, hi int) []int {
	if !d.narrow(t, lo, hi) && hi-lo > 16*d.minSpan {
		return nil
	}
	var out []int
	for _, n := range []int{lo, hi} {
		if _, ok := d.known[n]; ok && !d.checked[n] {
			out = append(out, n)
		}
	}
	return out
}

func (d *dateSearch) done(t time.Time) bool {
	lo, hi := d.bracket(t)
	if len(d.toCheck(t, lo, hi)) > 0 {
		return false
	}
	if d.narrow(t, lo, hi) {
		return true
	}
	// nothing more to probe in it (a gap without dates) and nothing in flight there
	return d.candidate(t, lo, hi) == 0 && d.inside(lo, hi, true) == 0
}

func (d *dateSearch) allDone() bool {
	for _, f := range d.flight { // the group's ends bound every bracket: wait for them
		if f.check && (f.n == d.first || f.n == d.endKey) && !d.probed[f.n] && !d.noDate[f.n] {
			return false
		}
	}
	for _, t := range d.targets {
		if !d.done(t) {
			return false
		}
	}
	return true
}

// fresh: a probe in flight that still holds its place.
func (d *dateSearch) fresh(f flying) bool { return time.Since(f.start) < d.hedgeAfter }

// copies counts the probes in flight for article n (checks or single probes); a fresh one
// counts as maxProbeCopies, so nothing is sent next to it yet.
func (d *dateSearch) copies(n int, check bool) int {
	c := 0
	for _, f := range d.flight {
		if f.n == n && f.check == check {
			if d.fresh(f) {
				return maxProbeCopies
			}
			c++
		}
	}
	return c
}

// inside counts the probes in flight within lo..hi (only fresh ones if freshOnly).
func (d *dateSearch) inside(lo, hi int, freshOnly bool) int {
	c := 0
	for _, f := range d.flight {
		if f.n > lo && f.n < hi && (!freshOnly || d.fresh(f)) {
			c++
		}
	}
	return c
}

// candidate returns the next article to probe inside lo..hi for t, 0 if none: the
// interpolated position of t first, then the middles of the widest gaps between known
// points, articles without a date and fresh probes in flight.
func (d *dateSearch) candidate(t time.Time, lo, hi int) int {
	cuts := []int{lo, hi}
	for n := range d.known {
		if n > lo && n < hi {
			cuts = append(cuts, n)
		}
	}
	for n := range d.noDate {
		if n > lo && n < hi {
			cuts = append(cuts, n)
		}
	}
	for _, f := range d.flight {
		if f.n > lo && f.n < hi && d.fresh(f) {
			cuts = append(cuts, f.n)
		}
	}
	sort.Ints(cuts)
	minGap := max(1, d.minSpan/4, (hi-lo)/(4*d.workers))
	ok := func(c int) bool {
		if c <= lo || c >= hi {
			return false
		}
		if d.copies(c, false) >= maxProbeCopies {
			return false
		}
		i := sort.SearchInts(cuts, c)
		return (i == len(cuts) || cuts[i]-c >= minGap) && (i == 0 || c-cuts[i-1] >= minGap)
	}
	dlo, okLo := d.known[lo]
	dhi, okHi := d.known[hi]
	if okLo && okHi && dhi.After(dlo) {
		f := min(1, max(0, float64(t.Sub(dlo))/float64(dhi.Sub(dlo))))
		if c := lo + int(f*float64(hi-lo)); ok(c) {
			return c
		}
	}
	best, width := 0, 0
	for i := 1; i < len(cuts); i++ {
		if w := cuts[i] - cuts[i-1]; w > width {
			if c := cuts[i-1] + w/2; ok(c) {
				best, width = c, w
			}
		}
	}
	return best
}

// fill gives every free connection a probe.
func (d *dateSearch) fill(ctx context.Context) {
	w := d.width()
	limit := w + w/2 // room for hedging next to slow probes
	for len(d.flight) < limit {
		freshN := 0
		for _, f := range d.flight {
			if d.fresh(f) {
				freshN++
			}
		}
		if freshN >= w {
			return
		}
		// 0. a second copy of a slow probe of a group end
		started := false
		for _, n := range []int{d.first, d.endKey} {
			if !d.probed[n] && !d.noDate[n] && d.copies(n, true) > 0 && d.copies(n, true) < maxProbeCopies {
				d.launch(ctx, n, n, min(d.last, n+dateCheckWindow-1), true)
				started = true
				break
			}
		}
		if started {
			continue
		}
		// 1. checks of bracket ends
		for _, t := range d.targets {
			lo, hi := d.bracket(t)
			for _, n := range d.toCheck(t, lo, hi) {
				if d.copies(n, true) < maxProbeCopies {
					a := max(d.first, n-dateCheckWindow/2)
					b := min(d.last, a+dateCheckWindow-1)
					d.launch(ctx, n, a, b, true)
					d.checks++
					started = true
					break
				}
			}
			if started {
				break
			}
		}
		if started {
			continue
		}
		// 2. the open bracket with the most room per probe in flight
		best, room := 0, -1.0
		for _, t := range d.targets {
			lo, hi := d.bracket(t)
			if d.narrow(t, lo, hi) {
				continue
			}
			c := d.candidate(t, lo, hi)
			if c == 0 {
				continue
			}
			if r := float64(hi-lo) / float64(1+d.inside(lo, hi, true)); r > room {
				best, room = c, r
			}
		}
		if best == 0 {
			return
		}
		d.launch(ctx, best, best, best, false)
	}
}

// mapGaps returns up to n articles in the parts of the group (of dateMapPoints) without a
// known point.
func (d *dateSearch) mapGaps(n int) []int {
	span := d.last - d.first
	if span < dateMapPoints*d.minSpan {
		return nil
	}
	covered := make([]bool, dateMapPoints)
	for a := range d.known {
		covered[min(dateMapPoints-1, (a-d.first)*dateMapPoints/span)] = true
	}
	var out []int
	for i := range dateMapPoints {
		if !covered[i] && len(out) < n {
			out = append(out, d.first+span*(2*i+1)/(2*dateMapPoints))
		}
	}
	return out
}

// consistent returns the probed points that fit their probed neighbours (a single date that
// contradicts them is kept out of the cache).
func (d *dateSearch) consistent() []DatePoint {
	var pts []DatePoint
	for n := range d.probed {
		pts = append(pts, DatePoint{Article: uint(n), Date: d.known[n]})
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	var out []DatePoint
	for i, pt := range pts {
		if d.checked[int(pt.Article)] ||
			((i == 0 || !pt.Date.Before(pts[i-1].Date)) && (i == len(pts)-1 || !pt.Date.After(pts[i+1].Date))) {
			out = append(out, pt)
		}
	}
	return out
}

// probeDates returns the median Date of fastProbeWindow articles around each number,
// probing in parallel over separate connections.
func (ds *DirectSearch) probeDates(sc groupScope, nums []uint, conns int) ([]probeResult, error) {
	if len(nums) == 0 {
		return nil, nil
	}
	work := make(chan uint, len(nums))
	for _, n := range nums {
		work <- n
	}
	close(work)
	var mu sync.Mutex
	var out []probeResult
	var errs []error
	var wg sync.WaitGroup
	for range min(len(nums), max(1, conns)) {
		wg.Go(func() {
			for n := range work {
				r, err := ds.probeDateHedged(sc, n)
				mu.Lock()
				if err != nil {
					errs = append(errs, err)
				} else {
					out = append(out, r)
				}
				mu.Unlock()
			}
		})
	}
	wg.Wait()
	if len(out) == 0 && len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return out, nil
}

// fastProbeHedge: a date probe that has not answered after this time is sent again on a
// further connection (again after each interval, up to fastProbeCopies) and the first
// answer wins. A round waits for its slowest probe, and a
// probe into a range the server has not cached can take several seconds.
var fastProbeHedge = 1500 * time.Millisecond

const fastProbeCopies = 3 // at most this many requests for one probe at a time

func (ds *DirectSearch) probeDateHedged(sc groupScope, n uint) (probeResult, error) {
	type answer struct {
		r   probeResult
		err error
	}
	ch := make(chan answer, fastProbeCopies)
	run := func() {
		r, err := ds.probeDate(sc, n)
		ch <- answer{r, err}
	}
	go run()
	timer := time.NewTimer(fastProbeHedge)
	defer timer.Stop()
	pending, started := 1, 1
	var last answer
	for pending > 0 {
		select {
		case a := <-ch:
			pending--
			if a.err == nil {
				return a.r, nil
			}
			last = a
		case <-timer.C:
			if fastProbeHedge > 0 && started < fastProbeCopies {
				started++
				pending++
				go run()
				timer.Reset(fastProbeHedge)
			}
		}
	}
	return last.r, last.err
}

func (ds *DirectSearch) probeDate(sc groupScope, n uint) (probeResult, error) {
	var lastErr error
	for range max(1, ds.config.OverviewRetries) {
		conn, err := ds.getConnIn(ds.ctx, sc.name)
		if err != nil {
			lastErr = err
			continue
		}
		var dates []time.Time
		// window centered on n, so the median date belongs to article n
		begin := max(sc.first, n-min(n, fastProbeWindow/2))
		end := min(begin+fastProbeWindow-1, sc.last)
		err = conn.HeaderLines("Date", int(begin), int(end), func(_ int, v []byte) error {
			if d, err := nntp.ParseDate(string(v)); err == nil {
				dates = append(dates, d)
			}
			return nil
		})
		if err != nil {
			conn.Close()
			ds.pool.Put(conn)
			lastErr = err
			continue
		}
		ds.pool.Put(conn)
		if len(dates) == 0 {
			return probeResult{num: n}, nil // gap without articles
		}
		sort.Slice(dates, func(i, j int) bool { return dates[i].Before(dates[j]) })
		return probeResult{num: n, date: dates[len(dates)/2], ok: true}, nil
	}
	return probeResult{num: n}, lastErr
}
