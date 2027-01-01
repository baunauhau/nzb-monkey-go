package nntpDirectSearch

// FastMessageScanner: a faster alternative to MessageScanner for finding one post.
//
// Phase 1 reads only the Subject header (XHDR, compressed if the connection supports it)
// in chunks ordered by their distance to a start article, usually the one posted at the
// date in the link, and stops as soon as the hits form a complete post. Phase 2 reads the
// full overview lines of the matching articles only and builds the NZBs with the line
// scanner of MessageScanner, so the result is the same.
//
// Measured on one large provider (40 connections): a small post 1.5 h from the date in a
// group with ~12 M articles a day took 309 s with MessageScanner (3.3 GB of overview
// lines) and 11-22 s with FastMessageScanner.

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"html"
	"os"
	"regexp"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Tensai75/nntp"
	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// FastScanOptions controls FastMessageScanner.
type FastScanOptions struct {
	// Center: the article to start from; chunks are read in order of their distance to it
	// (0 = newest first).
	Center uint
	// StopWhenComplete ends the scan as soon as the hits form a complete post.
	StopWhenComplete bool
	// ProbeSpacing > 0: before scanning a large range, all connections read small samples
	// of subjects on a grid with this spacing around Center ("battleship" probing). A
	// large post far from Center is hit within seconds; the scan then continues outward
	// from the hit. Good value: about 2.5 minutes of the group's volume in articles. After
	// this coarse grid, grids of half the pitch follow (down to probeMinPitch), read by a
	// few connections only while the others scan.
	ProbeSpacing uint
	// Also (0 = none): a second start, for a link with a day only (the morning as well as
	// the afternoon): chunks are read by their distance to the nearer of the two.
	Also uint
	// ExactCenter: Center is where the post was made (the link gives its exact time), not
	// a guess: no connection waits for the coarse grid, all but the few that keep probing
	// scan from Center at once (as nzblnk-turbo does).
	ExactCenter bool
	// Skip (0,0 = none): articles first..last not to read again, a range searched in full
	// before the window was widened.
	Skip [2]uint
	// Lane (nil = all connections): the scan's place among scans of other groups that run
	// at the same time.
	Lane *ShareLane
	// Stop ends the scan when closed; what it found until then is returned.
	Stop <-chan struct{}
}

// variables only so that tests can shorten them
var (
	fastHedge     = 4 * time.Second  // a request without an answer this long is sent again
	fastHedgeMax  = 12 * time.Second // the longest that wait grows on a slow server
	fastStall     = 20 * time.Second // a request that receives nothing this long fails
	fastDrain     = 2 * time.Second  // answers in flight read out this long when the scan completes
	fastIdleHedge = time.Second      // a silent chunk at the scan tail is doubled this soon
	fastDeadAfter = 8 * time.Second  // a chunk silent this long although doubled is dead
	// while no request at all gets data, the server or the line is probably
	// down: failed copies blame the outage instead of their range, nothing new
	// is sent for a pause that grows from 0.5 to 8 s, and after fastOutage
	// without any data the scan ends as errServerDown (< 0 = never)
	fastOutage = time.Minute
	// the send pause during an outage grows from fastPauseMin to fastPauseMax
	fastPauseMin = 500 * time.Millisecond
	fastPauseMax = 8 * time.Second
	// articles per XHDR request. A request has a large fixed cost on typical
	// providers, but a scan that can stop early wastes whatever the in-flight
	// chunks cover beyond the post - so searches read with small chunks and
	// full scans (which must cover everything anyway) with large ones.
	fastChunk       uint = 5000 // full scans
	fastSearchChunk uint = 2500 // scans that may stop when the post completes
	// a scan chunk is read as overview lines when every item of the request
	// overlaps this article distance around the hits known so far
	xoverNear uint = 10000
	// for tests: called with each matching article just before it is recorded
	fastHitHook func(n uint)
	// XHDR requests pipelined per connection (a var so tests can serialize scans)
	fastDepth = 2
)

const (
	fastCopies     = 2      // copies of a request at the same time
	probeSize      = 100    // subjects per probe
	probeMinRange  = 250000 // probe only ranges of at least this many articles
	probeMax       = 20000  // probes per scan at most (coarse grid and finer ones)
	probeCoarseMax = 400    // probes of the coarse grid at most
	probeMinPitch  = 5000   // the finest probe grid
	overviewChunk  = 2000   // articles per XOVER request in phase 2
	sampleChunks   = 100    // a window of at most this many chunks is its own sample
)

// fastItem is one range to read: a chunk of the scan, a probe, or a range of overviews.
//
// Coverage tracking follows baunauhau/nzblnk-turbo internal/search/scan.go (MIT):
// every copy records the span it read, coverage is the part of first..last the spans
// reach without a gap, and a bit per article makes the sink see it exactly once -
// so a copy sent again (a hedge, a retry, a rescue piece) starts after what the
// copies before it already delivered instead of reading the whole range again.
type fastItem struct {
	first, last uint
	probe       bool
	piece       bool // part of a chunk that kept failing (not split again)
	done        bool
	queued      bool // waiting to be sent (first time or again after a failure)
	hedged      bool // this attempt already got its extra copy
	dead        bool // declared unreachable by the reaper: no more copies of it
	sents       int  // copies sent out so far
	fails       int
	reqs        []*fastReq // copies in flight
	sent        time.Time  // when the newest copy was sent
	// coverage, all under q.mu: the last line any copy received, the delivered
	// articles one bit each (lazy), the spans of the copies that ended
	lastData time.Time
	seen     []uint64
	finished [][2]uint
}

// bit reports whether the article was already delivered to the sink. Holds q.mu.
func (it *fastItem) bit(n uint) bool {
	if it.seen == nil {
		return false
	}
	i := n - it.first
	return it.seen[i/64]&(1<<(i%64)) != 0
}

// set marks the article as delivered. Holds q.mu.
func (it *fastItem) set(n uint) {
	if it.seen == nil {
		it.seen = make([]uint64, (it.last-it.first+64)/64)
	}
	i := n - it.first
	it.seen[i/64] |= 1 << (i % 64)
}

// covered is the end of the part read without a gap from first, by all copies
// together: the union of the spans of the copies that ended and of the copies
// still reading. A copy that completed its range spans it whole - the articles
// the server does not have are covered then although no line for them exists.
// Holds q.mu.
func (it *fastItem) covered() uint {
	spans := make([][2]uint, 0, len(it.finished)+len(it.reqs))
	spans = append(spans, it.finished...)
	for _, r := range it.reqs {
		for j, x := range r.items {
			if x == it {
				spans = append(spans, [2]uint{r.starts[j], r.readTos[j]})
			}
		}
	}
	sort.Slice(spans, func(i, j int) bool { return spans[i][0] < spans[j][0] })
	end := it.first - 1
	for _, s := range spans {
		if s[0] <= end+1 && s[1] > end {
			end = s[1]
		}
	}
	return end
}

// fastReq is one request in flight on one connection. starts/readTos are indexed
// like items: the position after the already covered articles this copy was sent
// for, and the last line it received (both q.mu).
type fastReq struct {
	items     []*fastItem
	starts    []uint
	readTos   []uint
	conn      *nntpPool.NNTPConn
	cancelled bool // another copy finished first, or the scan stopped
	sentAt    time.Time
	lastData  time.Time // the last line of any of its items (sentAt before the first)
}

// fastQueue hands out ranges to the workers: copies of slow requests first, then
// probes, then failed ranges, then new chunks in order of distance to the center.
// FastScanStats counts what the scan machinery did in one scan, for the scan-end
// log line: how many copies went out, how much of them was speculative or
// repeated work, and how often the outage and reaper machinery engaged.
type FastScanStats struct {
	Requests    int // copies sent in total
	Hedges      int // speculative extra copies of silent or slow ranges
	Retries     int // copies sent again after a failure
	Reaped      int // ranges declared dead while still silent
	Splits      int // chunks read in pieces after repeated failures
	Rescued     int // ranges given up near the post, read once more at the end
	Pauses      int // outage pause rounds engaged
	Probes      int // alive probes sent
	ProbeOK     int // alive probes the server answered
	Subjects    int // articles the subject scan read (phase 1)
	Overviews   int // lines the hit-range overview read received (phase 2)
	XoverChunks int // scan items read as overview lines instead of subject headers
	FusionHits  int // hit overview lines fed to the NZB build during the scan
	ScanMS      int // milliseconds the subject scan ran (phase 1)
	NzbMS       int // milliseconds the hit-range overview read ran (phase 2)
}

