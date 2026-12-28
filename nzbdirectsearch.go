package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"os/user"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Tensai75/fslock"
	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nzbparser"
	progressbar "github.com/schollz/progressbar/v3"
)

var directSearch *nntpDirectSearch.DirectSearch
var startDate int64
var endDate int64
var fastScanStoppedEarly bool
var dateCache *fileDateCache // nil when disabled

// header index: nil when disabled; indexSink collects the names of the group
// being scanned
var (
	headerIdx *headerIndex
	indexSink *indexCollector
)

// indexWindow: articles searched on each side of a position from the header index
const indexWindow = 3_000_000

var noDateWindow bool // no date in the link: window = the last no_date_hours

// probeSpacing: grid spacing for battleship probing, ~2.5 minutes of the group's volume
// (large posts span at least that): some connections read small samples on that grid
// around the provided date while the others scan, so large posts are hit early and the
// scan jumps there. 0 = no probing (the range is small enough that the regular scan is
// faster).
func probeSpacing(rangeSize uint) uint {
	if groupRate <= 0 || rangeSize < 250000 {
		return 0
	}
	return max(uint(groupRate*probeSecondsOfPost), probeMinSpacing)
}

// probe grid: ~2.5 minutes of the group's volume, at least 10,000 articles (nzblnk-turbo,
// simulated on real cases 2026-12: fewer slow outliers than 5 minutes / 20,000)
const (
	probeSecondsOfPost = 150
	probeMinSpacing    = 10_000
)

// envInt: integer from an environment variable (for tests), else the config value
func envInt(name string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(name)); err == nil && v >= 0 {
		Log.Info("%s=%d (from the environment)", name, v)
		return v
	}
	return def
}

func absDiffUint(a, b uint) uint {
	if a > b {
		return a - b
	}
	return b - a
}

// scanCenterUnix: where the outward scan starts. A date given as a whole day
// (DD.MM.YYYY) means "some time that day": start at dayStart (and dayAlso, alsoUnix).
func scanCenterUnix() int64 {
	if !args.IsTimestamp {
		return args.UnixDate + int64(dayStart/time.Second)
	}
	return args.UnixDate
}

// alsoUnix: the second start of a link with a day only (0 = none).
func alsoUnix() int64 {
	if args.IsTimestamp || noDateWindow {
		return 0
	}
	return args.UnixDate + int64(dayAlso/time.Second)
}

// alsoArticle places the second start from the date points the lookup relied on, without a
// lookup of its own (that doubled the date checks in nzblnk-turbo); 0 when not needed or
// not inside first..last.
func alsoArticle(points []nntpDirectSearch.DatePoint, first, last uint) uint {
	t := alsoUnix()
	if t == 0 || len(points) < 2 {
		return 0
	}
	a, ok := estimateArticle(append([]nntpDirectSearch.DatePoint(nil), points...), time.Unix(t, 0))
	if !ok || a <= first || a >= last {
		return 0
	}
	return a
}

var fastCenter uint                         // article at the provided date, from FastBoundaries (0 = unknown)
var fastAlso uint                           // second start of a link with a day only (0 = none)
var fastPoints []nntpDirectSearch.DatePoint // date points of the lookup, to rank chunks by time
var scanGroup string                        // the group being scanned (for the skip range after widening)
var groupRate float64                       // articles per second in the search window of the current group

var FormatNumberWithApostrophe = func(n uint) string {
	return nntpDirectSearch.FormatNumberWithApostrophe(n)
}

