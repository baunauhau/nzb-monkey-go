package nntpDirectSearch

import (
	"errors"
	"sort"
	"sync"
	"time"
)

// DateCacheBuildOptions controls BuildDateCache.
type DateCacheBuildOptions struct {
	From, To time.Time     // date span to cover (default: the last 365 days)
	Step     time.Duration // wanted spacing of the points (default 24 h, the cache keeps one per day)
	Conns    int           // connections to use (default: all)
	// OnRound, if set, is called after every round with the points known in the span and
	// the largest gap between two of them that is still open (0 = none left).
	OnRound func(points int, widestGap time.Duration)
}

// BuildDateCache fills the date cache of a group on request: it probes article dates
// coarse first and refines the widest gaps first, until neighbouring points in the span
// are at most Step apart (or cannot be split further). Every round is stored at once, so
// it can be stopped any time (cancel the DirectSearch context) and resumed later: points
// already in the cache are used as the starting grid.
func (ds *DirectSearch) BuildDateCache(group string, opts DateCacheBuildOptions) (probed int, err error) {
	if ds.dateCache == nil {
		return 0, errors.New("no date cache set")
	}
	if opts.To.IsZero() {
		opts.To = time.Now()
	}
	if opts.From.IsZero() {
		opts.From = opts.To.AddDate(0, 0, -365)
	}
	if opts.Step <= 0 {
		opts.Step = 24 * time.Hour
	}
	if opts.Conns <= 0 {
		opts.Conns = int(ds.config.Connections)
	}
	conn, err := ds.pool.Get(ds.ctx)
	if err != nil {
		return 0, err
	}
	_, f, l, err := conn.Group(group)
	ds.pool.Put(conn)
	if err != nil {
		return 0, err
	}
	if f >= l {
		return 0, ErrGroupHasNoArticles
	}
	sc := groupScope{group, uint(f), uint(l)}

	known := map[uint]time.Time{}
	tried := map[uint]bool{}
	for _, p := range ds.dateCache.Points(group) {
		if p.Article >= sc.first && p.Article <= sc.last {
			known[p.Article] = p.Date
		}
	}
	// first round: the ends of the group (unless known), and a coarse grid on an empty cache;
	// with cached points it goes on with their gaps (resuming an earlier build)
	var next []uint
	for _, n := range []uint{sc.first + dateCheckWindow/2, sc.last - min(sc.last-sc.first, dateCheckWindow/2)} {
		near := false
		for a := range known {
			near = near || absDiff(a, n) < 1000
		}
		if !near {
			next = append(next, n)
		}
	}
	if len(known) < 2 {
		k := uint(max(2, opts.Conns))
		for i := uint(1); i < k; i++ {
			next = append(next, sc.first+(sc.last-sc.first)/k*i)
		}
	}
	if len(next) == 0 {
		next, _ = cacheGaps(known, tried, opts, opts.Conns*2)
	}
	for round := 0; len(next) > 0; round++ {
		if err := ds.ctx.Err(); err != nil {
			return probed, err
		}
		for _, n := range next {
			tried[n] = true
		}
		res, err := ds.probeDates(sc, next, opts.Conns)
		if err != nil && len(res) == 0 {
			return probed, err
		}
		var pts []DatePoint
		for _, r := range res {
			if r.ok {
				known[r.num] = r.date
				pts = append(pts, DatePoint{r.num, r.date})
			}
		}
		probed += len(next)
		ds.dateCache.Add(group, pts)
		var widest time.Duration
		next, widest = cacheGaps(known, tried, opts, opts.Conns*2)
		if opts.OnRound != nil {
			opts.OnRound(pointsIn(known, opts.From, opts.To), widest)
		}
	}
	return probed, nil
}

// cacheGaps returns up to limit article numbers that split the widest open gaps between
// known points (in the span From..To) into pieces of about Step, and the widest gap.
func cacheGaps(known map[uint]time.Time, tried map[uint]bool, opts DateCacheBuildOptions, limit int) ([]uint, time.Duration) {
	nums := make([]uint, 0, len(known))
	for n := range known {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	type gap struct {
		a, b   uint
		da, db time.Time
	}
	var gaps []gap
	for i := 1; i < len(nums); i++ {
		a, b := nums[i-1], nums[i]
		da, db := known[a], known[b]
		// done when the points fall into neighbouring Step slots (the file cache keeps one
		// point per day, so two kept points can be up to two days apart), dates out of order
		// (noise), or no room for another probe
		if !db.After(da) || db.UnixNano()/int64(opts.Step)-da.UnixNano()/int64(opts.Step) <= 1 || b-a <= 2*dateCheckWindow {
			continue
		}
		if !db.After(opts.From) || !da.Before(opts.To) {
			continue // outside the span
		}
		gaps = append(gaps, gap{a, b, da, db})
	}
	sort.Slice(gaps, func(i, j int) bool { return gaps[i].db.Sub(gaps[i].da) > gaps[j].db.Sub(gaps[j].da) })
	var widest time.Duration
	if len(gaps) > 0 {
		widest = gaps[0].db.Sub(gaps[0].da)
	}
	// coarse first: at most 8 new points per gap per round, widest gaps first
	var out []uint
	for _, g := range gaps {
		if len(out) >= limit {
			break
		}
		parts := min(8, int(g.db.Sub(g.da)/opts.Step)) // pieces of about Step
		for i := 1; i < parts && len(out) < limit; i++ {
			// interpolate by date: posting activity is about even within a gap
			n := g.a + uint(float64(g.b-g.a)*float64(i)/float64(parts))
			if !tried[n] {
				out = append(out, n)
			}
		}
		if parts <= 1 {
			if n := g.a + (g.b-g.a)/2; !tried[n] {
				out = append(out, n)
			}
		}
	}
	return out, widest
}

func pointsIn(known map[uint]time.Time, from, to time.Time) int {
	n := 0
	for _, d := range known {
		if !d.Before(from) && !d.After(to) {
			n++
		}
	}
	return n
}

// probeDates returns the median date of dateCheckWindow articles around each number,
// probing in parallel over separate connections; a probe slower than fastProbeHedge gets
// another copy (up to maxProbeCopies) and the first answer wins.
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

func (ds *DirectSearch) probeDateHedged(sc groupScope, n uint) (probeResult, error) {
	type answer struct {
		r   probeResult
		err error
	}
	ch := make(chan answer, maxProbeCopies)
	run := func() {
		// window centered on n, so the median date belongs to article n
		a := max(sc.first, n-min(n, dateCheckWindow/2))
		b := min(a+dateCheckWindow-1, sc.last)
		dates, err := ds.probeDateRange(ds.ctx, sc.name, int(a), int(b))
		r := probeResult{num: n}
		if err == nil && len(dates) > 0 {
			r.date, r.ok = medianDate(dates), true
		}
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
			if started < maxProbeCopies { // a failed probe is sent again at once
				started++
				pending++
				go run()
			}
		case <-timer.C:
			if fastProbeHedge > 0 && started < maxProbeCopies {
				started++
				pending++
				go run()
				timer.Reset(fastProbeHedge)
			}
		}
	}
	return last.r, last.err
}
