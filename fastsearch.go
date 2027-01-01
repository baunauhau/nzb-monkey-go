package main

// The fast direct search (fast_scan = true): the search window of all groups is
// looked up in the background, the smallest sufficiently certain window is
// searched first, outward from the date in the link, and a complete post can
// end the search. If a post is incomplete, later groups are narrowed to its
// time span.

import (
	"context"
	"fmt"
	"slices"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nzbparser"
	progressbar "github.com/schollz/progressbar/v3"
)

// narrowMargin: the other groups of a crosspost are searched this far around the post
const narrowMargin = time.Hour

// Limits for using the file dates of a partial find to narrow later groups.
// Files spread over more than postSpanMax are usually reposts of individual
// files, not one upload; files far outside the NZBLNK date belong to another
// upload. Both cases previously narrowed later groups to the wrong articles.
const (
	postSpanMax   = 72 * time.Hour
	linkDateSlack = 7 * 24 * time.Hour
)

type fastPlan struct {
	group               string
	ds                  *nntpDirectSearch.DirectSearch
	first, center, last uint
	also                uint    // a second start (a link with a day only), 0 = none
	skip                [2]uint // searched in full before the window was widened
	narrowed            bool
	err                 error
}

func (p *fastPlan) size() uint {
	if p.last < p.first { // inverted brackets from severely wrong article dates
		return 0
	}
	return p.last - p.first + 1
}

// interpolateCenter places the scan start between the bracket ends by their
// dates: the lookup stops up to a tolerance away from the target, so starting
// at Low would start up to that much early.
func interpolateCenter(b nntpDirectSearch.FastBoundary) uint {
	if b.LowDate.IsZero() || b.HighDate.IsZero() || !b.HighDate.After(b.LowDate) || b.High <= b.Low ||
		b.Target.Before(b.LowDate) || b.Target.After(b.HighDate) {
		return b.Low
	}
	f := float64(b.Target.Sub(b.LowDate)) / float64(b.HighDate.Sub(b.LowDate))
	return b.Low + uint(f*float64(b.High-b.Low))
}

type fastNarrowResult struct {
	first, last, center uint
	err                 error
}

// fastPlanner owns all background date lookups for one fast search. The same
// wait group tracks lookup goroutines and late probes, so cache writes cannot
// race shutdown.
type fastPlanner struct {
	ctx           context.Context
	cfg           nntpDirectSearch.DirectSearchConfig
	targets       []time.Time // start, end, center
	dateCache     *directsearchDateCache
	logForwarders *sync.WaitGroup
	plans         []*fastPlan
	ready         []chan struct{}
	order         []int
	cacheOrder    bool
	lower         map[string]int
	lowerMu       sync.Mutex
	changed       chan struct{}
	lookupCap     atomic.Int32
	wg            sync.WaitGroup
	narrowed      []chan fastNarrowResult
}

func newFastPlanner(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, targets []time.Time, dateCache *directsearchDateCache, logForwarders *sync.WaitGroup) *fastPlanner {
	p := &fastPlanner{
		ctx:           ctx,
		cfg:           cfg,
		targets:       targets,
		dateCache:     dateCache,
		logForwarders: logForwarders,
		lower:         map[string]int{},
		changed:       make(chan struct{}, 1),
	}
	for i, group := range args.Groups {
		p.plans = append(p.plans, &fastPlan{group: group})
		p.ready = append(p.ready, make(chan struct{}))
		p.order = append(p.order, i)
		p.narrowed = append(p.narrowed, nil)
	}
	if !conf.Directsearch.FirstGroupOnly && p.cachedOrder() {
		p.cacheOrder = true
	}
	return p
}