func nzbdirectsearch(engine SearchEngine, name string) error {

	if len(results) > 0 && conf.Directsearch.Skip {
		Log.Info("Results already available. Skipping search based on config settings.")
		return nil
	}

	// validate config and arguments
	if conf.Directsearch.Username == "" || conf.Directsearch.Password == "" {
		return errors.New("no or incomplete credentials for usenet server")
	}
	if conf.Directsearch.Host == "" {
		return errors.New("no usenet server host provided")
	}
	if conf.Directsearch.Port <= 0 || conf.Directsearch.Port > 65535 {
		return fmt.Errorf("invalid usenet server port %d", conf.Directsearch.Port)
	}
	if len(args.Groups) == 0 {
		return errors.New("no group provided - the direct search needs the 'g' parameter(s) of the NZBLNK to locate the post")
	}
	if args.UnixDate == 0 {
		// without a date: ask for an approximate date (5 s), otherwise search
		// backwards from now. The scan goes outward from the newest article and stops at the
		// first complete hit, so recent posts are found quickly (window: no_date_hours)
		if conf.Directsearch.NoDateHours <= 0 {
			conf.Directsearch.NoDateHours = 72
		}
		if hint := askForDate(); hint.set {
			if hint.isDay { // same as d=DD.MM.YYYY: the day at 00:00, scan starts at midday
				day := hint.center.Add(-12 * time.Hour)
				args.UnixDate = day.Unix()
				args.IsTimestamp = false
			} else {
				args.UnixDate = hint.center.Unix()
				args.IsTimestamp = true
			}
		} else {
			args.UnixDate = time.Now().Unix()
			args.IsTimestamp = true
			noDateWindow = true
			Log.Warn("No date provided: searching backwards from now (%d hours, setting no_date_hours)", conf.Directsearch.NoDateHours)
		}
	}
	// zero and negative values fall back to the defaults (a negative window gave inverted
	// date ranges); forward_hours = 0 is a valid choice (only backwards)
	if conf.Directsearch.Connections <= 0 {
		conf.Directsearch.Connections = 20
	}
	// NZB_MONKEY_CONNS=<n> lowers the number of connections (throughput tests; never above the config)
	if v := envInt("NZB_MONKEY_CONNS", 0); v > 0 && v < conf.Directsearch.Connections {
		conf.Directsearch.Connections = v
	}
	if conf.Directsearch.Hours <= 0 {
		conf.Directsearch.Hours = 30
	}
	if conf.Directsearch.ForwardHours < 0 {
		conf.Directsearch.ForwardHours = 12
	}
	if conf.Directsearch.OverviewTimeout <= 0 {
		conf.Directsearch.OverviewTimeout = 5
	}
	if conf.Directsearch.OverviewRetries <= 0 {
		conf.Directsearch.OverviewRetries = 3
	}
	if conf.Directsearch.BoundariesScannerTolerance <= 0 {
		conf.Directsearch.BoundariesScannerTolerance = 30
	}

	// NZB_MONKEY_HOURS=<n> overrides hours and forward_hours (testing wider windows
	// without editing the config)
	if v, err := strconv.Atoi(os.Getenv("NZB_MONKEY_HOURS")); err == nil && v > 0 {
		Log.Info("Search window from NZB_MONKEY_HOURS: -%d h / +%d h", v, v)
		conf.Directsearch.Hours = v
		conf.Directsearch.ForwardHours = v
	}

	// set start and end date for search
	setSearchWindow()

	// acquire lock if configured to allow only one instance of the direct search
	if conf.Directsearch.OneInstanceOnly {
		lock, err := acquireLock()
		if err != nil {
			return fmt.Errorf("failed to acquire lock: %v", err)
		}
		defer lock.Unlock()
	}

	// initialize nntp pool
	if err := initNntpPool(); err != nil {
		return err
	} else {
		defer pool.Close()
	}

	// initialize direct search
	directSearchCtx, directSearchCtxCancel := context.WithCancel(context.Background())
	defer directSearchCtxCancel()
	var err error
	directSearch, err = nntpDirectSearch.New(pool, directSearchCtx)
	if err != nil {
		return err
	}
	directSearchConfig := nntpDirectSearch.DirectSearchConfig{
		Connections:                uint(conf.Directsearch.Connections),
		OverviewRetries:            uint(conf.Directsearch.OverviewRetries),
		OverviewTimeout:            uint(conf.Directsearch.OverviewTimeout),
		BoundariesScannerTolerance: uint(conf.Directsearch.BoundariesScannerTolerance),
		// window edges and the scan start need no more precision than one scan chunk
		FastBoundariesMinSpan: 5000,
	}
	err = directSearch.SetConfig(directSearchConfig)
	if err != nil {
		return fmt.Errorf("failed to set direct search config: %v", err)
	}
	if v := envInt("NZB_MONKEY_OV_CHUNK", 0); v > 0 {
		nntpDirectSearch.FastOverviewChunk = uint(v)
	}
	if conf.Directsearch.DateCache && os.Getenv("NZB_MONKEY_NO_DATE_CACHE") == "" {
		if c := newFileDateCache(conf.Directsearch.Host); c != nil {
			dateCache = c
			directSearch.SetDateCache(c)
			Log.Debug("Date cache: %s", c.dir)
		}
	}
	if conf.Directsearch.HeaderIndex && os.Getenv("NZB_MONKEY_NO_HEADER_INDEX") == "" {
		headerIdx = newHeaderIndex(conf.Directsearch.Host, conf.Directsearch.HeaderIndexMaxMB)
	}

	// start debug log listener
	go func() {
		for {
			select {
			case <-directSearchCtx.Done():
				return
			case debugLog, ok := <-directSearch.Log:
				if !ok {
					return
				}
				Log.Debug("NNTPDirectSearch: %s", debugLog)
			}
		}
	}()

	// search; when nothing was found the window is widened twice by itself, then the user
	// may widen it four times more
	widenFactor, scanned = 1, map[string][2]uint{}
	for {
		if searchGroups(name) {
			return nil
		}
		if !widenWindow() {
			return nil
		}
		setSearchWindow()
	}
}

// searchGroups searches all groups of the link once; true if anything was found.
func searchGroups(name string) (found bool) {
	// several groups: determine the ranges (cheap), then scan the
	// group with the fewest articles first; crossposts are the same articles, so a
	// complete post ends the search
	var plans []*groupPlan
	var live *livePlanner
	// header index: groups where the header was seen before are searched first, right at
	// that position; the groups are then planned only when needed (if the post isn't at the
	// remembered position or is incomplete), so a hit needs no date lookup at all
	idx := indexPlans(args.Groups)
	if len(idx) > 0 {
		for _, group := range args.Groups {
			plans = append(plans, &groupPlan{group: group, lazy: true})
		}
	} else if est := orderFromDateCache(args.Groups); est != nil {
		// every window can be estimated from the date cache: the order is known without
		// asking the server; each group is planned exactly only when it is searched, so the
		// scan starts after one group's date lookup instead of the slowest one's
		plans = est
	} else if len(args.Groups) > 1 {
		// all groups are looked up at the same time; the search starts in a group as soon
		// as its window is known to be the smallest
		Log.Info("Step 1/3: finding the search window in %d groups at the same time (%s to %s) ...", len(args.Groups),
			time.Unix(startDate, 0).Format("02.01.2006 15:04:05 MST"), time.Unix(endDate, 0).Format("02.01.2006 15:04:05 MST"))
		targets := []time.Time{time.Unix(startDate, 0), time.Unix(endDate, 0), time.Unix(scanCenterUnix(), 0)}
		t0 := time.Now()
		// every group may use all connections: the pool shares them, and a group that is
		// done early leaves its connections to the others
		conns := int(conf.Directsearch.Connections)
		live = startLivePlanner(args.Groups, conns, func(group string, hooks nntpDirectSearch.BoundaryHooks) *groupPlan {
			return lookupGroup(group, targets, conns, hooks, t0)
		})
	} else {
		for _, group := range args.Groups {
			plans = append(plans, &groupPlan{group: group, lazy: true})
		}
	}

	plans = append(idx, plans...)
	if live != nil {
		defer live.stop()
	}
	next := func(i int) *groupPlan {
		if i < len(plans) {
			return plans[i]
		}
		if live != nil {
			return live.next()
		}
		return nil
	}
	more := func(i int) bool { // anything left after plan i
		return i < len(plans)-1 || (live != nil && live.left() > 0)
	}

	// iterate over groups
	var postSpan []int64 // earliest and latest file date of a post found incomplete: narrows the next groups
	searched := map[string]bool{}
	groupSearched := false // a group was searched without an error (first_group_only)
	for i := 0; ; i++ {
		plan := next(i)
		if plan == nil {
			break
		}
		if !plan.fromIndex && searched[plan.group] {
			continue // already found complete or partly via the header index
		}
		group := plan.group
		// first_group_only: stop after the first group that was searched without an error
		// (a miss at the remembered index position does not count, its normal plan follows)
		if conf.Directsearch.FirstGroupOnly && groupSearched {
			Log.Info("Skipping other groups based on config settings.")
			return found
		}
		Log.Info("Step 2/3: searching for the header in '%s' ...", group)
		if postSpan != nil {
			narrowPlan(plan, postSpan)
		}

		if live != nil {
			live.yield()
		}
		nzbFiles, searchInGroupError := searchInGroup(plan)
		if live != nil {
			live.unyield()
		}
		if plan.fromIndex && (searchInGroupError != nil || len(nzbFiles) == 0) {
			Log.Info("Header index: the post is not at the remembered position in '%s' - searching normally", group)
			continue // the group's normal plan follows
		}
		searched[group] = true
		if searchInGroupError == nil {
			groupSearched = true
		}
		if searchInGroupError != nil {
			Log.Error(searchInGroupError.Error())
			continue
		}
		if len(nzbFiles) == 0 {
			Log.Warn("No result found in group '%s'", group)
			continue
		}
		complete := false
		found = true
		for _, nzb := range nzbFiles {
			nzbparser.MakeUnique(nzb)
			nzbparser.ScanNzbFile(nzb)
			sort.Sort(nzb.Files)
			for id := range nzb.Files {
				sort.Sort(nzb.Files[id].Segments)
			}
			processResult(nzb, name)
			if nzb.Files.Len() >= nzb.TotalFiles && nzb.Segments >= nzb.TotalSegments {
				complete = true
			}
		}
		if complete && conf.Directsearch.StopWhenComplete && more(i) {
			Log.Info("Complete post found in '%s': skipping the remaining groups (stop_when_complete)", group)
			return true
		}
		if !complete && postSpan == nil && more(i) {
			postSpan = nzbDateSpan(nzbFiles)
		}
	}
	return found
}