type fastQueue struct {
	mu     sync.Mutex
	cond   *sync.Cond
	items  []*fastItem // chunks, sorted by distance to the center
	next   int         // first chunk in items that may still be unsent
	probes []*fastItem
	retry  []*fastItem
	// probeCoarse: the probes of the coarse grid, read by every connection; the finer
	// ones only by keepProbing connections at a time while the others scan
	probeCoarse, keepProbing int
	probesTaken              int
	open                     int  // items not done yet
	coverageOpen             int  // chunks (not probes) whose coverage is not decided yet
	stopped                  bool // complete post found, coverage finished, or fatal error
	draining                 bool // the scan completed on its own: answers in flight read out instead of being cut
	retries                  int
	failed                   int
	failedArticles           uint64
	lost                     []*fastItem // the ranges given up
	// rescue picks those of the lost ranges to read once more when everything else is
	// done (nil: none); called with q.mu held, at most fastRescueRounds times
	rescue     func(lost []*fastItem) []*fastItem
	rescues    int
	inFlight   map[*fastReq]struct{}
	drainCh    chan struct{}   // closed when the scan starts draining
	chunkTimes []time.Duration // how long finished copies read, for the reaper's p90
	// outage detection: while no request at all gets data the server or the
	// line is probably down, so failures do not count against their ranges
	lastOK     time.Time            // the last time any request got data
	good       uint                 // an article the server delivered (0 = none yet)
	checking   bool                 // an alive-probe request for good is out
	aliveAt    time.Time            // when the probe last came: failures soon after are their ranges'
	pauseUntil time.Time            // nothing new is sent before this
	pause      time.Duration        // the current send pause, 0.5 s doubling to 8 s
	aliveProbe func(good uint) bool // re-reads a delivered article (nil: no probing)
	fatal      error                // an error no retry can change, or errServerDown
	// the timing knobs, copied at construction: the workers and the reaper may
	// still run while a scan already returned, and the package-level vars are
	// not safe to read from them
	deadAfter, outage, pauseMin, pauseMax time.Duration
	typical                               time.Duration // the median time of a whole chunk (0 = not known yet)
	lane                                  *ShareLane    // nil: every connection is this scan's
	sample                                int           // the first probes (or chunks of a small window) are its samples
	stats                                 *FastScanStats
}

// errServerDown: no request got any data for fastOutage.
var errServerDown = errors.New("scan: the server answered nothing")

// failKind is why a request failed (nzblnk-turbo's classify).
type failKind int

const (
	failRange  failKind = iota // this range, or our own abort: counted against the range
	failServer                 // the connection or the server: an outage if nothing else gets data
	failFinal                  // no retry can change it: the scan ends
)

// classifyError tells apart failures of a range, of the server, and of the
// whole scan: a protocol code the server answers for a range only (400-409,
// 502+) is its own failure while the rest is up - codes about login and
// unknown commands end the scan, and a connection that broke or stalled is
// the server's or the line's, not the range's.
func classifyError(err error) failKind {
	var ne nntp.Error
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded),
		errors.Is(err, os.ErrDeadlineExceeded):
		return failRange
	case errors.As(err, &ne):
		switch {
		case ne.Code == 480 || ne.Code == 500 || ne.Code == 501: // login needed, command unknown
			return failFinal
		case ne.Code >= 400 && ne.Code < 410, ne.Code >= 502: // service down, temporary
			return failServer
		}
		return failRange
	}
	return failServer // network, broken or stalled connection
}

// fastRescueParts/fastRescueMin: a chunk that keeps failing is split into
// this many pieces (at least fastRescueMin articles each) before its coverage is
// given up. Different request bounds often avoid a broken compressed response or
// a slow backend range.
const (
	fastRescueParts = 4
	fastRescueMin   = 100
	// ranges given up are read again in smaller pieces this often, if the post may be there
	fastRescueRounds = 2
)

// splitFastItem returns the unread rest from..last of it as pieces queued for
// another attempt. The pieces inherit the parent's delivered bits: a copy of the
// parent still in flight must not deliver their articles a second time. Holds q.mu.
func splitFastItem(it *fastItem, from uint) []*fastItem {
	if from > it.last {
		return nil
	}
	span := int(it.last - from + 1)
	size := max(fastRescueMin, (span+fastRescueParts-1)/fastRescueParts)
	var out []*fastItem
	for a := from; a <= it.last; {
		remaining := it.last - a + 1
		n := min(uint(size), remaining)
		out = append(out, restOf(it, a, a+n-1))
		if n == remaining {
			break
		}
		a += n
	}
	return out
}

// restOf is first..last of it as a piece to queue, with the bits of what was delivered.
func restOf(it *fastItem, first, last uint) *fastItem {
	p := &fastItem{first: first, last: last, piece: true, queued: true}
	for m := first; m <= last; m++ {
		if it.bit(m) {
			p.set(m)
		}
	}
	return p
}

func newFastQueue(items, probes []*fastItem, retries int) *fastQueue {
	q := &fastQueue{items: items, probes: probes, retries: retries, inFlight: map[*fastReq]struct{}{}, drainCh: make(chan struct{}), lastOK: time.Now(), stats: &FastScanStats{},
		deadAfter: fastDeadAfter, outage: fastOutage, pauseMin: fastPauseMin, pauseMax: fastPauseMax}
	q.cond = sync.NewCond(&q.mu)
	q.open = len(items) + len(probes)
	q.coverageOpen = len(items)
	for _, it := range items {
		it.queued = true
	}
	for _, it := range probes {
		it.queued = true
	}
	return q
}

// take blocks until up to n ranges can be sent, and returns nil when the scan is over.
func (q *fastQueue) take(n int) []*fastItem {
	q.mu.Lock()
	defer q.mu.Unlock()
	for {
		if q.stopped || q.open == 0 {
			return nil
		}
		q.reap()
		now := time.Now()
		if now.Before(q.pauseUntil) {
			// an outage pause: nothing new is sent - the wait below wakes once
			// a second, and the alive probe broadcasts when it clears it
			t := time.AfterFunc(time.Second, func() {
				q.mu.Lock()
				q.cond.Broadcast()
				q.mu.Unlock()
			})
			q.cond.Wait()
			t.Stop()
			continue
		}
		if q.lane != nil && !q.lane.acquire(q.hasPending(), q.samplesLeft()) {
			// another group's turn (a short sleep: its end does not wake this queue)
			q.mu.Unlock()
			time.Sleep(shareGate)
			q.mu.Lock()
			continue
		}
		var batch []*fastItem
		pick := func(it *fastItem) {
			it.queued = false
			it.sent = now
			it.sents++
			q.stats.Requests++
			batch = append(batch, it)
		}
		// a copy of the oldest silent request: one that received nothing for
		// fastHedge (a copy reading along fine is not doubled, however slow it is).
		// With nothing new left to send the tail waits on its slowest chunk anyway,
		// so a silent chunk is doubled after only fastIdleHedge then.
		hedge := fastHedge
		idle := !q.hasPending()
		if idle {
			hedge = min(hedge, fastIdleHedge)
		}
		// A slow server is not a silent one: while its usual answer takes seconds, a
		// copy after a fixed time only doubles its work, and cutting the losing copy
		// costs a connection the server goes on counting for a while.
		usual := 2 * q.typical
		if idle {
			usual = q.typical * 3 / 2
		}
		hedge = max(hedge, min(usual, fastHedgeMax))
		// a chunk still getting lines, but slowly, is taken over at the scan
		// tail as well: once it has run twice the typical chunk time
		// (nzblnk-turbo's slow copies). Until the median is known the
		// regular hedge time bounds it.
		slowAfter := fastHedge
		if q.typical > 0 {
			slowAfter = max(fastIdleHedge, 2*q.typical)
		}
		var slow *fastItem
		for r := range q.inFlight {
			for _, it := range r.items {
				if it.done || it.dead || it.hedged || len(it.reqs) >= fastCopies {
					continue
				}
				quiet := now.Sub(it.sent)
				if it.lastData.After(it.sent) {
					quiet = now.Sub(it.lastData)
				}
				// the answers of one connection come one after another: a chunk behind
				// one that is being read waits, it is not silent
				quiet = min(quiet, now.Sub(r.lastData))
				slowTalker := idle && now.Sub(it.sent) > slowAfter*time.Duration(len(it.reqs))
				if (quiet > hedge || slowTalker) && (slow == nil || it.sent.Before(slow.sent)) {
					slow = it
				}
			}
		}
		if slow != nil {
			// one extra copy per attempt: a copy that fails while the other still runs must
			// not start the next one, or a range the server never answers is never given up
			slow.hedged = true
			q.stats.Hedges++
			pick(slow)
		}
		for len(batch) < n {
			it := q.pop()
			if it == nil {
				break
			}
			if it.sents > 0 {
				q.stats.Retries++
			}
			pick(it)
		}
		if len(batch) > 0 {
			return batch
		}
		if q.lane != nil {
			q.lane.release()
		}
		// nothing to send now: wait for a request to finish, or for one to become slow
		t := time.AfterFunc(time.Second, func() {
			q.mu.Lock()
			q.cond.Broadcast()
			q.mu.Unlock()
		})
		q.cond.Wait()
		t.Stop()
	}
}