// cachedOrder estimates every group's window from the date cache and sorts the
// initial order by it. The estimate is used only for ordering; every group's
// scan bounds are still verified by its date lookup.
func (p *fastPlanner) cachedOrder() bool {
	if p.dateCache == nil || len(p.order) == 0 {
		return false
	}
	estimates := make(map[int]int, len(p.order))
	for _, i := range p.order {
		first, last, ok := p.dateCache.estimateWindow(args.Groups[i], p.targets[0], p.targets[1])
		if !ok {
			return false
		}
		estimates[i] = last - first + 1
	}
	sort.SliceStable(p.order, func(a, b int) bool { return estimates[p.order[a]] < estimates[p.order[b]] })
	if len(p.order) > 1 {
		for _, i := range p.order {
			Log.Info("Search order from the date cache: %s (~%s articles)", args.Groups[i], FormatNumberWithApostrophe(uint(estimates[i])))
		}
	}
	return true
}

// start begins the date lookup of every group at once.
func (p *fastPlanner) start() {
	for i, group := range args.Groups {
		p.startLookup(i, group)
	}
}

func (p *fastPlanner) startLookup(i int, group string) {
	p.wg.Add(1)
	go func() {
		defer p.wg.Done()
		defer p.signal()
		defer close(p.ready[i])
		plan := p.plans[i]
		var err error
		plan.ds, err = nntpDirectSearch.New(pool, p.ctx)
		if err != nil {
			plan.err = err
			return
		}
		p.logForwarders.Go(func() { forwardDirectSearchLog(p.ctx, plan.ds) })
		if err = plan.ds.SetConfig(p.cfg); err != nil {
			plan.err = err
			return
		}
		if err = plan.ds.SwitchToGroup(group); err != nil {
			plan.err = err
			return
		}
		first, last := plan.ds.GroupRange()
		var stats nntpDirectSearch.FastDateStats
		res, err := plan.ds.FastBoundariesWithOptions(p.targets, nntpDirectSearch.FastDateOptions{
			Workers:   int(p.cfg.Connections),
			Tolerance: fastBoundaryTolerance(),
			Cache:     p.dateCache.groupCache(group, int(first), int(last)),
			Cap:       &p.lookupCap,
			Late:      &p.wg,
			Stats:     &stats,
			Window: func(mn, _ int) {
				p.lowerMu.Lock()
				p.lower[group] = mn
				p.lowerMu.Unlock()
				p.signal()
			},
		})
		if err != nil {
			plan.err = fmt.Errorf("date lookup failed: %v", err)
			return
		}
		plan.first, plan.last, plan.center = res[0].Low, res[1].High, interpolateCenter(res[2])
		if len(res) > 3 {
			plan.also = interpolateCenter(res[3])
		}
		Log.Debug("Date lookup in '%s': %d probes (%d checks, %d map)", group, stats.Probes, stats.Checks, stats.Map)
	}()
}

func (p *fastPlanner) signal() {
	select {
	case p.changed <- struct{}{}:
	default:
	}
}

func (p *fastPlanner) isReady(i int) bool {
	select {
	case <-p.ready[i]:
		return true
	default:
		return false
	}
}