// indexPlans returns a plan for every group whose header index knows the header: a window
// of indexWindow articles on each side of the remembered position, no date lookup.
func indexPlans(groups []string) []*groupPlan {
	if headerIdx == nil {
		return nil
	}
	keys := headerKeys(args.Header)
	if len(keys) == 0 {
		return nil
	}
	var plans []*groupPlan
	for _, g := range groups {
		arts := headerIdx.Lookup(g, keys)
		if len(arts) == 0 {
			continue
		}
		// several posts of that name: the one nearest the date in the link, else the newest
		art := arts[len(arts)-1]
		if dateCache != nil {
			if est, ok := estimateArticle(dateCache.Points(g), time.Unix(scanCenterUnix(), 0)); ok {
				for _, a := range arts {
					if absDiffUint(a, est) < absDiffUint(art, est) {
						art = a
					}
				}
			}
		}
		Log.Info("Step 1/3: header index: '%s' was seen in '%s' at article %s - searching there first",
			args.Header, g, FormatNumberWithApostrophe(art))
		p := &groupPlan{group: g, center: art, fromIndex: true}
		p.boundaries.FirstMessage.MessageID = art - min(art, indexWindow)
		p.boundaries.LastMessage.MessageID = art + indexWindow
		plans = append(plans, p)
	}
	return plans
}

// setSearchWindow derives start and end date of the search from the date and the
// configured hours (or no_date_hours when the link has no date).
func setSearchWindow() {
	hour := int64(60 * 60)
	f := int64(max(widenFactor, 1))
	if noDateWindow {
		startDate = args.UnixDate - int64(conf.Directsearch.NoDateHours)*hour*f
		endDate = args.UnixDate
		return
	}
	startDate = args.UnixDate - int64(conf.Directsearch.Hours)*hour*f
	fwd := int64(conf.Directsearch.ForwardHours) * hour * f
	if args.IsTimestamp {
		endDate = args.UnixDate + fwd
		return
	}
	// a day only: the whole day, and at most dayAfter (times the widening) after it
	endDate = args.UnixDate + 24*hour + min(fwd, int64(dayAfter/time.Second)*f)
}

// A link with a day only (no time) is searched outward from dayStart and dayAlso on that
// day at once, at the same pace in time, and only dayAfter after its end. Of 59 such links
// (nzblnk-turbo, 2026-12) none was posted after the day (the forum post follows the
// upload), most in the afternoon and evening, 11 between 6 and 8:20 in the morning. Live on
// 20 links: 16:00 alone 585 s in all, 16:00 and 6:00 416 s.
const (
	dayStart = 16 * time.Hour
	dayAlso  = 6 * time.Hour
	dayAfter = 4 * time.Hour
)

// widenFactor: how often the configured window has been multiplied (1 = as configured).
// scanned: per group the article range read completely in an earlier round, not read again
// after widening.
var (
	widenFactor int
	scanned     map[string][2]uint
)

// groupPlan: the search range of one group, determined before scanning.
type groupPlan struct {
	group      string
	boundaries nntpDirectSearch.BoundariesScannerResult
	center     uint
	also       uint                         // second start (0 = none)
	points     []nntpDirectSearch.DatePoint // date points of the lookup
	err        error
	lazy       bool // not planned yet (single group, header index or date cache order): plan right before scanning
	fromIndex  bool // window around a position from the header index (no date lookup)
}

func (p *groupPlan) size() uint {
	if p.boundaries.LastMessage.MessageID < p.boundaries.FirstMessage.MessageID {
		return 0
	}
	return p.boundaries.LastMessage.MessageID - p.boundaries.FirstMessage.MessageID + 1
}

