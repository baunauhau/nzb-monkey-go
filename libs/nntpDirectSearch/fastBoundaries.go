package nntpDirectSearch

// FastBoundaries: date -> article number for several dates at once, with few round trips.
//
// Each probe reads only the Date header of a small window (XHDR Date), and probes run in
// parallel on separate connections (pipelining them on one connection does not help:
// servers like the test provider answer pipelined requests one after another, and each probe into an
// old range can be slow).
//
//   round 1: galloping probes at geometric distances from the newest article
//            (1k, 4k, 16k, ... articles back) -> a bracket per date without knowing the
//            posting rate
//   round 2+: evenly spaced probes inside each bracket -> (k+1)-fold narrower per round
//
// Date headers are set by the posters and scatter (clock skew, long uploads), so a probe
// uses the median of its window and a date counts as found once its bracket spans less
// than the tolerance.

import (
	"errors"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Tensai75/nntp"
)

// FastBoundary is the result for one target date: the article bracket around it.
// Use Low for the start of a search window and High for its end.
type FastBoundary struct {
	Target    time.Time
	Low, High BoundariesScannerResultMessage
	// for progress output: whether the first round started from cached points, and per
	// probe round whether the probe closest to the target was too early (-1) or too late (+1)
	FromCache bool
	Steps     []int8
}

const (
	fastProbeWindow = 20 // articles per probe (median of their dates)
	fastMaxRounds   = 12
)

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

// FastBoundaries finds the article brackets for all targets in the current group.
func (ds *DirectSearch) FastBoundaries(targets []time.Time, tolerance time.Duration, iterationFunc func()) ([]FastBoundary, error) {
	if ds.group == "" {
		return nil, ErrNoGroupSelected
	}
	sc := groupScope{ds.group, ds.groupFirstArticle, ds.groupLastArticle}
	return ds.fastBoundaries(sc, targets, tolerance, int(ds.config.Connections), iterationFunc)
}

// FastBoundariesInGroup is FastBoundaries for any group without selecting it: safe to run
// for several groups at the same time. conns limits the connections it uses (0 = all);
// first and last are the group's article range.
func (ds *DirectSearch) FastBoundariesInGroup(group string, targets []time.Time, tolerance time.Duration, conns int, iterationFunc func()) (result []FastBoundary, first, last uint, err error) {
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
	result, err = ds.fastBoundaries(sc, targets, tolerance, conns, iterationFunc)
	return result, sc.first, sc.last, err
}