// samplesLeft counts the samples not sent yet (holds q.mu).
func (q *fastQueue) samplesLeft() int {
	if q.sample == 0 {
		return 0
	}
	if q.probesTaken > 0 || len(q.probes) > 0 {
		return max(0, min(q.sample-q.probesTaken, len(q.probes)))
	}
	return max(0, min(q.sample, len(q.items))-q.next)
}

func (q *fastQueue) pop() *fastItem {
	if len(q.probes) > 0 && len(q.items) > 0 && q.next >= len(q.items) && len(q.retry) == 0 {
		q.dropProbesLocked() // every chunk is out: the probes can find nothing new
	}
	for len(q.probes) > 0 {
		if q.keepProbing > 0 && q.probesTaken >= q.probeCoarse && q.probesInFlight() >= q.keepProbing {
			break // the finer grids: a few connections only, the others scan
		}
		it := q.probes[0]
		q.probes = q.probes[1:]
		q.probesTaken++
		if it.queued && !it.done {
			return it
		}
	}
	for len(q.retry) > 0 {
		it := q.retry[0]
		q.retry = q.retry[1:]
		if it.queued && !it.done {
			return it
		}
	}
	for ; q.next < len(q.items); q.next++ {
		if it := q.items[q.next]; it.queued && !it.done {
			q.next++
			return it
		}
	}
	return nil
}

// dropProbesLocked drops the probes not sent yet (holds q.mu).
func (q *fastQueue) dropProbesLocked() {
	for _, it := range q.probes {
		if it.queued && !it.done {
			it.done = true
			q.open--
		}
	}
	q.probes = nil
}

// probesInFlight: requests out for probes (holds q.mu).
func (q *fastQueue) probesInFlight() int {
	n := 0
	for r := range q.inFlight {
		for _, it := range r.items {
			if it.probe {
				n++
				break
			}
		}
	}
	return n
}

// hasPending reports whether pop would hand out an item: anything queued that
// is not done yet. Holds q.mu.
func (q *fastQueue) hasPending() bool {
	for _, its := range [][]*fastItem{q.probes, q.retry} {
		for _, it := range its {
			if it.queued && !it.done {
				return true
			}
		}
	}
	for _, it := range q.items[q.next:] {
		if it.queued && !it.done {
			return true
		}
	}
	return false
}

func (q *fastQueue) start(r *fastReq) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.inFlight[r] = struct{}{}
	r.sentAt = time.Now()
	r.lastData = r.sentAt
	r.starts = make([]uint, len(r.items))
	r.readTos = make([]uint, len(r.items))
	for j, it := range r.items {
		// after the articles the copies before this one already covered: the copy
		// reads every article of the range once even when it is a hedge or a retry.
		// Measured here, not when the range was picked: coverage may have grown
		// while the connection was acquired. A range already covered whole reads
		// only its last article again (clamped), it ends at once.
		start := it.covered() + 1
		if start > it.last {
			start = it.last
		}
		r.starts[j] = start
		r.readTos[j] = start - 1
		it.reqs = append(it.reqs, r)
	}
	if q.stopped {
		q.cancel(r)
	}
}

// coverageFinished stops the queue when every real scan chunk has either
// completed or been given up. Probes are only acceleration samples and must not
// keep a scan alive after their coverage has already been read as chunks.
func (q *fastQueue) coverageFinished() {
	if q.coverageOpen != 0 || q.stopped {
		return
	}
	if q.rescue != nil && len(q.lost) > 0 && q.rescues < fastRescueRounds {
		q.rescues++
		again := q.rescue(q.lost)
		for _, it := range again {
			q.failed--
			q.failedArticles -= uint64(it.last - it.first + 1)
			for _, piece := range splitFastItem(it, it.first) {
				q.open++
				q.coverageOpen++
				q.retry = append(q.retry, piece)
			}
		}
		q.lost = slices.DeleteFunc(q.lost, func(it *fastItem) bool { return slices.Contains(again, it) })
		if len(again) > 0 {
			q.stats.Rescued += len(again)
			return
		}
	}
	q.softStopLocked()
}

// softStopLocked ends the scan because it completed on its own (caller holds
// q.mu): nothing new is handed out, but the answers in flight are read out
// instead of cut. A connection cut in the middle of an answer counts on the
// server for a moment and its pool slot is then held for the abort grace -
// with every connection in flight at scan end, the next phase waits out that
// grace. Reading the answers out returns the connections clean. fastDrain
// bounds the wait: an answer not read out by then is cut after all.
func (q *fastQueue) softStopLocked() {
	if q.stopped {
		return
	}
	q.stopped = true
	q.draining = true
	close(q.drainCh)
	for r := range q.inFlight {
		if r.conn != nil && r.conn.Conn != nil {
			r.conn.SetReadDeadline(time.Now().Add(fastDrain))
		}
	}
	q.cond.Broadcast()
}

// uncountedMargin, uncountedShare: around the hits of a post without a file count,
// a quarter of their span on each side (at least uncountedMargin articles) must be read
// before the post counts as complete (nzblnk-turbo's rule).
const (
	uncountedMargin uint = 5000
	uncountedShare  uint = 4
)

// uncountedCheck: how often the scan checks for a complete post without a file count
var uncountedCheck = 250 * time.Millisecond

// covered reports whether every chunk within the margin around lo..hi (inside
// first..last) is done.
func (q *fastQueue) covered(lo, hi, first, last uint) bool {
	if lo == 0 || hi < lo {
		return false
	}
	m := max((hi-lo+1)/uncountedShare, uncountedMargin)
	a, b := lo-min(m, lo-first), min(hi+m, last)
	q.mu.Lock()
	defer q.mu.Unlock()
	for _, it := range q.items {
		if !it.done && it.last >= a && it.first <= b {
			return false
		}
	}
	return true
}

// softStop is softStopLocked for callers without q.mu.
func (q *fastQueue) softStop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.softStopLocked()
}

// cancel interrupts a request in flight (caller holds q.mu); its worker discards the
// connection.
func (q *fastQueue) cancel(r *fastReq) {
	if !r.cancelled {
		r.cancelled = true
		if r.conn != nil && r.conn.Conn != nil {
			r.conn.SetDeadline(time.Now())
			// The worker may not have installed its own read deadline yet and would
			// otherwise overwrite the interrupting deadline. Closing is safe because
			// cancelled requests never return their connection to the reusable pool.
			go r.conn.Conn.Quit()
		}
	}
}

// cancelSoft stops a losing copy counting: its lines are dropped as before,
// but instead of the connection being cut in the middle of the answer the
// worker reads the rest of it out, bounded by fastDrain. A cut mid-answer
// leaves the request counting on the server for seconds after (nzblnk-turbo
// measured Eweka: median ~1 s, up to ~5 s) and feeds the 502 bursts; a
// stream read out returns the connection clean - finish() may then reuse it
// although the copy was cancelled. Used only where a live stream is expected
// (another copy won the range); black-hole and shutdown paths keep the cut.
func (q *fastQueue) cancelSoft(r *fastReq) {
	if !r.cancelled {
		r.cancelled = true
		if r.conn != nil && r.conn.Conn != nil {
			r.conn.SetReadDeadline(time.Now().Add(fastDrain))
		}
	}
}