// livePlanner determines the search ranges of all groups at the same time (the
// connections are shared between the groups) and hands out the group to search next as
// soon as its window is known to be the smallest: every group still being looked up has
// a lower bound for its window above that size. Each group is selected again before it is
// scanned (searchInGroup).
type livePlanner struct {
	mu      sync.Mutex
	pending map[string]bool
	lower   map[string]uint // lower bound of the window of a group still being looked up
	ready   []*groupPlan
	changed chan struct{}
	cap     atomic.Int32 // connections per lookup while a search runs (0 = all)
	conns   int
	done    chan struct{}
}

// startLivePlanner starts lookup for every group.
func startLivePlanner(groups []string, conns int, lookup func(group string, hooks nntpDirectSearch.BoundaryHooks) *groupPlan) *livePlanner {
	lp := &livePlanner{pending: map[string]bool{}, lower: map[string]uint{}, changed: make(chan struct{}, 1),
		conns: conns, done: make(chan struct{})}
	for _, g := range groups {
		lp.pending[g] = true
	}
	for _, group := range groups {
		go func() {
			hooks := nntpDirectSearch.BoundaryHooks{Cap: &lp.cap, Window: func(min, _ uint) {
				lp.mu.Lock()
				lp.lower[group] = min
				lp.mu.Unlock()
				lp.signal()
			}}
			p := lookup(group, hooks)
			lp.mu.Lock()
			delete(lp.pending, group)
			lp.ready = append(lp.ready, p)
			lp.mu.Unlock()
			lp.signal()
		}()
	}
	return lp
}

func (lp *livePlanner) signal() {
	select {
	case lp.changed <- struct{}{}:
	default:
	}
}

// next returns the group to search next (nil when all are done): the ready group with the
// smallest window once every group still being looked up is known to be larger; groups
// whose lookup failed come last.
func (lp *livePlanner) next() *groupPlan {
	for {
		lp.mu.Lock()
		if len(lp.ready) == 0 && len(lp.pending) == 0 {
			lp.mu.Unlock()
			return nil
		}
		bi := -1
		for i, r := range lp.ready {
			if r.err == nil && (bi < 0 || r.size() < lp.ready[bi].size()) {
				bi = i
			}
		}
		if bi < 0 && len(lp.pending) == 0 {
			bi = 0 // only failed lookups are left: report them
		}
		if bi >= 0 {
			best := lp.ready[bi]
			ok := true
			for g := range lp.pending {
				if lp.lower[g] <= best.size() {
					ok = false
				}
			}
			if ok || best.err != nil {
				lp.ready = append(lp.ready[:bi], lp.ready[bi+1:]...)
				pending := len(lp.pending)
				lp.mu.Unlock()
				if best.err == nil {
					if pending > 0 {
						Log.Info("Search order: '%s' next (%s articles); %d more still being looked up, all larger",
							best.group, FormatNumberWithApostrophe(best.size()), pending)
					} else {
						Log.Info("Search order: '%s' next (%s articles)", best.group, FormatNumberWithApostrophe(best.size()))
					}
				}
				return best
			}
		}
		lp.mu.Unlock()
		select {
		case <-lp.changed:
		case <-lp.done:
			return nil
		}
	}
}

// left counts the groups not handed out yet.
func (lp *livePlanner) left() int {
	lp.mu.Lock()
	defer lp.mu.Unlock()
	return len(lp.ready) + len(lp.pending)
}

// yield: while a group is searched, the lookups still running use fewer connections (at
// least 4 each); unyield gives them all again.
func (lp *livePlanner) yield() {
	lp.mu.Lock()
	pending := len(lp.pending)
	lp.mu.Unlock()
	if pending > 0 {
		lp.cap.Store(int32(max(4, lp.conns/4/pending)))
	}
}

func (lp *livePlanner) unyield() { lp.cap.Store(0) }

// stop ends waiting in next (the lookups still running finish on their own).
func (lp *livePlanner) stop() {
	select {
	case <-lp.done:
	default:
		close(lp.done)
	}
}

// lookupGroup looks up the search range of one group.
func lookupGroup(group string, targets []time.Time, conns int, hooks nntpDirectSearch.BoundaryHooks, t0 time.Time) *groupPlan {
	p := &groupPlan{group: group}
	hooks.Points = func(pts []nntpDirectSearch.DatePoint) { p.points = pts }
	res, _, _, err := directSearch.FastBoundariesInGroupWith(group, targets, boundaryTolerance(), conns, hooks)
	if err != nil {
		p.err = fmt.Errorf("failed to determine the search range in group '%s': %v", group, err)
		return p
	}
	if err := windowBeyondRetention(group, res[0].Low, time.Unix(endDate, 0)); err != nil {
		p.err = err
		return p
	}
	p.boundaries.FirstMessage = res[0].Low
	p.boundaries.LastMessage = res[1].High
	if p.boundaries.LastMessage.Date.IsZero() { // window reaches the newest article
		p.boundaries.LastMessage.Date = time.Now()
	}
	p.center = res[2].Low.MessageID
	p.also = alsoArticle(p.points, p.boundaries.FirstMessage.MessageID, p.boundaries.LastMessage.MessageID)
	Log.Info("  %s: %s (%s articles, %s)", group, describeBoundary(res[2]),
		FormatNumberWithApostrophe(p.size()), time.Since(t0).Round(100*time.Millisecond))
	Log.Debug("Range in '%s': %s to %s", group,
		FormatNumberWithApostrophe(p.boundaries.FirstMessage.MessageID), FormatNumberWithApostrophe(p.boundaries.LastMessage.MessageID))
	return p
}

// windowBeyondRetention: the first article at or after the window's start is dated after
// its end, so the server has nothing from the window in this group - almost always because
// the link's date is older than the server's header (overview) retention, which is far
// shorter than its article retention on some providers (seen: back to mid-2023 or 2024).
// The group is skipped with that explanation instead of being scanned for nothing.
func windowBeyondRetention(group string, first nntpDirectSearch.BoundariesScannerResultMessage, end time.Time) error {
	if first.Date.IsZero() || !first.Date.After(end) {
		return nil
	}
	return fmt.Errorf("no headers in '%s' from the search window: the oldest one at or after its start is from %s (the post is probably older than this server's header retention)",
		group, first.Date.Local().Format("02.01.2006 15:04 MST"))
}