func (p *fastPlanner) planOf(i int) (*fastPlan, error) {
	select {
	case <-p.ready[i]:
		return p.plans[i], nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

// pick returns the group of rest with the smallest window as soon as that is
// certain: its lookup is done and every lookup still running already knows its
// window is larger. The search starts there while the others go on.
func (p *fastPlanner) pick(rest []int) (int, error) {
	for {
		if i := p.tryPick(rest); i >= 0 {
			return i, nil
		}
		select {
		case <-p.changed:
		case <-p.ctx.Done():
			return -1, p.ctx.Err()
		}
	}
}

// tryPick is pick without waiting: -1 when it is not certain yet.
func (p *fastPlanner) tryPick(rest []int) int {
	best := -1
	for _, j := range rest {
		if !p.isReady(j) {
			continue
		}
		if p.plans[j].err != nil {
			return j
		}
		if best < 0 || p.plans[j].size() < p.plans[best].size() {
			best = j
		}
	}
	if best < 0 {
		return -1
	}
	size, pending := int64(p.plans[best].size()), 0
	p.lowerMu.Lock()
	defer p.lowerMu.Unlock()
	for _, j := range rest {
		if j == best || p.isReady(j) {
			continue
		}
		pending++
		if mn, has := p.lower[args.Groups[j]]; !has || int64(mn) <= size {
			return -1
		}
	}
	if pending > 0 {
		Log.Info("Search order: %s next (%s articles); %d more still being looked up, all larger",
			args.Groups[best], FormatNumberWithApostrophe(p.plans[best].size()), pending)
	}
	return best
}

// startNarrowing looks up the post's narrower time span for all groups in
// indices at once, in the background. Each lookup selects the group on a
// DirectSearch of its own, so it does not wait for the initial lookup of the
// group: while the next group is scanned, every remaining window narrows.
func (p *fastPlanner) startNarrowing(span []int64, indices []int) {
	if span == nil {
		return
	}
	from := time.Unix(span[0], 0).Add(-narrowMargin)
	to := time.Unix(span[1], 0).Add(narrowMargin)
	center := time.Unix(span[0], 0)
	workers := max(2, int(p.cfg.Connections)/4/max(1, len(indices)))
	for _, i := range indices {
		if p.narrowed[i] != nil {
			continue
		}
		if p.isReady(i) && p.plans[i].err != nil {
			continue // the group cannot be searched anyway
		}
		group := args.Groups[i]
		ch := make(chan fastNarrowResult, 1)
		p.narrowed[i] = ch
		p.wg.Add(1)
		go func() {
			defer p.wg.Done()
			ds, err := nntpDirectSearch.New(pool, p.ctx)
			if err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			p.logForwarders.Go(func() { forwardDirectSearchLog(p.ctx, ds) })
			if err = ds.SetConfig(p.cfg); err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			if err = ds.SwitchToGroup(group); err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			first, last := ds.GroupRange()
			res, err := ds.FastBoundariesWithOptions([]time.Time{from, to, center}, nntpDirectSearch.FastDateOptions{
				Workers:   workers,
				Tolerance: fastBoundaryTolerance(),
				Cache:     p.dateCache.groupCache(group, int(first), int(last)),
				Cap:       &p.lookupCap,
				Late:      &p.wg,
			})
			if err != nil {
				ch <- fastNarrowResult{err: err}
				return
			}
			ch <- fastNarrowResult{first: res[0].Low, last: res[1].High, center: interpolateCenter(res[2])}
		}()
	}
}

// narrowedPlan waits for a pending narrowed lookup. A narrowing failure keeps
// the original window, as the previous synchronous implementation did.
func (p *fastPlanner) narrowedPlan(i int, base *fastPlan, span []int64) (*fastPlan, error) {
	ch := p.narrowed[i]
	if ch == nil {
		return base, nil
	}
	select {
	case res := <-ch:
		p.narrowed[i] = nil
		if res.err != nil {
			Log.Debug("Narrowing the search in '%s' failed: %v", base.group, res.err)
			return base, nil
		}
		plan := *base
		plan.first, plan.last, plan.center, plan.also = res.first, res.last, res.center, 0
		plan.narrowed = true
		from, to := time.Unix(span[0], 0).Add(-narrowMargin), time.Unix(span[1], 0).Add(narrowMargin)
		Log.Info("Post found incomplete: searching '%s' only from %s to %s", base.group,
			from.Format("02.01.2006 15:04 MST"), to.Format("02.01.2006 15:04 MST"))
		return &plan, nil
	case <-p.ctx.Done():
		return nil, p.ctx.Err()
	}
}

func (p *fastPlanner) pendingLookups() int {
	pending := 0
	for i := range p.ready {
		if !p.isReady(i) {
			pending++
		}
	}
	return pending
}

// capLookups lets remaining date lookups yield to the scanner while it runs.
func (p *fastPlanner) capLookups() {
	if pending := p.pendingLookups(); pending > 0 {
		p.lookupCap.Store(int32(max(4, int(p.cfg.Connections)/4/pending)))
	}
}

// restartSize: a scan of more articles than this that found nothing yet is started again
// in the narrower window once another group shows when the post was made
const restartSize = 1_000_000

// windowEdge: a post this close to an end of the window may go on beyond it (seconds)
const windowEdge = 60 * 60

// groupScan is one group being searched, maybe while others are.
type groupScan struct {
	index   int
	plan    *fastPlan
	lane    *nntpDirectSearch.ShareLane // nil: one group at a time
	stop    chan struct{}
	stopped bool // (main loop only)
	nzbs    []*nzbparser.Nzb
	err     error
}

// halt ends the scan; what it found is not used.
func (g *groupScan) halt() {
	if !g.stopped {
		g.stopped = true
		close(g.stop)
	}
}

// scanBar is one progress bar for all groups being searched at the same time.
type scanBar struct {
	mu    sync.Mutex
	bar   *progressbar.ProgressBar
	size  int64
	scans int
}

func (b *scanBar) start(size uint) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scans++
	b.size += int64(size)
	if b.scans > 1 {
		b.bar.ChangeMax64(b.size)
		return
	}
	b.size = int64(size)
	opts := []progressbar.Option{
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(100 * time.Millisecond),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	}
	if conf.Directsearch.ShowCounter {
		opts = append(opts, progressbar.OptionShowCount())
	}
	b.bar = progressbar.NewOptions64(b.size, opts...)
}

func (b *scanBar) add() {
	b.mu.Lock()
	b.bar.Add(1)
	b.mu.Unlock()
}

// end takes a scan that read this much out; the last one finishes the bar. It reports
// whether other scans go on.
func (b *scanBar) end(size uint, read uint64) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.scans--
	b.size += int64(read) - int64(size)
	b.bar.ChangeMax64(b.size)
	if b.scans == 0 {
		b.bar.Finish()
	}
	fmt.Println()
	return b.scans > 0
}