// finish records the end of a request: ok[i] tells whether its i-th range was read
// completely. It returns whether the connection may be reused.
// reap declares chunks dead whose newest copy received nothing for deadAfter
// (a lone copy: twice that): the server does not answer that range. Their
// copies are cancelled and count as failed, so the unread rest is retried in
// pieces like a range that kept failing - a black-hole range costs seconds
// instead of every copy's stall timeout. Holds q.mu.
func (q *fastQueue) reap() {
	now := time.Now()
	// at least 3 times the p90 of the read times seen so far, so a slow but
	// healthy server does not get its chunks reaped
	deadAfter := q.deadAfter
	if p90 := q.chunkP90(); 3*p90 > deadAfter {
		deadAfter = 3 * p90
	}
	// the requests in flight are the authoritative list of what can be reaped
	// at all: pieces queued again are not in any item slice any more
	seen := map[*fastItem]bool{}
	for r := range q.inFlight {
		for _, it := range r.items {
			if seen[it] || it.done || it.dead || it.probe || len(it.reqs) == 0 {
				continue
			}
			seen[it] = true
			last := it.sent
			if it.lastData.After(last) {
				last = it.lastData
			}
			quiet := now.Sub(last)
			if it.sents >= 2 && quiet > deadAfter || quiet > 2*deadAfter {
				it.dead = true
				q.stats.Reaped++
				for _, other := range it.reqs {
					q.cancel(other)
				}
			}
		}
	}
}

// chunkP90 is the 90th percentile of the read times finished copies needed so
// far. Holds q.mu.
func (q *fastQueue) chunkP90() time.Duration {
	if len(q.chunkTimes) == 0 {
		return 0
	}
	ts := make([]time.Duration, len(q.chunkTimes))
	copy(ts, q.chunkTimes)
	sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
	return ts[len(ts)*9/10]
}

// reaper runs reap until done closes: a scan whose workers all sit in dead
// requests still gets its chunks declared dead.
func (q *fastQueue) reaper(done <-chan struct{}) {
	tick := time.NewTicker(min(q.deadAfter/4, time.Second))
	defer tick.Stop()
	for {
		select {
		case <-done:
			return
		case <-tick.C:
			q.mu.Lock()
			q.reap()
			q.mu.Unlock()
		}
	}
}

// isOutage tells whether a request sent at sent failed because the server or
// the line is down rather than its range: no request got data since it was
// sent, and the server did not deliver an article it delivered before in the
// last 2 s either (asked in the background; until it answers, failures do not
// count). Then nothing new is sent for a pause (0.5 s, doubling to 8 s), and
// after fastOutage without data the scan ends. Holds q.mu (nzblnk-turbo's
// outage rule).
func (q *fastQueue) isOutage(err error, sent time.Time) bool {
	if classifyError(err) != failServer || q.lastOK.After(sent) || time.Since(q.aliveAt) < 2*time.Second {
		return false
	}
	if q.good > 0 && !q.checking && q.aliveProbe != nil {
		q.checking = true
		q.stats.Probes++
		good, probe := q.good, q.aliveProbe
		go func() {
			alive := probe(good)
			q.mu.Lock()
			q.checking = false
			if alive {
				// the server answers: the next failures count, and there is no
				// need to wait any longer
				q.stats.ProbeOK++
				q.aliveAt = time.Now()
				q.pauseUntil = time.Time{}
			}
			q.cond.Broadcast()
			q.mu.Unlock()
		}()
	}
	now := time.Now()
	if !now.Before(q.pauseUntil) { // once per round, not for each request of it
		q.pause = min(max(2*q.pause, q.pauseMin), q.pauseMax)
		q.pauseUntil = now.Add(q.pause)
		q.stats.Pauses++
	}
	if q.outage > 0 && now.Sub(q.lastOK) > q.outage && now.Sub(q.aliveAt) > q.outage && q.fatal == nil {
		q.fatal = fmt.Errorf("%w for %s (%v)", errServerDown, q.outage, err)
		q.stopped = true
		for r := range q.inFlight {
			q.cancel(r)
		}
	}
	return true
}

func (q *fastQueue) finish(r *fastReq, ok []bool, err error, log func(string)) (reuse bool) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.cond.Broadcast()
	delete(q.inFlight, r)
	for i, it := range r.items {
		for j, x := range it.reqs {
			if x == r {
				it.reqs = append(it.reqs[:j], it.reqs[j+1:]...)
				break
			}
		}
		if it.done {
			continue
		}
		// the span this copy certainly read: its whole range when it ended complete
		// (the articles the server does not have are covered then although no line
		// for them exists), up to the last line it delivered otherwise. A cancelled
		// copy (reaped) can still end complete from an answer buffered already, but
		// the lines after the cancel were dropped unchecked: only what it delivered
		// counts.
		complete := ok[i] && !r.cancelled
		end := r.readTos[i]
		if complete {
			end = it.last
			if !it.probe {
				q.chunkTimes = append(q.chunkTimes, time.Since(r.sentAt))
				if len(q.chunkTimes) > 128 {
					q.chunkTimes = q.chunkTimes[1:]
				}
				if n := len(q.chunkTimes); n >= 4 && n&(n-1) == 0 {
					// at 4, 8, 16, … chunks: the median so far, for the
					// slow-copy takeover at the scan tail
					ts := append([]time.Duration(nil), q.chunkTimes...)
					sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
					q.typical = ts[n/2]
				}
			}
		}
		if it.lastData.After(q.lastOK) { // any copy's data is the server's heartbeat
			q.lastOK, q.pause = it.lastData, 0
		}
		if r.readTos[i] >= r.starts[i] {
			q.good = r.readTos[i] // an article the server certainly has, for the alive probe
		}
		it.finished = append(it.finished, [2]uint{r.starts[i], end})
		if it.covered() >= it.last {
			// coverage complete: the first copy to close the range wins - even one
			// that failed, when the copies before it had already read the rest
			it.done = true
			q.open--
			if !it.probe {
				q.coverageOpen--
			}
			if !q.draining { // while draining the other copies read out on purpose
				for _, other := range it.reqs { // the slower copies are not needed any more
					if !other.movedOn(it) { // unless they already read it whole and read on
						q.cancelSoft(other)
					}
				}
			}
			continue
		}
		// a range declared dead goes to the pieces at once instead of
		// through more copies of the same range (nzblnk-turbo's rule)
		if !complete && it.dead {
			it.fails = max(it.fails, q.retries+1)
		}
		// only a copy that read nothing counts against the range: one that
		// delivered a part left a smaller rest, not a failure of the whole
		if !ok[i] && !r.cancelled && r.readTos[i] < r.starts[i] {
			switch {
			case classifyError(err) == failFinal:
				if q.fatal == nil {
					q.fatal = err
				}
				q.stopped = true
				for other := range q.inFlight {
					q.cancel(other)
				}
			case !it.dead && q.isOutage(err, r.sentAt):
				// the server or the line, not the range: it keeps its retries
			default:
				it.fails++
			}
		}
		if len(it.reqs) > 0 || it.queued {
			continue // another copy is still running, or it is already queued again
		}
		if it.fails > q.retries {
			cov := it.covered()
			// A range the server keeps failing is first read again in pieces:
			// different bounds produce a different compressed stream and often a
			// different backend request. Only a piece that fails as well is given up.
			if !it.probe && !it.piece && it.last-cov > fastRescueMin {
				q.stats.Splits++
				pieces := splitFastItem(it, cov+1)
				it.done = true
				q.open--
				q.coverageOpen--
				for _, piece := range pieces {
					q.open++
					q.coverageOpen++
					q.retry = append(q.retry, piece)
				}
				log(fmt.Sprintf("Fast scan: splitting the unread rest %d-%d of articles %d-%d into %d pieces after %d failures: %v", cov+1, it.last, it.first, it.last, len(pieces), it.fails, err))
				continue
			}
			// give the range up and go on: one range the server keeps failing must not cost
			// the whole search. Only the articles no copy delivered count as dropped
			// coverage. Probes are only an acceleration hint: their articles are still
			// covered by the regular chunks, so they do not count as dropped coverage.
			it.done = true
			q.open--
			if !it.probe {
				q.lost = append(q.lost, restOf(it, cov+1, it.last))
				q.failed++
				q.failedArticles += uint64(it.last - cov)
				q.coverageOpen--
			}
			log(fmt.Sprintf("Fast scan: giving up the unread rest %d-%d of articles %d-%d after %d failures: %v", cov+1, it.last, it.first, it.last, it.fails, err))
			continue
		}
		it.queued = true
		it.hedged = false
		q.retry = append(q.retry, it)
	}
	q.coverageFinished()
	// the connection may be reused when the answers were consumed clean: a
	// cancelled copy that still read its stream out (cancelSoft) is reusable
	// although cancelled, a hard-cut one errors anyway
	return err == nil
}