// narrowSpanMargin: crossposts carry the same articles at the same time; searching the other
// groups this far around the found post's file dates is enough to find missing files.
const narrowSpanMargin = time.Hour

// nzbDateSpan returns the earliest and latest file date of the largest NZB (nil if unknown).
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
		d := int64(f.Date)
		if d <= 0 {
			continue
		}
		if lo == 0 || d < lo {
			lo = d
		}
		if d > hi {
			hi = d
		}
	}
	if lo == 0 {
		return nil
	}
	return []int64{lo, hi}
}

// orderFromDateCache returns lazy plans for all groups, smallest estimated window first,
// if the date cache can estimate the window of every group (nil otherwise).
func orderFromDateCache(groups []string) []*groupPlan {
	if dateCache == nil || len(groups) < 2 {
		return nil
	}
	from, to := time.Unix(startDate, 0), time.Unix(endDate, 0)
	type est struct {
		group string
		size  uint
	}
	var ests []est
	for _, g := range groups {
		a, okA := estimateArticle(dateCache.Points(g), from)
		b, okB := estimateArticle(dateCache.Points(g), to)
		if !okA || !okB || b < a {
			return nil
		}
		ests = append(ests, est{g, b - a + 1})
	}
	sort.SliceStable(ests, func(i, j int) bool { return ests[i].size < ests[j].size })
	var plans []*groupPlan
	var order []string
	for _, e := range ests {
		plans = append(plans, &groupPlan{group: e.group, lazy: true})
		order = append(order, fmt.Sprintf("%s (~%s articles)", e.group, FormatNumberWithApostrophe(e.size)))
	}
	Log.Info("Step 1/3: search order from the date cache (smallest window first): %s", strings.Join(order, ", "))
	return plans
}

// estimateArticle interpolates the article at time t between the cached points around it
// (false if t is not between two cached points).
func estimateArticle(points []nntpDirectSearch.DatePoint, t time.Time) (uint, bool) {
	sort.Slice(points, func(i, j int) bool { return points[i].Article < points[j].Article })
	for i := 1; i < len(points); i++ {
		lo, hi := points[i-1], points[i]
		if lo.Date.Before(t) && !hi.Date.Before(t) {
			f := float64(t.Sub(lo.Date)) / float64(hi.Date.Sub(lo.Date))
			return lo.Article + uint(f*float64(hi.Article-lo.Article)), true
		}
	}
	return 0, false
}

// describeBoundary tells how the article at the date was found, for users following the
// search: "from cache -> too early -> fits" or "from server -> too early (3x) -> too late -> fits".
func describeBoundary(b nntpDirectSearch.FastBoundary) string {
	words := []string{"from server"}
	if b.FromCache {
		words[0] = "from cache"
	}
	for i := 0; i < len(b.Steps); {
		j := i
		for j < len(b.Steps) && b.Steps[j] == b.Steps[i] {
			j++
		}
		w := "too late"
		if b.Steps[i] < 0 {
			w = "too early"
		}
		if j-i > 1 {
			w = fmt.Sprintf("%s (%dx)", w, j-i)
		}
		words = append(words, w)
		i = j
	}
	return strings.Join(words, " -> ") + " -> fits"
}

// narrowPlan limits the search in a further group to the time span of the post found
// (incomplete) in an earlier group, plus narrowSpanMargin on both sides, instead of the
// whole window. On failure the plan is left as it is.
func narrowPlan(plan *groupPlan, span []int64) {
	from := time.Unix(span[0], 0).Add(-narrowSpanMargin)
	to := time.Unix(span[1], 0).Add(narrowSpanMargin)
	res, _, _, err := directSearch.FastBoundariesInGroup(plan.group, []time.Time{from, to, time.Unix(span[0], 0)}, boundaryTolerance(), 0, nil)
	if err != nil {
		Log.Debug("Narrowing the search in '%s' failed: %v", plan.group, err)
		return
	}
	plan.boundaries.FirstMessage = res[0].Low
	plan.boundaries.LastMessage = res[1].High
	if plan.boundaries.LastMessage.Date.IsZero() {
		plan.boundaries.LastMessage.Date = time.Now()
	}
	plan.center, plan.err, plan.lazy = res[2].Low.MessageID, nil, false
	Log.Info("Post found incomplete earlier: searching '%s' only from %s to %s (%s articles)", plan.group,
		from.Format("02.01.2006 15:04 MST"), to.Format("02.01.2006 15:04 MST"), FormatNumberWithApostrophe(plan.size()))
}

// boundaryTolerance: window edges and the start point need no second precision: +-5 min is
// ~40k articles even in alt.binaries.busy, far less than what the scan reads anyway; saves rounds
func boundaryTolerance() time.Duration {
	return max(time.Duration(conf.Directsearch.BoundariesScannerTolerance)*time.Second, 5*time.Minute)
}

// planGroup switches to the group and determines the article range of the search window.
func planGroup(group string) *groupPlan {
	p := &groupPlan{group: group}
	if err := directSearch.SwitchToGroup(group); err != nil {
		p.err = fmt.Errorf("failed to switch to group '%s': %v", group, err)
		return p
	}
	Log.Info("Scanning for first and last message from %s to %s", time.Unix(startDate, 0).Format("02.01.2006 15:04:05 MST"), time.Unix(endDate, 0).Format("02.01.2006 15:04:05 MST"))
	fastCenter, fastPoints = 0, nil
	boundaries, err := scanForBoundaries()
	if err != nil {
		p.err = fmt.Errorf("failed to scan for first and last message: %v", err)
		return p
	}
	if err := windowBeyondRetention(group, boundaries.FirstMessage, time.Unix(endDate, 0)); err != nil {
		p.err = err
		return p
	}
	Log.Info("First message ID set to: %s - Average date: %s", FormatNumberWithApostrophe(boundaries.FirstMessage.MessageID), boundaries.FirstMessage.Date.Local().Format("02.01.2006 15:04 MST"))
	Log.Info("Last message ID set to:  %s - Average date: %s", FormatNumberWithApostrophe(boundaries.LastMessage.MessageID), boundaries.LastMessage.Date.Local().Format("02.01.2006 15:04 MST"))
	p.boundaries, p.center, p.points = boundaries, fastCenter, fastPoints
	p.also = alsoArticle(p.points, boundaries.FirstMessage.MessageID, boundaries.LastMessage.MessageID)
	return p
}