// breakLine ends the line of a bar still running, for a message.
func (b *scanBar) breakLine() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.scans > 0 {
		fmt.Println()
	}
}

func fastSearchGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, name string, dateCache *directsearchDateCache, server *UsenetServer) error {
	searchCtx, cancel := context.WithCancel(ctx)
	var logForwarders sync.WaitGroup
	centerDate := args.UnixDate
	targets := []time.Time{time.Unix(startDate, 0), time.Unix(endDate, 0), time.Unix(centerDate, 0)}
	if !args.IsTimestamp {
		// a link with a day only: read outward from the afternoon and the morning at
		// once (nzblnk-turbo's starts, measured on its test links)
		targets[2] = time.Unix(args.UnixDate+16*60*60, 0)
		targets = append(targets, time.Unix(args.UnixDate+6*60*60, 0))
	}
	planner := newFastPlanner(searchCtx, cfg, targets, dateCache, &logForwarders)
	defer func() {
		cancel()
		planner.wg.Wait()
		logForwarders.Wait()
	}()

	cacheEnabled := conf.Directsearch.Cache && cacheStore != nil
	if cacheEnabled {
		defer maintainDirectsearchCache()
	}

	Log.Info("Looking up the search window from %s to %s in %d group(s) ...",
		planner.targets[0].Format("02.01.2006 15:04 MST"), planner.targets[1].Format("02.01.2006 15:04 MST"), len(args.Groups))
	planner.start()

	// more than one group at a time: the connections one group has no work for go on
	// to the next, see ConnShare
	parallel := conf.Directsearch.ParallelGroups && !conf.Directsearch.FirstGroupOnly && len(planner.order) > 1
	share := nntpDirectSearch.NewConnShare(int(cfg.Connections))
	finished := make(chan *groupScan, len(planner.order))
	var running []*groupScan
	var scans sync.WaitGroup
	defer func() { // (before the lookups are waited for: a result may end the search early)
		cancel()
		scans.Wait()
	}()
	usablePlans := 0
	bar := &scanBar{}
	// stopScans ends the scans still running; their groups are searched again if the
	// search goes on
	stopScans := func() {
		for _, o := range running {
			o.halt()
		}
		for range running {
			g := <-finished
			planner.order = append(planner.order, g.index)
			usablePlans--
		}
		running = nil
		planner.lookupCap.Store(0)
	}

	var span []int64 // earliest and latest file date of a post found incomplete
	searched := false
	lastScanOK := false
	poll := time.NewTicker(100 * time.Millisecond)
	defer poll.Stop()
	for len(planner.order) > 0 || len(running) > 0 {
		if searched && conf.Directsearch.FirstGroupOnly && lastScanOK {
			Log.Info("Skipping other groups based on config settings.")
			return nil
		}
		share.SetMore(parallel && len(planner.order) > 0)
		i := -1
		switch {
		case len(planner.order) == 0:
		case len(running) == 0:
			i = planner.order[0]
			if !conf.Directsearch.FirstGroupOnly && !planner.cacheOrder {
				var err error
				if i, err = planner.pick(planner.order); err != nil {
					return err
				}
			}
		case parallel && share.Spare():
			if planner.cacheOrder {
				if planner.isReady(planner.order[0]) {
					i = planner.order[0]
				}
			} else {
				i = planner.tryPick(planner.order)
			}
		}
		if i >= 0 {
			for k, j := range planner.order {
				if j == i {
					planner.order = append(planner.order[:k:k], planner.order[k+1:]...)
					break
				}
			}
			base, err := planner.planOf(i)
			if err != nil {
				return err
			}
			if base.err != nil {
				Log.Error("Group '%s': %v", base.group, base.err)
				lastScanOK = false
				continue
			}
			usablePlans++
			plan := base
			if span != nil {
				planner.startNarrowing(span, append([]int{i}, planner.order...))
				plan, err = planner.narrowedPlan(i, base, span)
				if err != nil {
					return err
				}
			}
			if maxArts := uint(conf.Directsearch.MaxScanArticles); maxArts > 0 && plan.size() > maxArts {
				Log.Warn("Skipping group '%s': the search window of %s articles exceeds max_scan_articles (%s) - the date positioning probably failed to narrow it",
					plan.group, FormatNumberWithApostrophe(plan.size()), FormatNumberWithApostrophe(maxArts))
				continue
			}
			searched = true
			if !plan.narrowed {
				if old, ok := scanned[scannedKey(server, plan.group)]; ok {
					plan.skip = old
					Log.Info("Not reading again the %s articles searched before widening", FormatNumberWithApostrophe(old[1]-old[0]+1))
				}
			}
			how := ""
			if len(running) > 0 {
				how = " at the same time"
			}
			bar.breakLine()
			Log.Info("Searching%s in group '%s' (%s articles) ...", how, plan.group, FormatNumberWithApostrophe(plan.size()))
			planner.capLookups()
			g := &groupScan{index: i, plan: plan, stop: make(chan struct{})}
			if parallel {
				g.lane = share.Lane()
			}
			running = append(running, g)
			scans.Go(func() {
				g.nzbs, g.err = fastScanGroupCached(g, bar)
				if g.lane != nil {
					g.lane.End()
				}
				finished <- g
			})
			continue
		}

		var g *groupScan
		select {
		case g = <-finished:
		case <-poll.C:
			continue
		}
		running = slices.DeleteFunc(running, func(o *groupScan) bool { return o == g })
		if len(running) == 0 {
			planner.lookupCap.Store(0)
		}
		plan, nzbs := g.plan, g.nzbs
		if g.stopped { // its narrower window is searched instead
			planner.order = append(planner.order, g.index)
			usablePlans--
			continue
		}
		lastScanOK = g.err == nil
		if g.err != nil {
			Log.Error("Group '%s': %v", plan.group, g.err)
			continue
		}
		if len(nzbs) == 0 {
			if !plan.narrowed && plan.size() > 0 && plan.ds.GetDroppedRanges() == 0 {
				markScanned(scannedKey(server, plan.group), plan.first, plan.last)
			}
			Log.Warn("No result found in group '%s'", plan.group)
			continue
		}
		complete := false
		for _, nzb := range nzbs {
			nzbparser.MakeUnique(nzb)
			nzbparser.ScanNzbFile(nzb)
			sort.Sort(nzb.Files)
			for id := range nzb.Files {
				sort.Sort(nzb.Files[id].Segments)
			}
			if len(nzbs) == 1 && handedOver == nil && repairable(nzb) {
				stopScans() // (the question stands alone, and SABnzbd gets the connections)
				searchOn(nzb, name)
			} else {
				processResult(nzb, name)
			}
			if nzb.Files.Len() >= nzb.TotalFiles && nzb.Segments >= nzb.TotalSegments {
				complete = true
			}
		}
		if complete && conf.Directsearch.StopWhenComplete {
			Log.Info("Complete post found in '%s': skipping the remaining groups", plan.group)
			return nil
		}
		if !complete && span == nil {
			if candidate := nzbDateSpan(nzbs); candidate != nil {
				if reason, ok := usablePostSpan(candidate, args.UnixDate, args.IsTimestamp); ok {
					span = candidate
					foundInside = foundInside || span[0] > startDate+windowEdge && span[1] < endDate-windowEdge
					for _, o := range running {
						// a small window is read on, it is done as soon as a new lookup
						if o.plan.size() > restartSize && !o.lane.Hit() {
							o.halt()
						}
					}
				} else {
					Log.Info("Not narrowing later groups by the incomplete post: %s", reason)
				}
			}
		}
	}
	if usablePlans == 0 {
		return fmt.Errorf("date lookup failed in all %d group(s)", len(args.Groups))
	}
	return nil
}