// movedOn: this copy read the completed chunk to its end itself and is reading other
// chunks of its pipeline that are not done: it is healthy, and cutting it would only
// drop their rest. A copy still in the middle of the completed chunk (slow, maybe stuck,
// with the chunks behind it waiting) is cut as before; what it delivered of the others
// counts, the rest is read again. Holds q.mu.
func (r *fastReq) movedOn(done *fastItem) bool {
	open := false
	for j, it := range r.items {
		if it == done && r.readTos[j] < it.last {
			return false
		}
		if it != done && !it.done {
			open = true
		}
	}
	return open
}

// stop ends the scan: nothing new is handed out and all requests in flight are cancelled.
func (q *fastQueue) stop() {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.stopped = true
	for r := range q.inFlight {
		q.cancel(r)
	}
	q.cond.Broadcast()
}

// recenter orders the chunks not sent yet by their distance to c and drops the remaining
// probes (a probe hit: the post is there).
func (q *fastQueue) recenter(c uint) {
	q.mu.Lock()
	defer q.mu.Unlock()
	q.dropProbesLocked()
	rest := q.items[q.next:]
	sort.SliceStable(rest, func(i, j int) bool { return absDiff(chunkMid(rest[i]), c) < absDiff(chunkMid(rest[j]), c) })
}

// work runs requests until the queue is done. read sends one request for the ranges and
// reports which of them were read completely.
func (ds *DirectSearch) fastWorkers(ctx context.Context, q *fastQueue, depth int, asyncDrain bool, read func(conn *nntpPool.NNTPConn, r *fastReq, ok []bool) error) {
	reapDone := make(chan struct{})
	go q.reaper(reapDone)
	defer close(reapDone)
	var wg sync.WaitGroup
	for range int(ds.config.Connections) {
		wg.Go(func() {
			connFailures := 0
			for {
				items := q.take(depth)
				if items == nil {
					return
				}
				release := func() {
					if q.lane != nil {
						q.lane.release()
					}
				}
				conn, err := ds.scanConn(ctx)
				ok := make([]bool, len(items))
				if err != nil {
					release()
					if ctx.Err() != nil {
						q.stop()
						return
					}
					connFailures++
					if connFailures > q.retries {
						ds.reportMessageScannerError(fmt.Errorf("acquiring a scanning connection failed %d times: %w", connFailures, err))
						q.stop()
						return
					}
					q.requeue(items)
					select {
					case <-time.After(time.Second):
					case <-ctx.Done():
						q.stop()
						return
					}
					continue
				}
				connFailures = 0
				r := &fastReq{items: items, conn: conn}
				q.start(r)
				// under q.mu so a cancelSoft in between is not overwritten:
				// a copy already lost before its first line keeps the drain
				// deadline instead of the full stall timeout
				q.mu.Lock()
				if !r.cancelled {
					conn.SetReadDeadline(time.Now().Add(fastStall))
				}
				q.mu.Unlock()
				stop := closeOnCancel(ctx, conn)
				err = read(conn, r, ok)
				stop()
				if ctx.Err() != nil {
					q.stop()
				}
				if q.finish(r, ok, err, ds.log) {
					conn.SetDeadline(time.Time{})
				} else {
					q.mu.Lock()
					cut := r.cancelled || ctx.Err() != nil
					q.mu.Unlock()
					conn.SetDeadline(time.Now())
					if cut {
						conn.Close()
					} else {
						conn.CloseAfter(err)
					}
				}
				ds.pool.Put(conn)
				release()
			}
		})
	}
	if !asyncDrain {
		wg.Wait()
		return
	}
	// Once the scan drains, nothing but reading out the answers in flight is
	// left: return now and let the workers finish in the background. Their
	// connections trickle back into the pool while the next phase already runs,
	// instead of the phase waiting first for the drains and then starting.
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-q.drainCh:
	}
}

// requeue puts ranges back that could not be sent because no connection was
// available. This is not a failed attempt at reading the range: connection or
// GROUP errors must not consume the per-range retries and drop coverage.
func (q *fastQueue) requeue(items []*fastItem) {
	q.mu.Lock()
	defer q.mu.Unlock()
	defer q.cond.Broadcast()
	for _, it := range items {
		if it.done || it.queued || len(it.reqs) > 0 {
			continue
		}
		it.queued = true
		it.hedged = false
		q.retry = append(q.retry, it)
	}
}

// probeAlive re-reads an article the server delivered before on a connection of
// its own: it answering proves the server is up and the failures around are
// their ranges' own - no answer feeds the outage clock.
func (ds *DirectSearch) probeAlive(ctx context.Context, good uint, stall time.Duration) bool {
	pctx, cancel := context.WithTimeout(ctx, stall)
	defer cancel()
	conn, err := ds.scanConn(pctx)
	if err != nil {
		return false
	}
	conn.SetDeadline(time.Now().Add(stall))
	results, err := conn.HeaderLinesPipelinedDetailed("Subject", [][2]int{{int(good), int(good)}}, func(i, n int, v []byte) error {
		return nil
	})
	var ne nntp.Error
	// any answered command proves the server up, even one that refused
	answered := err == nil && len(results) == 1 && (results[0] == nil || errors.As(results[0], &ne))
	if !answered {
		conn.SetDeadline(time.Now())
		conn.Close()
	}
	ds.pool.Put(conn)
	return answered
}

// scanConn gets a connection in the current group; GROUP is sent only if the connection
// is in another group.
func (ds *DirectSearch) scanConn(ctx context.Context) (*nntpPool.NNTPConn, error) {
	conn, err := ds.pool.Get(ctx)
	if err != nil {
		return nil, err
	}
	if conn.CurrentGroup() == ds.group {
		return conn, nil
	}
	conn.SetDeadline(time.Now().Add(time.Duration(ds.config.OverviewTimeout) * time.Second))
	stop := closeOnCancel(ctx, conn)
	_, _, _, err = conn.Group(ds.group)
	stop()
	if err != nil {
		conn.SetDeadline(time.Now())
		conn.Close()
		ds.pool.Put(conn)
		return nil, err
	}
	conn.SetDeadline(time.Time{})
	return conn, nil
}

// FastMessageScanner searches articles firstMessage..lastMessage of the current group for
// subjects containing header (compared after NormalizeHeader) and returns the matching
// posts as NZBs, like MessageScanner. iterationFunc is called for every subject read.
func (ds *DirectSearch) FastMessageScanner(header string, firstMessage, lastMessage uint, opts FastScanOptions, iterationFunc func()) ([]*nzbparser.Nzb, error) {
	if ds.group == "" {
		return nil, ErrNoGroupSelected
	}
	if firstMessage == 0 || lastMessage == 0 || firstMessage > lastMessage {
		return nil, ErrInvalidMessageRange
	}
	if !ds.messageScannerRunning.CompareAndSwap(false, true) {
		return nil, ErrMessageScannerAlreadyRunning
	}
	defer ds.messageScannerRunning.Store(false)
	if iterationFunc == nil {
		iterationFunc = func() {}
	}
	ctx, cancel := context.WithCancel(ds.ctx)
	defer cancel()
	ms := &messageScanner{
		header:              header,
		ctx:                 ctx,
		ctxCancel:           cancel,
		firstMessage:        firstMessage,
		lastMessage:         lastMessage,
		linesScannerChannel: make(chan string, 10000),
		results:             make(map[string]map[string]nzbparser.NzbFile),
		preselected:         true,
	}
	ms.iterationNotifier = newCallbackNotifier(ctx, iterationFunc)
	defer ms.iterationNotifier.Stop()
	ds.messageScanner = ms

	// the line scanners run for the whole scan: with xover fusion the hit
	// lines arrive during the subject scan already, not only in phase 2
	for range 5 {
		ms.linesScannerWG.Go(ds.lineScanner)
	}
	stopScanners := sync.OnceFunc(func() {
		close(ms.linesScannerChannel)
		ms.linesScannerWG.Wait()
	})
	defer stopScanners()

	t0 := time.Now()
	hits, delivered, stats, err := ds.fastSubjects(ctx, header, firstMessage, lastMessage, opts)
	if err != nil {
		return nil, err
	}
	stats.Subjects = int(ms.messagesRead.Load())
	stats.ScanMS = int(time.Since(t0).Round(time.Millisecond).Milliseconds())
	ds.log(fmt.Sprintf("Fast scan: %d subjects read, %d hits, %s", ms.messagesRead.Load(), len(hits), time.Since(t0).Round(time.Millisecond)))
	if len(hits) == 0 {
		stopScanners()
		ms.fastStats.Store(stats)
		return nil, nil
	}
	t1 := time.Now()
	stats2, err := ds.fastOverviews(ctx, hits, delivered, opts.Lane)
	if err != nil {
		return nil, err
	}
	stats.Requests += stats2.Requests
	stats.Hedges += stats2.Hedges
	stats.Retries += stats2.Retries
	stats.Reaped += stats2.Reaped
	stats.Splits += stats2.Splits
	stats.Pauses += stats2.Pauses
	stats.Probes += stats2.Probes
	stats.ProbeOK += stats2.ProbeOK
	stats.Overviews += stats2.Overviews
	stats.NzbMS = int(time.Since(t1).Round(time.Millisecond).Milliseconds())
	stopScanners()
	ms.fastStats.Store(stats)
	return ms.nzbs(), nil
}