func searchInGroup(plan *groupPlan) ([]*nzbparser.Nzb, error) {
	if plan.lazy {
		*plan = *planGroup(plan.group)
	} else if plan.err == nil {
		// planned earlier while other groups were looked at: select the group again
		if err := directSearch.SwitchToGroup(plan.group); err != nil {
			return nil, fmt.Errorf("failed to switch to group '%s': %v", plan.group, err)
		}
	}
	if plan.err != nil {
		return nil, plan.err
	}
	boundaries := plan.boundaries
	fastCenter, fastAlso, fastPoints = plan.center, plan.also, plan.points
	scanGroup = plan.group
	groupRate = 0
	if d := boundaries.LastMessage.Date.Sub(boundaries.FirstMessage.Date).Seconds(); d > 0 {
		groupRate = float64(plan.size()) / d // articles per second, for the probe spacing
	}

	// start peak rate measurement
	Log.Debug("Starting peak rate measurement.")
	ticker := time.NewTicker(1000 * time.Millisecond)
	totalSearchRange := boundaries.LastMessage.MessageID - boundaries.FirstMessage.MessageID + 1
	Log.Debug("Total search range: %s messages", FormatNumberWithApostrophe(totalSearchRange))
	peakMessagesPerSecond := uint64(0)
	peakBytesPerSecond := uint64(0)
	peakRatesCtx, stopPeakRates := context.WithCancel(context.Background())
	var peakRatesWg sync.WaitGroup
	var stopPeakRateMeasurement = func() {
		ticker.Stop()
		stopPeakRates()
		peakRatesWg.Wait()
	}
	peakRatesWg.Go(func() {
		measurePeakRates(peakRatesCtx, ticker, &peakMessagesPerSecond, &peakBytesPerSecond)
	})

	// remember the names this scan reads in the header index
	if headerIdx != nil {
		indexSink = newIndexCollector(headerIdx, plan.group)
		defer func() {
			added, full, err := indexSink.Flush()
			switch {
			case err != nil:
				Log.Warn("Header index: %v", err)
			case full:
				Log.Debug("Header index: %d names added, size limit reached (header_index_max_mb)", added)
			default:
				Log.Debug("Header index: %d names added for '%s'", added, plan.group)
			}
			indexSink = nil
		}()
	}

	// scan messages for header
	Log.Info("Scanning messages %v to %v (%v messages in total)", FormatNumberWithApostrophe(boundaries.FirstMessage.MessageID), FormatNumberWithApostrophe(boundaries.LastMessage.MessageID), FormatNumberWithApostrophe(totalSearchRange))
	startTime := time.Now()
	nzbFiles, err := scanForHeader(boundaries)
	if err != nil {
		stopPeakRateMeasurement()
		return nil, fmt.Errorf("failed to scan messages: %v", err)
	}

	// stop peak rate measurement and display rates
	stopPeakRateMeasurement()
	// calculate duration
	duration := time.Since(startTime)
	formattedDuration := fmt.Sprintf("%02dm %02ds %03dms", int(duration/time.Minute), int((duration%time.Minute)/time.Second), int((duration%time.Second)/time.Millisecond))
	// get lines read
	linesRead := directSearch.GetLinesRead()
	formattedLinesRead := FormatNumberWithApostrophe(uint(linesRead))
	// calculate average rates (none for a scan shorter than 1 ms)
	var averageMessagesPerSecond, averageBytesPerSecond uint64
	if ms := duration.Milliseconds(); ms > 0 {
		averageMessagesPerSecond = uint64(float64(linesRead) / float64(ms) * 1000)
		averageBytesPerSecond = uint64(float64(directSearch.GetBytesRead()) / float64(ms) * 1000)
	}
	formattedAverageMessagesPerSecond := FormatNumberWithApostrophe(uint(averageMessagesPerSecond))
	// calculate average Mbit/s
	averageMbitPerSecond := float64(averageBytesPerSecond) * 8 / 1000000
	// calculate peake messages per second
	var formatedPeakMessagesPerSecond string
	if peakMessagesPerSecond < averageMessagesPerSecond {
		formatedPeakMessagesPerSecond = formattedAverageMessagesPerSecond
	} else {
		formatedPeakMessagesPerSecond = FormatNumberWithApostrophe(uint(peakMessagesPerSecond))
	}
	// calculate peak Mbit/s
	var peakMbitPerSecond float64
	if peakBytesPerSecond < averageBytesPerSecond {
		peakMbitPerSecond = float64(averageBytesPerSecond) * 8 / 1000000
	} else {
		peakMbitPerSecond = float64(peakBytesPerSecond) * 8 / 1000000
	}
	Log.Info("Scan completed in %s with %s messages processed", formattedDuration, formattedLinesRead)
	if fastScanStoppedEarly {
		Log.Info("Stopped early: a complete post was found (set stop_when_complete = false to scan the whole range)")
	}
	Log.Info("Average rate: %s messages/s / %.2f Mbit/s", formattedAverageMessagesPerSecond, averageMbitPerSecond)
	Log.Info("Peak rate:    %s messages/s / %.2f Mbit/s", formatedPeakMessagesPerSecond, peakMbitPerSecond)
	fmt.Println()

	return nzbFiles, nil
}