// fastScanGroupCached serves or stores the exact-search result cache when it is
// enabled. Result objects are keyed to the configured wide date window, so a
// group narrowed around an incomplete crosspost bypasses them deliberately.
func fastScanGroupCached(g *groupScan, bar *scanBar) ([]*nzbparser.Nzb, error) {
	p := g.plan
	cacheEnabled := conf.Directsearch.Cache && cacheStore != nil && !p.narrowed
	if cacheEnabled {
		if hit, lines, found := lookupSearchResult(cacheStore, cacheServerKey, p.group, args.Header); found {
			if !hit {
				Log.Info("Result cache: this exact search already ran - nothing found")
				return nil, nil
			}
			Log.Info("Result cache: this exact search already ran - serving %d cached result(s)", len(lines))
			if nzbs := replayMatchedLines(p.group, args.Header, lines); len(nzbs) > 0 {
				return nzbs, nil
			}
			Log.Warn("Result cache: cached hit lines did not produce a result - scanning again")
		}
	}
	nzbs, err := fastScanGroup(g, bar)
	select {
	case <-g.stop:
		return nzbs, err // not read to its end
	default:
	}
	if err == nil && cacheEnabled && p.ds.GetDroppedRanges() == 0 {
		storeSearchResult(cacheStore, cacheServerKey, namespaceKey(p.group), args.Header, p.ds.GetMatchedLines())
	} else if err == nil && cacheEnabled {
		Log.Debug("Result cache: fast scan dropped subject ranges - outcome not cached")
	}
	return nzbs, err
}