// phase 1: subjects
func (ds *DirectSearch) fastSubjects(ctx context.Context, header string, first, last uint, opts FastScanOptions) (map[uint]struct{}, map[uint]struct{}, FastScanStats, error) {
	var stats FastScanStats
	center := opts.Center
	if center < first || center > last {
		center = last
	}
	chunkSize := fastChunk
	if opts.StopWhenComplete {
		chunkSize = fastSearchChunk
	}
	var chunks []*fastItem
	for a := first; a <= last; a += chunkSize {
		chunks = append(chunks, &fastItem{first: a, last: min(a+chunkSize-1, last)})
		if a+chunkSize < a { // overflow
			break
		}
	}
	skip := func(it *fastItem) bool { return it.first >= opts.Skip[0] && it.last <= opts.Skip[1] }
	if opts.Skip[1] >= opts.Skip[0] && opts.Skip[1] > 0 {
		// only whole chunks inside it: the few articles at its edges are read again
		chunks = slices.DeleteFunc(chunks, skip)
	}
	dist := func(a uint) uint { return absDiff(a, center) }
	if opts.Also >= first && opts.Also <= last && opts.Also != center {
		dist = func(a uint) uint { return min(absDiff(a, center), absDiff(a, opts.Also)) }
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		return dist(chunkMid(chunks[i])) < dist(chunkMid(chunks[j]))
	})
	var probes []*fastItem
	coarse := 0
	if opts.ProbeSpacing > 0 && last-first+1 >= probeMinRange {
		probes, coarse = probeGrid(center, first, last, opts.ProbeSpacing, probeCoarseMax)
		if opts.Skip[1] > 0 {
			near := slices.DeleteFunc(slices.Clone(probes[:coarse]), skip)
			probes = append(near, slices.DeleteFunc(slices.Clone(probes[coarse:]), skip)...)
			coarse = len(near)
		}
	}
	q := newFastQueue(chunks, probes, int(ds.config.OverviewRetries))
	q.lane, q.sample = opts.Lane, coarse
	if len(probes) == 0 && len(chunks) <= sampleChunks {
		q.sample = len(chunks) // a small window: read whole instead
	}
	if opts.Stop != nil {
		ended := make(chan struct{})
		defer close(ended)
		go func() {
			select {
			case <-opts.Stop:
				q.softStop()
			case <-ended:
			}
		}()
	}
	if opts.ExactCenter {
		coarse = 0
	}
	// half the connections keep probing until the first hit (any first hit drops the
	// probes left): with a fifth, the finer grids of a long window took 14-28 s to reach a
	// narrow post the scan was far from, with half 10-12 s
	q.probeCoarse, q.keepProbing = coarse, max(4, int(ds.config.Connections)/2)
	stall := fastStall
	q.aliveProbe = func(good uint) bool { return ds.probeAlive(ctx, good, stall) }
	var mu sync.Mutex
	hits := map[uint]struct{}{}
	// hits whose overview lines the scan already fed to the NZB build: the hit
	// range read afterwards skips them
	delivered := map[uint]struct{}{}
	fusionHits := 0 // (under mu, as delivered: overview lines fed during the scan)
	// sends of fed lines still on their way to the line scanner: added under mu
	// while the scan runs, waited for at its end, so none is sent after it
	var feeding sync.WaitGroup
	// article span the hits cover so far - decides which chunks fusion reads
	// as overview lines (0 = no hit yet)
	var hitLo, hitHi uint
	posts := &completeness{posts: map[string]*postFiles{}}
	recentered := false
	q.rescue = func(lost []*fastItem) []*fastItem {
		mu.Lock()
		defer mu.Unlock()
		if hitLo == 0 || posts.complete() {
			return nil
		}
		// the post is here but not whole: around it nothing may stay unread
		m := max((hitHi-hitLo+1)/uncountedShare, xoverNear)
		var near []*fastItem
		for _, it := range lost {
			if it.last+m >= hitLo && it.first <= hitHi+m {
				near = append(near, it)
			}
		}
		if len(near) > 0 {
			ds.log(fmt.Sprintf("Fast scan: reading %d ranges given up near the post again", len(near)))
		}
		return near
	}
	ms := ds.messageScanner
	if opts.StopWhenComplete {
		// a post without a file count cannot be counted complete: it is once its files
		// are complete and the articles around its hits hold no other file of it
		stopCheck := make(chan struct{})
		defer close(stopCheck)
		go func() {
			t := time.NewTicker(uncountedCheck)
			defer t.Stop()
			for {
				select {
				case <-stopCheck:
					return
				case <-q.drainCh:
					return
				case <-t.C:
				}
				mu.Lock()
				lo, hi, done := hitLo, hitHi, posts.uncountedDone()
				mu.Unlock()
				if done && q.covered(lo, hi, first, last) {
					ds.log(fmt.Sprintf("Fast scan: post without file count complete, articles %d - %d and around read", lo, hi))
					q.softStop()
					return
				}
			}
		}()
	}

	ds.fastWorkers(ctx, q, fastDepth, true, func(conn *nntpPool.NNTPConn, r *fastReq, ok []bool) error {
		items := r.items
		matcher := newHeaderMatcher(header)
		lines := 0

		// scanLine does the bookkeeping of one scanned subject line: coverage,
		// dedup, matching and hit recording. Returns true only for a hit the
		// scan has not seen before - for fusion that is the line the NZB build
		// still needs.
		// A hit is recorded before its article counts as read: the other way round
		// a second copy could take the article as done, close the range and end the
		// scan in between, and the hit was dropped as too late.
		var recordHit func(i, n int, v []byte) bool
		scanLine := func(i, n int, v []byte) bool {
			lines++
			matched := matchFastSubject(matcher, v)
			it := items[i]
			nu := uint(n)
			q.mu.Lock()
			if q.draining {
				// the scan is over and this answer is only read out so the
				// connection returns clean: the lines themselves are useless
				q.mu.Unlock()
				return false
			}
			if lines%500 == 0 && !r.cancelled {
				// inside q.mu so it cannot override a drain deadline; a
				// cancelled copy keeps its drain deadline, scan-end draining
				// never reaches this line
				conn.SetReadDeadline(time.Now().Add(fastStall))
			}
			if r.cancelled || it.done || nu < r.starts[i] || nu > it.last {
				// a line of a copy another copy already won, or outside the part
				// this copy was sent for: nothing it could still add
				q.mu.Unlock()
				return false
			}
			it.lastData = time.Now()
			r.lastData = it.lastData
			isNew := false
			if matched && !it.bit(nu) {
				q.mu.Unlock()
				if fastHitHook != nil {
					fastHitHook(nu)
				}
				isNew = recordHit(i, n, v)
				q.mu.Lock()
			}
			if r.readTos[i] < nu {
				r.readTos[i] = nu
			}
			if it.bit(nu) {
				// another copy delivered this article already: it counts once
				q.mu.Unlock()
				return isNew
			}
			it.set(nu)
			q.mu.Unlock()
			ms.messagesRead.Add(1)
			ms.bytesRead.Add(uint64(len(v)))
			ms.iterationNotifier.Enqueue()
			return isNew
		}
		recordHit = func(i, n int, v []byte) bool {
			nu := uint(n)
			hit := posts.parseHit(fastSubjectString(v)) // (not under mu: it is the slow part)
			mu.Lock()
			defer mu.Unlock()
			select {
			case <-q.drainCh:
				// the scan ended while this line was in flight: dropping the hit
				// keeps the returned hit map free of concurrent writes
				return false
			default:
			}
			if _, seen := hits[uint(n)]; seen {
				return false
			}
			hits[uint(n)] = struct{}{}
			posts.addParsed(hit)
			if hitLo == 0 || nu < hitLo {
				hitLo = nu
			}
			if nu > hitHi {
				hitHi = nu
			}
			// The first hit orders the remaining chunks around it, a probe hit
			// and a scan hit alike: with the post found, the chunks near it are
			// the ones most likely to hold the rest of it.
			if !recentered {
				recentered = true
				if opts.Lane != nil {
					opts.Lane.setHit()
				}
				if items[i].probe {
					ds.log(fmt.Sprintf("Fast scan: probe hit at article %d", n))
				} else {
					ds.log(fmt.Sprintf("Fast scan: scan hit at article %d", n))
				}
				go q.recenter(uint(n))
			}
			if opts.StopWhenComplete && posts.complete() {
				go q.softStop()
			}
			return true
		}

		// fusion: chunks close to the hits found so far are read as overview
		// lines instead of subject headers - their hit lines feed the NZB build
		// at once and the hit ranges of those articles need no second read.
		// Overview lines cost more per line, so only chunks where every item is
		// near a hit pay the tax; "all" reads everything as overview lines.
		useXover := false
		switch ds.config.XoverScan {
		case "all":
			useXover = true
		case "near":
			mu.Lock()
			lo, hi := hitLo, hitHi
			mu.Unlock()
			if lo > 0 {
				useXover = true
				for i, it := range items {
					if int64(it.last) < int64(lo)-int64(xoverNear) || int64(r.starts[i]) > int64(hi)+int64(xoverNear) {
						useXover = false
						break
					}
				}
			}
		}

		if useXover {
			q.mu.Lock()
			q.stats.XoverChunks += len(items)
			q.mu.Unlock()
			var firstErr error
			for i, it := range items {
				err := conn.OverviewLines(int(r.starts[i]), int(it.last), func(l []byte) error {
					t := indexTab(l)
					if t <= 0 {
						return nil
					}
					n, err := strconv.ParseUint(string(l[:t]), 10, 64)
					if err != nil {
						return nil
					}
					// the subject is the second field, cut at the next tab
					subj := l[t+1:]
					if j := indexTab(subj); j >= 0 {
						subj = subj[:j]
					}
					if !scanLine(i, int(n), subj) {
						return nil
					}
					// marked delivered and its send counted before the line goes
					// out, under mu and only while the scan has not ended, as
					// scanLine keeps hits: the join at the scan's end then sees
					// every mark and waits for every send, so no mark lands and
					// no line is sent after it (phase 2 reads delivered, and the
					// channel is closed when the search ends)
					mu.Lock()
					select {
					case <-q.drainCh:
						mu.Unlock()
						return nil // the scan ended: phase 2 reads this hit's line
					default:
					}
					delivered[uint(n)] = struct{}{}
					fusionHits++
					feeding.Add(1)
					mu.Unlock()
					defer feeding.Done()
					select {
					case ms.linesScannerChannel <- string(l):
					case <-ctx.Done():
						return ctx.Err()
					}
					return nil
				})
				if err != nil {
					if firstErr == nil {
						firstErr = err
					}
					break
				}
				ok[i] = true
			}
			return firstErr
		}

		ranges := make([][2]int, len(items))
		for i, it := range items {
			ranges[i] = [2]int{int(r.starts[i]), int(it.last)}
		}
		results, callErr := conn.HeaderLinesPipelinedDetailed("Subject", ranges, func(i, n int, v []byte) error {
			scanLine(i, n, v)
			return nil
		})
		if callErr != nil {
			return callErr
		}
		var firstErr error
		for i, err := range results {
			if err == nil {
				ok[i] = true
				continue
			}
			if firstErr == nil {
				firstErr = err
			}
		}
		return firstErr
	})
	if lastErr := ms.lastError.Load(); lastErr != nil {
		return nil, delivered, stats, lastErr.(error)
	}
	if ctx.Err() != nil {
		return nil, delivered, stats, ErrMessageScannerCancelled
	}
	// workers may still be draining in the background: their hit inserts and
	// delivered marks hold mu, so locking it once here is the join that keeps
	// the returned maps safe
	mu.Lock()
	fed := fusionHits
	mu.Unlock()
	feeding.Wait() // (no Add after the join: the scan has ended or every worker is done)
	q.mu.Lock()
	fatal, failed, failedArticles := q.fatal, q.failed, q.failedArticles
	stats = *q.stats
	q.mu.Unlock()
	stats.FusionHits = fed
	if fatal != nil {
		return nil, delivered, stats, fatal
	}
	ms.droppedRanges.Store(int64(failed))
	totalArticles := uint64(last - first + 1)
	if failedArticles*2 > totalArticles {
		return nil, delivered, stats, ErrRetrievingMessageOverview(first, last, fmt.Errorf("%d of %d articles unread after %d ranges failed", failedArticles, totalArticles, failed))
	}
	return hits, delivered, stats, nil
}

