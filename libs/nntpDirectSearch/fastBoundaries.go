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

	probe := func(nums []uint) error {
		var todo []uint
		for _, n := range nums {
			if _, ok := known[n]; !ok {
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

	// round 1: galloping from the newest end, plus both ends of the group
	nums := []uint{first, last - min(last-first, fastProbeWindow)}
	for d := uint(1000); d < last-first; d *= 4 {
		nums = append(nums, last-d)
		if d > (^uint(0))/8 {
			break
		}
	}
	if err := probe(nums); err != nil && len(known) == 0 {
		return nil, err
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
		var pending []int
		for i, t := range targets {
			if st[i].done {
				continue
			}
			lo, hi := bracket(t)
			st[i].lo, st[i].hi = lo, hi
			dlo, okLo := known[lo]
			dhi, okHi := known[hi]
			if hi-lo <= fastProbeWindow || (okLo && okHi && dhi.Sub(dlo) <= tolerance) ||
				(lo == first && okLo && !dlo.Before(t)) || (hi == last && okHi && dhi.Before(t)) {
				st[i].done = true
				continue
			}
			pending = append(pending, i)
		}
		if len(pending) == 0 {
			break
		}
		k := max(2, min(16, conns/len(pending)))
		var next []uint
		for _, i := range pending {
			lo, hi := st[i].lo, st[i].hi
			step := float64(hi-lo) / float64(k+1)
			for j := 1; j <= k; j++ {
				next = append(next, lo+uint(step*float64(j)))
			}
		}
		if err := probe(next); err != nil && len(known) == 0 {
			return nil, err
		}
	}

	out := make([]FastBoundary, len(targets))
	for i, t := range targets {
		lo, hi := bracket(t)
		out[i] = FastBoundary{
			Target: t,
			Low:    BoundariesScannerResultMessage{MessageID: lo, Date: known[lo]},
			High:   BoundariesScannerResultMessage{MessageID: hi, Date: known[hi]},
		}
	}
	return out, nil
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
				r, err := ds.probeDate(sc, n)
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