func fastScanGroup(g *groupScan, bar *scanBar) ([]*nzbparser.Nzb, error) {
	p := g.plan
	bar.start(p.size())
	t0 := time.Now()
	nzbs, err := p.ds.FastMessageScanner(args.Header, p.first, p.last, nntpDirectSearch.FastScanOptions{
		Center:           p.center,
		Also:             p.also,
		StopWhenComplete: conf.Directsearch.StopWhenComplete,
		ProbeSpacing:     probeSpacing(p.size()),
		ExactCenter:      exactTime(),
		Skip:             p.skip,
		Lane:             g.lane,
		Stop:             g.stop,
	}, bar.add)
	where := ""
	if bar.end(p.size(), p.ds.GetLinesRead()) {
		where = " of '" + p.group + "'"
	}
	Log.Info("Scan%s completed in %s, %s subjects read", where, time.Since(t0).Round(100*time.Millisecond),
		FormatNumberWithApostrophe(uint(p.ds.GetLinesRead())))
	if st := p.ds.GetFastScanStats(); st.Requests > 0 {
		Log.Info("Scan machinery: %d requests (%d hedged, %d retried), %d reaped, %d split, outage pauses %d, probes %d/%d answered, %d subjects scanned in %dms, %d overview lines read in %dms, %d xover chunks, %d hits fused",
			st.Requests, st.Hedges, st.Retries, st.Reaped, st.Splits, st.Pauses, st.ProbeOK, st.Probes, st.Subjects, st.ScanMS, st.Overviews, st.NzbMS, st.XoverChunks, st.FusionHits)
	}
	if dropped := p.ds.GetDroppedRanges(); dropped > 0 && err == nil {
		Log.Warn("Fast scan skipped %d subject range(s) after repeated failures - results may be incomplete", dropped)
	}
	return nzbs, err
}