// phase 2: the overview lines of the hits, built into NZBs by the line scanner
func (ds *DirectSearch) fastOverviews(ctx context.Context, hits, delivered map[uint]struct{}, lane *ShareLane) (FastScanStats, error) {
	var stats FastScanStats
	nums := make([]uint, 0, len(hits))
	for n := range hits {
		if _, ok := delivered[n]; ok {
			// the scan already fed this hit's overview line to the NZB build
			continue
		}
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	var ranges []*fastItem
	for _, n := range nums { // ranges of at most overviewChunk articles, gaps included
		if len(ranges) > 0 && n-ranges[len(ranges)-1].first < overviewChunk {
			ranges[len(ranges)-1].last = n
			continue
		}
		ranges = append(ranges, &fastItem{first: n, last: n})
	}
	ms := ds.messageScanner
	q := newFastQueue(ranges, nil, int(ds.config.OverviewRetries))
	q.lane = lane
	q.rescue = func(lost []*fastItem) []*fastItem { return slices.Clone(lost) } // all of them hold hits
	stall := fastStall
	q.aliveProbe = func(good uint) bool { return ds.probeAlive(ctx, good, stall) }
	var mu sync.Mutex
	seen := map[uint]struct{}{} // a line that arrives twice (two copies) is used once
	var overviewLines atomic.Int64
	ds.fastWorkers(ctx, q, 1, false, func(conn *nntpPool.NNTPConn, r *fastReq, ok []bool) error {
		lines := 0
		err := conn.OverviewLines(int(r.starts[0]), int(r.items[0].last), func(l []byte) error {
			overviewLines.Add(1)
			if lines++; lines%500 == 0 {
				q.mu.Lock()
				if !q.draining { // do not override a drain deadline
					conn.SetReadDeadline(time.Now().Add(fastStall))
				}
				q.mu.Unlock()
			}
			n, err := strconv.ParseUint(string(l[:max(0, indexTab(l))]), 10, 64)
			if err != nil {
				return nil
			}
			// the server heartbeat, as in phase 1: without it every connection
			// failure looks like an outage although the server answers away
			q.mu.Lock()
			if nu := uint(n); r.readTos[0] < nu {
				r.readTos[0] = nu
			}
			r.items[0].lastData = time.Now()
			r.lastData = r.items[0].lastData
			q.mu.Unlock()
			if _, hit := hits[uint(n)]; !hit {
				return nil
			}
			// hits go to the scanner at once, not in a batch at the copy's end:
			// coverage may then count the line as read - a copy stalling later
			// cannot take the lines it already delivered with it
			mu.Lock()
			_, dup := seen[uint(n)]
			if !dup {
				seen[uint(n)] = struct{}{}
			}
			mu.Unlock()
			if dup {
				return nil
			}
			select {
			case ms.linesScannerChannel <- string(l):
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		})
		if err != nil {
			return err
		}
		ok[0] = true
		return nil
	})
	q.mu.Lock()
	stats = *q.stats
	fatal, failed := q.fatal, q.failed
	q.mu.Unlock()
	stats.Overviews = int(overviewLines.Load())
	if lastErr := ms.lastError.Load(); lastErr != nil {
		return stats, lastErr.(error)
	}
	if ctx.Err() != nil {
		return stats, ErrMessageScannerCancelled
	}
	if fatal != nil {
		return stats, fatal
	}
	if failed > 0 {
		return stats, ErrRetrievingMessageOverview(ranges[0].first, ranges[len(ranges)-1].last, fmt.Errorf("%d of %d ranges failed", failed, len(ranges)))
	}
	return stats, nil
}

// nzbs collects the results of the line scanner, as MessageScanner does.
func (ms *messageScanner) nzbs() []*nzbparser.Nzb {
	var out []*nzbparser.Nzb
	for _, hit := range ms.results {
		nzb := &nzbparser.Nzb{}
		for _, f := range hit {
			nzb.Files = append(nzb.Files, f)
		}
		nzbparser.MakeUnique(nzb)
		nzbparser.ScanNzbFile(nzb)
		sort.Sort(nzb.Files)
		for id := range nzb.Files {
			sort.Sort(nzb.Files[id].Segments)
		}
		out = append(out, nzb)
	}
	return out
}

// fastSubjectString applies the same cleanup as the overview line scanner so
// completeness tracking and cross-group narrowing understand escaped or mangled
// subjects, not just the final NZB parser.
func fastSubjectString(subject []byte) string {
	text := string(subject)
	if bytes.ContainsRune(subject, '&') || !utf8.Valid(subject) {
		text = html.UnescapeString(strings.ToValidUTF8(text, ""))
	}
	return text
}

// matchFastSubject applies the fast normalized match first and retries with
// the same HTML/UTF-8 cleanup as the classic line scanner only when the raw
// subject can contain entities or invalid UTF-8. This keeps the common scan
// allocation-free without making the fast prefilter narrower than the classic one.
func matchFastSubject(matcher *headerMatcher, subject []byte) bool {
	if matcher.match(subject) {
		return true
	}
	if !bytes.ContainsRune(subject, '&') && utf8.Valid(subject) {
		return false
	}
	clean := html.UnescapeString(strings.ToValidUTF8(string(subject), ""))
	return matcher.match([]byte(clean))
}

// completeness tracks the file and segment counters of the hits ("[3/13]", "(12/40)").
type completeness struct {
	subjects subjectCache
	posts    map[string]*postFiles
}

type postFiles struct {
	totalFiles int
	files      map[string]*fileSegs
	done       int // files with all their segments
}

type fileSegs struct {
	total int
	segs  map[int]struct{}
}

func (c *completeness) add(subject string) { c.addDone(subject) }

// addDone adds a hit and reports whether its post is complete now.
func (c *completeness) addDone(subject string) bool { return c.addParsed(c.parseHit(subject)) }

// parseHit reads the counters and names of a hit's subject for addParsed.
func (c *completeness) parseHit(subject string) subjectparser.Subject {
	s, uncounted, err := c.subjects.parse(subject)
	if err != nil {
		return subjectparser.Subject{}
	}
	if uncounted {
		// the parser reads file 1 of 1 then: tracked for uncountedDone, never complete here
		s.File, s.TotalFiles = 0, 0
	}
	return s
}

// addParsed is addDone for a subject read with parseHit.
func (c *completeness) addParsed(s subjectparser.Subject) bool {
	if s.TotalSegments == 0 {
		return false // without segment counters completeness cannot be judged
	}
	if s.TotalFiles > 0 && (s.File < 1 || s.File > s.TotalFiles) || s.Segment < 1 || s.Segment > s.TotalSegments {
		return false // impossible counters must not satisfy completeness
	}
	key := s.Header + "\x00" + strconv.Itoa(s.TotalFiles)
	p := c.posts[key]
	if p == nil {
		p = &postFiles{totalFiles: s.TotalFiles, files: map[string]*fileSegs{}}
		c.posts[key] = p
	}
	fk := s.Filename + "\x00" + strconv.Itoa(s.File)
	f := p.files[fk]
	if f == nil {
		f = &fileSegs{total: s.TotalSegments, segs: map[int]struct{}{}}
		p.files[fk] = f
	}
	if _, ok := f.segs[s.Segment]; !ok {
		f.segs[s.Segment] = struct{}{}
		if len(f.segs) == f.total {
			p.done++
		}
	}
	return p.totalFiles > 0 && p.done >= p.totalFiles && p.done == len(p.files)
}

// reCounter: a counter such as [3/13], (12/40) or "3 of 13"
var reCounter = regexp.MustCompile(`[\[(]\s*\d+\s*(/|of)\s*\d+\s*[\])]|\d+\s+of\s+\d+`)

// noFileCount: the subject has no file counter besides its segment counter.
func noFileCount(subject string) bool {
	return len(reCounter.FindAllStringIndex(subject, 3)) < 2
}

// uncountedDone reports whether a post without a file count has all segments of the
// files found so far.
func (c *completeness) uncountedDone() bool {
	for _, p := range c.posts {
		if p.totalFiles == 0 && len(p.files) > 0 && p.done == len(p.files) {
			return true
		}
	}
	return false
}

// complete reports whether one post has all its files with all their segments.
func (c *completeness) complete() bool {
	for _, p := range c.posts {
		if p.totalFiles == 0 || len(p.files) < p.totalFiles {
			continue
		}
		ok := true
		for _, f := range p.files {
			if len(f.segs) < f.total {
				ok = false
				break
			}
		}
		if ok {
			return true
		}
	}
	return false
}

// probeGrid lays out the probes around center ("battleship" probing): first the coarse
// grid every spacing articles, coarseMax/2 pitches each way, which every connection reads
// before scanning (on a busy group's two-day window a grid over all of it would keep
// every connection probing for many seconds); then, for the few connections that keep
// probing, the rest of the coarse grid out to the window's ends and the grids of half the
// pitch in the gaps of the one before (down to probeMinPitch), by turns. A post far out
// is met by the coarse grid, one narrower than the spacing nearer the center by a finer
// grid, and neither waits for all of the other (nzblnk-turbo's ProbeGrid reads the whole
// coarse grid, then the finer ones). coarse is the number of probes of the first part.
func probeGrid(center, first, last, spacing, coarseMax uint) (probes []*fastItem, coarse int) {
	if spacing == 0 {
		return nil, 0
	}
	// the probes at center±off that lie in the window
	at := func(list []*fastItem, off uint) []*fastItem {
		if off <= last-center {
			list = append(list, &fastItem{first: center + off, last: min(center+off+probeSize-1, last), probe: true})
		}
		if off <= center-first {
			list = append(list, &fastItem{first: center - off, last: min(center-off+probeSize-1, last), probe: true})
		}
		return list
	}
	reach := coarseMax / 2 * spacing
	ends := max(last-center, center-first)
	for off := spacing; off <= reach && off <= ends; off += spacing {
		probes = at(probes, off)
	}
	coarse = len(probes)
	var far, fine []*fastItem
	for off := reach + spacing; off <= ends && len(far) < probeMax; off += spacing {
		far = at(far, off)
	}
	for pitch := spacing / 2; pitch >= probeMinPitch && len(fine) < probeMax; pitch /= 2 {
		for off := pitch; off <= ends && len(fine) < probeMax; off += 2 * pitch {
			fine = at(fine, off)
		}
	}
	for i := 0; (i < len(far) || i < len(fine)) && len(probes) < probeMax; i++ {
		if i < len(far) {
			probes = append(probes, far[i])
		}
		if i < len(fine) && len(probes) < probeMax {
			probes = append(probes, fine[i])
		}
	}
	return probes, coarse
}

func absDiff(a, b uint) uint {
	if a > b {
		return a - b
	}
	return b - a
}

func chunkMid(c *fastItem) uint { return c.first + (c.last-c.first)/2 }

func indexTab(b []byte) int {
	for i, c := range b {
		if c == '\t' {
			return i
		}
	}
	return -1
}