func (ds *DirectSearch) fastBoundaries(sc groupScope, targets []time.Time, tolerance time.Duration, conns int, iterationFunc func()) ([]FastBoundary, error) {
	if len(targets) == 0 {
		return nil, nil
	}
	if iterationFunc == nil {
		iterationFunc = func() {}
	}
	if tolerance <= 0 {
		tolerance = time.Minute
	}
	first, last := sc.first, sc.last
	known := map[uint]time.Time{} // article -> median date of its probe window

	steps := make([][]int8, len(targets))
	fromCache := make([]bool, len(targets))
	verdicts := func(nums []uint, which []int) {
		for _, i := range which {
			t := targets[i]
			var best time.Duration = -1
			var v int8
			for _, n := range nums {
				d, ok := known[n]
				if !ok {
					continue
				}
				diff := d.Sub(t)
				if diff < 0 {
					diff = -diff
				}
				if best < 0 || diff < best {
					best, v = diff, 1
					if d.Before(t) {
						v = -1
					}
				}
			}
			if best >= 0 {
				steps[i] = append(steps[i], v)
			}
		}
	}
	all := make([]int, len(targets))
	for i := range all {
		all[i] = i
	}

	probe := func(nums []uint) error {
		var todo []uint
		seen := map[uint]bool{}
		for _, n := range nums {
			if _, ok := known[n]; !ok && !seen[n] {
				seen[n] = true
				todo = append(todo, n)
			}
		}
		t0 := time.Now()
		res, err := ds.probeDates(sc, todo, conns)
		ds.log(fmt.Sprintf("FastBoundaries %s: %d probes in %s", sc.name, len(todo), time.Since(t0).Round(time.Millisecond)))
		for _, r := range res {
			if r.ok {
				known[r.num] = r.date
			}
		}
		iterationFunc()
		return err
	}

	minSpan := max(uint(fastProbeWindow), ds.config.FastBoundariesMinSpan)

	// round 1: both ends of the group, plus
	//   - with a date cache: the cached points next to each target (checked again here)
	//     and probes interpolated between them, so the first round already narrows to
	//     about the spacing of the cache
	//   - for targets without cached points on both sides: galloping from the newest end
	nums := []uint{first, last - min(last-first, fastProbeWindow)}
	gallop := true
	if ds.dateCache != nil {
		cLo, cHi := cachedNeighbours(ds.dateCache.Points(sc.name), first, last, targets)
		gallop = false
		byRange := map[[2]uint][]time.Time{}
		ends := map[[2]uint][2]DatePoint{}
		for i, t := range targets {
			if cLo[i].Article == 0 || cHi[i].Article == 0 {
				gallop = true
				continue
			}
			fromCache[i] = true
			key := [2]uint{cLo[i].Article, cHi[i].Article}
			byRange[key] = append(byRange[key], t)
			ends[key] = [2]DatePoint{cLo[i], cHi[i]}
		}
		ds.log(fmt.Sprintf("FastBoundaries %s: date cache brackets %d of %d targets", sc.name, func() (n int) {
			for _, ts := range byRange {
				n += len(ts)
			}
			return
		}(), len(targets)))
		if len(byRange) > 0 {
			k := max(3, min(24, conns/len(byRange)))
			for key, ts := range byRange {
				e := ends[key]
				nums = append(nums, e[0].Article, e[1].Article)
				nums = append(nums, bracketProbes(e[0].Article, e[1].Article, e[0].Date, e[1].Date, ts, k, minSpan)...)
			}
		}
	}
	if gallop {
		for d := uint(1000); d < last-first; d *= 4 {
			nums = append(nums, last-d)
			if d > (^uint(0))/8 {
				break
			}
		}
	}
	if err := probe(nums); err != nil && len(known) == 0 {
		return nil, err
	}
	verdicts(nums, all)
	if ds.dateCache != nil {
		defer func() {
			pts := make([]DatePoint, 0, len(known))
			for n, d := range known {
				pts = append(pts, DatePoint{Article: n, Date: d})
			}
			ds.dateCache.Add(sc.name, pts)
		}()
	}

	type state struct {
		lo, hi uint
		done   bool
	}
	st := make([]state, len(targets))
	bracket := func(t time.Time) (uint, uint) {
		keys := make([]uint, 0, len(known))
		for n := range known {
			keys = append(keys, n)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		lo, hi := first, last
		for _, n := range keys { // first probe at/after t (from the old end) bounds it above
			if !known[n].Before(t) {
				hi = n
				break
			}
			lo = n
		}
		return lo, hi
	}

	for round := 0; round < fastMaxRounds; round++ {
		// open brackets; targets sharing a bracket share its probes
		type open struct {
			lo, hi  uint
			targets []time.Time
		}
		var brackets []*open
		byRange := map[[2]uint]*open{}
		for i, t := range targets {
			if st[i].done {
				continue
			}
			lo, hi := bracket(t)
			st[i].lo, st[i].hi = lo, hi
			dlo, okLo := known[lo]
			dhi, okHi := known[hi]
			if hi-lo <= minSpan || (okLo && okHi && dhi.Sub(dlo) <= tolerance) ||
				(lo == first && okLo && !dlo.Before(t)) || (hi == last && okHi && dhi.Before(t)) {
				st[i].done = true
				continue
			}
			b := byRange[[2]uint{lo, hi}]
			if b == nil {
				b = &open{lo: lo, hi: hi}
				byRange[[2]uint{lo, hi}] = b
				brackets = append(brackets, b)
			}
			b.targets = append(b.targets, t)
		}
		if len(brackets) == 0 {
			break
		}
		var desc []string
		for _, b := range brackets {
			desc = append(desc, fmt.Sprintf("%d targets in %d articles/%s", len(b.targets), b.hi-b.lo, known[b.hi].Sub(known[b.lo]).Round(time.Second)))
		}
		ds.log(fmt.Sprintf("FastBoundaries %s round %d: %v", sc.name, round, desc))

		k := max(3, min(24, conns/len(brackets)))
		var next []uint
		for _, b := range brackets {
			next = append(next, bracketProbes(b.lo, b.hi, known[b.lo], known[b.hi], b.targets, k, minSpan)...)
		}
		if err := probe(next); err != nil && len(known) == 0 {
			return nil, err
		}
		var stillOpen []int
		for i := range targets {
			if !st[i].done {
				stillOpen = append(stillOpen, i)
			}
		}
		verdicts(next, stillOpen)
	}

	out := make([]FastBoundary, len(targets))
	for i, t := range targets {
		lo, hi := bracket(t)
		out[i] = FastBoundary{
			Target:    t,
			Low:       BoundariesScannerResultMessage{MessageID: lo, Date: known[lo]},
			High:      BoundariesScannerResultMessage{MessageID: hi, Date: known[hi]},
			FromCache: fromCache[i],
			Steps:     steps[i],
		}
	}
	return out, nil
}

// bracketProbes places k probes inside lo..hi. Where both ends have a date, the position of
// each target is estimated by linear interpolation (posting rates change slowly) and most
// probes are clustered around the estimates; the rest are spread evenly so a bad estimate
// (a gap, a burst of posts) still narrows the bracket at least (u+1)-fold.
func bracketProbes(lo, hi uint, dlo, dhi time.Time, targets []time.Time, k int, minSpan uint) []uint {
	span := hi - lo
	seen := map[uint]bool{}
	var out []uint
	add := func(n uint) {
		if n > lo && n < hi && !seen[n] {
			seen[n] = true
			out = append(out, n)
		}
	}
	interpolate := !dlo.IsZero() && !dhi.IsZero() && dhi.After(dlo)
	u := k
	if interpolate {
		u = max(2, k/3)
	}
	step := float64(span) / float64(u+1)
	for j := 1; j <= u; j++ {
		add(lo + uint(step*float64(j)))
	}
	if !interpolate {
		return out
	}
	per := max(1, (k-u)/len(targets))
	// cluster width: an eighth of the bracket, but probes at least minSpan/2 apart
	gap := max(float64(minSpan)/2, float64(span)/8/float64(per))
	for _, t := range targets {
		f := float64(t.Sub(dlo)) / float64(dhi.Sub(dlo))
		f = min(1, max(0, f))
		g := float64(lo) + f*float64(span)
		for j := range per {
			off := (float64(j) - float64(per-1)/2) * gap
			if per == 1 {
				off = 0
			}
			if p := g + off; p > float64(lo) && p < float64(hi) {
				add(uint(p))
			}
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