// probeSpacing: about 2.5 minutes of the group's volume, at least 10,000 articles
// (nzblnk-turbo, simulated on real cases: fewer slow outliers than 5 minutes)
func probeSpacing(size uint) uint {
	secs := endDate - startDate
	if secs <= 0 {
		return 0
	}
	return max(uint(float64(size)/float64(secs)*150), 10000)
}

func fastBoundaryTolerance() time.Duration {
	return time.Duration(conf.Directsearch.BoundariesScannerTolerance) * time.Second
}

// usablePostSpan reports whether the file dates of a partial find describe
// the upload named by the link closely enough to narrow later groups by them.
func usablePostSpan(span []int64, linkUnix int64, exactTimestamp bool) (string, bool) {
	if len(span) != 2 || span[0] <= 0 || span[1] < span[0] {
		return "the file dates are unusable", false
	}
	if span[1]-span[0] > int64(postSpanMax/time.Second) {
		return "the file dates span more than 72 hours and are probably reposts", false
	}
	linkEnd := linkUnix
	if !exactTimestamp {
		linkEnd += 24 * 60 * 60 // a day-precision link covers the whole day
	}
	slack := int64(linkDateSlack / time.Second)
	if span[0] > linkEnd+slack || span[1] < linkUnix-slack {
		return "the file dates are far from the date of the link", false
	}
	return "", true
}

// nzbDateSpan returns the earliest and latest file date of the largest post.
func nzbDateSpan(nzbs []*nzbparser.Nzb) []int64 {
	var best *nzbparser.Nzb
	for _, n := range nzbs {
		if best == nil || n.Segments > best.Segments {
			best = n
		}
	}
	if best == nil {
		return nil
	}
	var lo, hi int64
	for _, f := range best.Files {
		if d := int64(f.Date); d > 0 {
			if lo == 0 || d < lo {
				lo = d
			}
			hi = max(hi, d)
		}
	}
	if lo == 0 {
		return nil
	}
	return []int64{lo, hi}
}

func forwardDirectSearchLog(ctx context.Context, ds *nntpDirectSearch.DirectSearch) {
	for {
		select {
		case <-ctx.Done():
			return
		case message, ok := <-ds.Log:
			if !ok {
				return
			}
			Log.Debug("NNTPDirectSearch: %s", message)
		}
	}
}