func scanForBoundaries() (nntpDirectSearch.BoundariesScannerResult, error) {

	// setup progress bar (a spinner: the number of probes is not known in advance)
	bar := progressbar.NewOptions(-1,
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(time.Millisecond*100),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	)
	iterationFunc := func() {
		bar.Add(1)
	}

	// start, end and the provided date in one go: parallel Date probes, galloping from the
	// newest article; the article at the provided date is where the scan starts
	var boundaries nntpDirectSearch.BoundariesScannerResult
	res, err := directSearch.FastBoundariesWith([]time.Time{time.Unix(startDate, 0), time.Unix(endDate, 0), time.Unix(scanCenterUnix(), 0)}, boundaryTolerance(), iterationFunc,
		nntpDirectSearch.BoundaryHooks{Points: func(pts []nntpDirectSearch.DatePoint) { fastPoints = pts }})
	bar.Finish()
	fmt.Println()
	if err != nil {
		return boundaries, err
	}
	boundaries.FirstMessage = res[0].Low
	boundaries.LastMessage = res[1].High
	fastCenter = res[2].Low.MessageID
	Log.Info("Step 1/3: search window %s", describeBoundary(res[2]))
	if boundaries.LastMessage.Date.IsZero() { // window reaches the newest article
		boundaries.LastMessage.Date = time.Now()
	}
	return boundaries, nil
}

func scanForHeader(boundaries nntpDirectSearch.BoundariesScannerResult) ([]*nzbparser.Nzb, error) {

	firstMessageID := boundaries.FirstMessage.MessageID
	lastMessageID := boundaries.LastMessage.MessageID
	maxIterations := int(lastMessageID - firstMessageID + 1)

	// setup progress bar
	progressbarOptions := []progressbar.Option{
		progressbar.OptionSetDescription("   Scanning ... "),
		progressbar.OptionSetRenderBlankState(true),
		progressbar.OptionThrottle(time.Millisecond * 100),
		progressbar.OptionShowElapsedTimeOnFinish(),
		progressbar.OptionUseANSICodes(conf.Directsearch.UseANSICodes),
	}
	if conf.Directsearch.ShowCounter {
		progressbarOptions = append(progressbarOptions, progressbar.OptionShowCount())
	}
	bar := progressbar.NewOptions(maxIterations, progressbarOptions...)
	iterationFunc := func() {
		bar.Add(1)
	}

	// scan for header
	var nzbFiles []*nzbparser.Nzb
	var err error
	// the provided date lies between start and end date: interpolate its article number
	// and scan outward from there
	center := fastCenter
	if center < firstMessageID || center > lastMessageID {
		center = firstMessageID
	}
	if fastCenter == 0 && endDate > startDate && lastMessageID > firstMessageID {
		frac := float64(scanCenterUnix()-startDate) / float64(endDate-startDate)
		center = firstMessageID + uint(frac*float64(lastMessageID-firstMessageID))
	}
	Log.Debug("Fast scan: starting at message %s (article at the provided date)", FormatNumberWithApostrophe(center))
	also := fastAlso
	if also != 0 {
		Log.Info("A day without a time: scanning outward from %s and from %s at once",
			time.Unix(scanCenterUnix(), 0).Format("15:04"), time.Unix(alsoUnix(), 0).Format("15:04"))
		Log.Debug("Fast scan: second start at message %s (from the date points of the lookup)", FormatNumberWithApostrophe(also))
	}
	skip := scanned[scanGroup] // read completely before the window was widened
	if skip[1] > 0 {
		Log.Info("Not reading again the %s articles searched before widening", FormatNumberWithApostrophe(skip[1]-skip[0]+1))
	}
	complete := false // read every article without a hit: remembered for a wider window
	nzbFiles, err = directSearch.FastMessageScanner(args.Header, firstMessageID, lastMessageID,
		nntpDirectSearch.FastScanOptions{
			Center:           center,
			Also:             also,
			Points:           fastPoints,
			Skip:             skip,
			StopWhenComplete: conf.Directsearch.StopWhenComplete,
			// test overrides for throughput experiments (0 = library defaults)
			ChunkSize:    uint(envInt("NZB_MONKEY_CHUNK", 0)),
			InnerChunk:   uint(envInt("NZB_MONKEY_INNER_CHUNK", 0)),
			OuterChunk:   uint(envInt("NZB_MONKEY_OUTER_CHUNK", 0)),
			Depth:        envInt("NZB_MONKEY_DEPTH", 0),
			HedgeAfter:   time.Duration(envInt("NZB_MONKEY_HEDGE_MS", 0)) * time.Millisecond,
			ProbeSpacing: probeSpacing(lastMessageID - firstMessageID + 1),
			OnEvent:      func(e string) { fmt.Println(); Log.Info("%s", e) },
			OnStatus:     scanStatusPrinter(bar),
			SubjectSink:  subjectSinks(subjectDump(), indexSink),
			ProbeConns:   envInt("NZB_MONKEY_PROBE_CONNS", conf.Directsearch.ProbeConnections),
			ProbeDelay:   time.Duration(envInt("NZB_MONKEY_PROBE_DELAY", conf.Directsearch.ProbeDelay)) * time.Second,
			Stats: func(s nntpDirectSearch.FastScanStats) {
				Log.Debug("Fast scan: %d of %d chunks scanned (%d re-requested), %s subjects, %d hits, stopped early: %v, subjects %s, overviews %s",
					s.ChunksScanned, s.ChunksTotal, s.ChunksHedged, FormatNumberWithApostrophe(uint(s.SubjectsRead)),
					s.Hits, s.StoppedEarly, s.Phase1.Round(time.Millisecond), s.Phase2.Round(time.Millisecond))
				if s.Probes > 0 {
					if s.ProbeHit > 0 {
						Log.Debug("Fast scan: probe hit at message %s after %d probes / %s (distance from start: %s articles)",
							FormatNumberWithApostrophe(s.ProbeHit), s.Probes, s.ProbeHitAfter.Round(time.Millisecond),
							FormatNumberWithApostrophe(absDiffUint(s.ProbeHit, center)))
					} else {
						Log.Debug("Fast scan: %d probes, no probe hit", s.Probes)
					}
				}
				if s.StoppedEarly {
					fastScanStoppedEarly = true
				}
				if s.ChunksFailed > 0 {
					Log.Warn("%d parts of the range (%s articles) could not be read from the server; the result may be incomplete",
						s.ChunksFailed, FormatNumberWithApostrophe(s.FailedArticles))
				}
				complete = s.ChunksFailed == 0 && s.Hits == 0 && !s.StoppedEarly
			},
		}, iterationFunc)
	bar.ChangeMax64(int64(directSearch.GetLinesRead()))
	bar.Finish()
	fmt.Println()
	if err != nil {
		return nzbFiles, err
	}
	if complete && len(nzbFiles) == 0 && scanned != nil {
		// the old skip range lies inside this one (a window only grows)
		scanned[scanGroup] = [2]uint{firstMessageID, lastMessageID}
	}

	return nzbFiles, nil
}

// subjectDump: NZB_MONKEY_DUMP_SUBJECTS=<file> appends "article<TAB>subject" for every
// subject read (analysis of header statistics; nil when unset).
func subjectDump() func(uint, []byte) {
	path := os.Getenv("NZB_MONKEY_DUMP_SUBJECTS")
	if path == "" {
		return nil
	}
	// never fill the disk: stop at NZB_MONKEY_DUMP_MAX_MB (default 500) or at the first
	// write error (a whole day of a busy group is several GB of subjects)
	limit := int64(envInt("NZB_MONKEY_DUMP_MAX_MB", 500)) << 20
	f, err := os.OpenFile(path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		Log.Warn("NZB_MONKEY_DUMP_SUBJECTS: %v", err)
		return nil
	}
	var mu sync.Mutex
	var written int64
	stopped := false
	w := bufio.NewWriterSize(f, 1<<20)
	stop := func(why string) { // caller holds mu
		stopped = true
		w.Flush()
		f.Close()
		Log.Warn("NZB_MONKEY_DUMP_SUBJECTS: %s - the dump stops here (%d MB written)", why, written>>20)
	}
	go func() { // flush now and then; the program exits without closing
		for range time.Tick(time.Second) {
			mu.Lock()
			if !stopped {
				if err := w.Flush(); err != nil {
					stop(err.Error())
				}
			}
			mu.Unlock()
		}
	}()
	return func(n uint, v []byte) {
		mu.Lock()
		defer mu.Unlock()
		if stopped {
			return
		}
		k, err := fmt.Fprintf(w, "%d\t%s\n", n, v)
		written += int64(k)
		switch {
		case err != nil:
			stop(err.Error())
		case written >= limit:
			stop(fmt.Sprintf("limit of %d MB reached (NZB_MONKEY_DUMP_MAX_MB)", limit>>20))
		}
	}
}

// subjectSinks combines the subject dump and the header index collector (either may be nil).
func subjectSinks(dump func(uint, []byte), c *indexCollector) func(uint, []byte) {
	switch {
	case c == nil:
		return dump
	case dump == nil:
		return c.Sink
	}
	return func(n uint, v []byte) {
		dump(n, v)
		c.Sink(n, v)
	}
}

// scanStatusPrinter shows the phase of the scan in the progress bar's description and
// prints a line when the phase changes: probes missing, hit, collecting the post, complete,
// fetching the full headers.
func scanStatusPrinter(bar *progressbar.ProgressBar) func(nntpDirectSearch.FastScanStatus) {
	phase := ""
	lastDesc := ""
	return func(st nntpDirectSearch.FastScanStatus) {
		if st.Phase != phase {
			switch st.Phase {
			case "collecting":
				fmt.Println()
				Log.Info("Hit! Found the header - collecting the whole post (its start and end) ...")
			case "complete":
				fmt.Println()
				Log.Info("Found the complete post: %d/%d files", st.Files, st.TotalFiles)
			case "overviews":
				fmt.Println()
				Log.Info("Step 3/3: downloading the full headers of %s articles ...", FormatNumberWithApostrophe(uint(st.Hits)))
			}
			phase = st.Phase
		}
		var desc string
		switch st.Phase {
		case "searching":
			desc = "   Searching ... "
			if st.Probes > 0 && !st.ProbeHit {
				desc = fmt.Sprintf("   Searching (%d probes: miss) ... ", st.Probes)
			}
		case "collecting":
			if st.TotalFiles > 0 {
				desc = fmt.Sprintf("   Collecting: %d/%d files ... ", st.Files, st.TotalFiles)
			} else {
				desc = "   Collecting ... "
			}
		case "complete":
			desc = fmt.Sprintf("   Complete: %d/%d files ", st.Files, st.TotalFiles)
		case "overviews":
			desc = "   Downloading headers ... "
		default:
			return
		}
		if desc != lastDesc {
			bar.Describe(desc)
			lastDesc = desc
		}
	}
}

func measurePeakRates(ctx context.Context, ticker *time.Ticker, peakMessagesPerSecond *uint64, peakBytesPerSecond *uint64) {
	var lastMessages uint64
	var lastBytes uint64
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			currentMessages := directSearch.GetLinesRead()
			currentBytes := directSearch.GetBytesRead()
			messagesThisSecond := currentMessages - lastMessages
			bytesThisSecond := currentBytes - lastBytes
			if messagesThisSecond > *peakMessagesPerSecond {
				*peakMessagesPerSecond = messagesThisSecond
			}
			if bytesThisSecond > *peakBytesPerSecond {
				*peakBytesPerSecond = bytesThisSecond
			}
			lastMessages = currentMessages
			lastBytes = currentBytes
		}
	}
}

// lockFileName contains the user id: in a temp dir shared by all users (Linux /tmp) a
// lock file made by one user can be neither locked nor removed by another.
func lockFileName() string {
	if u, err := user.Current(); err == nil && u.Uid != "" {
		return fmt.Sprintf("directSearch-%s.lock", u.Uid)
	}
	return "directSearch.lock"
}

func acquireLock() (*fslock.Lock, error) {
	lockFilePath := filepath.Join(tempPath, lockFileName())
	lock := fslock.New(lockFilePath)
	err := lock.TryLock()
	if err == nil {
		return lock, nil
	}
	if !errors.Is(err, fslock.ErrLocked) {
		return nil, err
	}
	Log.Warn("Another instance of the direct search is already running. Waiting for lock to be released...")
	err = lock.Lock()
	if err != nil {
		return nil, err
	}
	return lock, nil
}
