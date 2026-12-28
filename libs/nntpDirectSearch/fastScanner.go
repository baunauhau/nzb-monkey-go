package nntpDirectSearch

// FastMessageScanner: a much cheaper header search than MessageScanner.
//
// Phase 1 reads only the Subject header (XHDR, ~80 instead of ~270 bytes per article,
// gzip-compressed when the pool enables XFEATURE COMPRESS GZIP). Chunks are scanned
// outward from a center article (the expected posting time), so a post close to the
// given date is found first; the scan stops as soon as the hits form a complete post
// (judged by the [file/files] and (segment/segments) counters of the subjects). Chunks
// that hang on the server are re-requested by an idle connection; the first answer wins.
//
// Phase 2 fetches the full overview (XOVER) only for the matching articles and builds the
// NZB files with the regular line scanner, so results are identical to MessageScanner.
//
// Measured on the test provider, alt.binaries.busy (12 M articles/day), post 1.5 h from the given time:
// MessageScanner 309 s / ~3.3 GB; this approach (prototype) 22 s.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Tensai75/nntp"
	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// FastScanOptions controls FastMessageScanner.
type FastScanOptions struct {
	// Center is the article number to start from (usually the one posted at the given date);
	// chunks are scanned in order of their distance to it. 0 = newest first.
	Center uint
	// StopWhenComplete ends the scan once the hits form a complete post.
	StopWhenComplete bool
	// HedgeAfter: a chunk outstanding longer than this is requested again, before any new
	// chunk (default 4 s).
	HedgeAfter time.Duration
	// ChunkSize: articles per XHDR request for every chunk (default 2500: most of a
	// request's time is the server's and nearly fixed, but a smaller chunk ends a straggler
	// sooner; nzblnk-turbo's simulation of real cases, 2026-12: worst case 22.9 -> 11.9 s).
	ChunkSize uint
	// Two lanes (when ChunkSize is 0 and InnerChunk or OuterChunk is set): chunks within
	// InnerRadius articles of the center have InnerChunk articles, the rest OuterChunk (both
	// default 5000). InnerRadius default: two rounds of all connections on each side.
	// Measured on the test provider (December 2026), both variants were slower than 5000 everywhere:
	// 2500 inside / 10000 outside by 1.2-2x, 5000 / 20000 by 15-50 % in the subject scan.
	// Small requests stall less often (1000-2500 subjects: 0.1-0.6 %, 5000: 4 %), but each
	// costs a server round trip, and hedging catches the stalls anyway; large ones waste
	// more work when the scan stops early. Kept as options for further tests.
	InnerChunk, OuterChunk, InnerRadius uint
	// Depth: XHDR requests pipelined per connection (default 2).
	Depth int
	// Stats, if set, is called once at the end with counters for logging.
	Stats func(FastScanStats)
	// ProbeSpacing enables "battleship" probing (0 = off): some connections read small
	// windows of subjects on a grid around the center while the others scan. Large posts
	// span many articles (e.g. 3,173 segments over ~35k articles), so a probe lands in
	// them long before the scan gets there; the scan is then re-centered on the hit.
	// Good value: ~5 minutes of the group's volume in articles.
	ProbeSpacing uint
	// ProbeConns: connections probing the coarse grid (default: all). After the coarse
	// grid, all but max(4, Connections/5) of them switch to scanning; the rest probe the
	// finer grids. Measured on the test provider: large post 43.5 M articles away hit after ~8 s, small
	// post (not hittable) only ~1 coarse grid (~8 s) later than without probing.
	ProbeConns int
	// ProbeWindow: subjects per probe (default 100).
	ProbeWindow uint
	// OnEvent, if set, is called with short human-readable progress events (probing
	// started, probe hit, coarse grid done).
	OnEvent func(string)
	// OnStatus, if set, is called whenever the scan state changes (probe sent, hits, files
	// complete, phase). It runs under the scanner's lock: keep it short.
	OnStatus func(FastScanStatus)
	// StallTimeout: a chunk whose copies all hang this long after the last copy was sent is
	// aborted (dead) and given up after the retries; a probe is aborted after this time
	// (default 8 s; it grows to 3x the 90th percentile of the chunk times on a slow server).
	// A range the server never answers cost 60 s with 20 s (nzblnk-turbo, 2026-12).
	StallTimeout time.Duration
	// Also (0 = none): a second start, scanned outward at the same pace in time as Center
	// (e.g. a link with a day only: 16:00 and 06:00). Points are dates of articles in the
	// range (from the date lookup) to convert positions to times; without them the
	// distance in articles is used. Probing stays around Center.
	Also   uint
	Points []DatePoint
	// Skip: articles not to read (a range read completely before the window was widened);
	// chunks entirely inside are left out.
	Skip [2]uint
	// SubjectSink, if set, receives every subject the scan reads (from several goroutines;
	// hedged chunks may deliver an article twice). For analysis only.
	SubjectSink func(num uint, subject []byte)
	// ProbeDelay: probing starts only if there is no hit after this time (0 = at once);
	// until then the probe connections scan, so posts near the center lose nothing.
	ProbeDelay time.Duration
	// OutageTimeout: when requests fail while no request gets any data, the server (or the
	// line) is down, not the ranges: such failures are not counted, nothing new is sent for
	// a pause (0.5 s, doubling to 8 s), and the scan ends after this long without any data
	// (default 1 minute).
	OutageTimeout time.Duration
}

// defaultChunk and defaultStall: see ChunkSize and StallTimeout.
const (
	defaultChunk = 2500
	defaultStall = 8 * time.Second
)

// outage pauses: the first wait and the longest one between attempts.
const (
	outagePauseMin = 500 * time.Millisecond
	outagePauseMax = 8 * time.Second
)

// ErrServerSilent: the server delivered nothing for OutageTimeout.
var ErrServerSilent = errors.New("the server answered nothing")

// isFinal: answers that will not change by asking again (login refused, no such group,
// command unknown or refused): the scan ends at once instead of failing every range.
func isFinal(err error) bool {
	var e nntp.Error
	if !errors.As(err, &e) {
		return false
	}
	switch e.Code {
	case 480, 481, 411, 500, 501:
		return true
	}
	return false
}

// FastScanStats summarizes a FastMessageScanner run.
type FastScanStats struct {
	ChunksTotal, ChunksScanned, ChunksHedged int
	// ChunksFailed: chunks given up after OverviewRetries failures; the scan goes on without
	// them (the result may then be incomplete). FailedArticles: articles in those chunks.
	ChunksFailed   int
	FailedArticles uint
	// OutageWaits: failures taken as the server's (nothing delivered anywhere), not counted
	OutageWaits    int
	SubjectsRead   uint64
	Hits           int
	StoppedEarly   bool
	Phase1, Phase2 time.Duration
	Probes         int           // probe requests sent
	ProbeHit       uint          // article of the first probe hit (0 = none)
	ProbeHitAfter  time.Duration // time from scan start to the probe hit
}

// FastScanStatus: the state of a running FastMessageScanner, for progress output.
type FastScanStatus struct {
	Phase      string // "searching", "collecting" (hits found), "complete", "overviews", "done"
	Probes     int    // probe requests sent
	ProbeHit   bool
	Hits       int // matching articles so far
	Files      int // complete files of the most complete post found so far
	TotalFiles int // files of that post according to its subjects (0 = unknown)
}

const fastMaxCopies = 4 // requests for one chunk at the same time (hedging)

// fastIdleHedge: with no new chunk left, a chunk without an answer after this time is
// taken over (in parts) by an idle connection
const fastIdleHedge = time.Second

type fastChunk struct {
	first, last   uint
	started       time.Time
	copies        int
	fails         uint
	connFaults    uint      // errors caused by dead connections (not counted as fails up to a limit)
	hedgedAt      time.Time // when the last extra copy was sent
	stalled       bool      // its copies were aborted for hanging too long: counts as a failure
	stalledCopies int       // how many copies hung
	done          bool
	conns         []*nntpPool.NNTPConn
	lastData      atomic.Int64 // unix nanos of the last line any copy received
}

// isConnFault: the error comes from a connection the server closed or reset, not from the
// requested range; such errors are retried on another connection without counting as a
// failure of the chunk (up to a limit).
func isConnFault(err error) bool {
	return errors.Is(err, net.ErrClosed) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) ||
		errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.EPIPE)
}

// completeness tracks whether the hits already form a complete post.
type completeness struct {
	posts map[string]*postFiles
}

type postFiles struct {
	totalFiles int
	files      map[string]*fileSegs
}

type fileSegs struct {
	total int
	segs  map[int]struct{}
}

func (c *completeness) add(subject string) {
	s, err := subjectparser.Parse(subject)
	if err != nil || s.TotalFiles == 0 || s.TotalSegments == 0 {
		return // without counters completeness cannot be judged
	}
	key := s.Header + "\x00" + itoa(s.TotalFiles)
	p := c.posts[key]
	if p == nil {
		p = &postFiles{totalFiles: s.TotalFiles, files: map[string]*fileSegs{}}
		c.posts[key] = p
	}
	fk := s.Filename + "\x00" + itoa(s.File)
	f := p.files[fk]
	if f == nil {
		f = &fileSegs{total: s.TotalSegments, segs: map[int]struct{}{}}
		p.files[fk] = f
	}
	f.segs[s.Segment] = struct{}{}
}

// progress returns the complete files and the total files of the most complete post.
func (c *completeness) progress() (files, total int) {
	for _, p := range c.posts {
		n := 0
		for _, f := range p.files {
			if len(f.segs) >= f.total {
				n++
			}
		}
		if total == 0 || n*total > files*p.totalFiles || (n*total == files*p.totalFiles && p.totalFiles > total) {
			files, total = n, p.totalFiles
		}
	}
	return files, total
}

func (c *completeness) complete() bool {
	for _, p := range c.posts {
		if len(p.files) < p.totalFiles {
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

// FastMessageScanner searches articles firstMessage..lastMessage of the current group for
// subjects containing header (case-insensitive) and returns the matching posts as NZBs.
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
	if opts.HedgeAfter == 0 {
		opts.HedgeAfter = 4 * time.Second
	}
	if opts.Depth <= 0 {
		opts.Depth = 2
	}
	if opts.ChunkSize > 0 {
		opts.InnerChunk, opts.OuterChunk = opts.ChunkSize, opts.ChunkSize
	}
	if opts.InnerChunk == 0 {
		opts.InnerChunk = defaultChunk
	}
	if opts.OuterChunk == 0 {
		opts.OuterChunk = defaultChunk
	}
	if opts.InnerRadius == 0 {
		opts.InnerRadius = opts.InnerChunk * uint(max(1, int(ds.config.Connections))*opts.Depth)
	}
	if opts.StallTimeout <= 0 {
		opts.StallTimeout = defaultStall
	}
	if opts.OutageTimeout <= 0 {
		opts.OutageTimeout = time.Minute
	}

	ctx, cancel := context.WithCancel(ds.ctx)
	defer cancel()
	ms := &messageScanner{
		header:              header,
		headerLower:         strings.ToLower(header),
		ctx:                 ctx,
		ctxCancel:           cancel,
		firstMessage:        firstMessage,
		lastMessage:         lastMessage,
		linesScannerChannel: make(chan string, 10000),
		results:             make(map[string]map[string]nzbparser.NzbFile),
	}
	ds.messageScanner = ms
	ms.iterationNotifier = newCallbackNotifier(ctx, iterationFunc)
	stats := FastScanStats{}

	// ---- phase 1: subjects only, outward from the center ----
	t0 := time.Now()
	hits, err := ds.fastScanSubjects(ctx, ms, firstMessage, lastMessage, opts, &stats)
	stats.Phase1 = time.Since(t0)
	if err != nil {
		ms.iterationNotifier.Stop()
		return nil, err
	}
	stats.Hits = len(hits)
	if len(hits) == 0 {
		ms.iterationNotifier.Stop()
		if opts.Stats != nil {
			opts.Stats(stats)
		}
		return nil, nil
	}

	// ---- phase 2: full overview lines for the hits only ----
	if opts.OnStatus != nil {
		opts.OnStatus(FastScanStatus{Phase: "overviews", Hits: len(hits), Probes: stats.Probes, ProbeHit: stats.ProbeHit != 0})
	}
	t1 := time.Now()
	for range 5 {
		ms.linesScannerWG.Go(func() { ds.lineScanner() })
	}
	err = ds.fastFetchOverviews(ctx, ms, hits)
	close(ms.linesScannerChannel)
	ms.linesScannerWG.Wait()
	ms.iterationNotifier.Stop()
	stats.Phase2 = time.Since(t1)
	if opts.OnStatus != nil {
		opts.OnStatus(FastScanStatus{Phase: "done", Hits: len(hits), Probes: stats.Probes, ProbeHit: stats.ProbeHit != 0})
	}
	if opts.Stats != nil {
		opts.Stats(stats)
	}
	if err != nil {
		return nil, err
	}
	if e := ms.lastError.Load(); e != nil {
		return nil, e.(error)
	}

	var nzbFiles []*nzbparser.Nzb
	for _, hit := range ms.results {
		nzb := &nzbparser.Nzb{}
		for _, file := range hit {
			nzb.Files = append(nzb.Files, file)
		}
		nzbparser.MakeUnique(nzb)
		nzbparser.ScanNzbFile(nzb)
		sort.Sort(nzb.Files)
		for id := range nzb.Files {
			sort.Sort(nzb.Files[id].Segments)
		}
		nzbFiles = append(nzbFiles, nzb)
	}
	return nzbFiles, nil
}

func (ds *DirectSearch) fastScanSubjects(ctx context.Context, ms *messageScanner, first, last uint, opts FastScanOptions, stats *FastScanStats) (map[uint]struct{}, error) {
	chunks := laneChunks(first, last, opts)
	twoStarts := opts.Center != 0 && opts.Also > 0 && opts.Also != opts.Center
	if s := opts.Skip; s[1] >= s[0] && s[1] > 0 { // read before the window was widened
		kept := chunks[:0]
		for _, c := range chunks {
			if c.first < s[0] || c.last > s[1] {
				kept = append(kept, c)
			}
		}
		chunks = kept
	}
	if opts.Center == 0 {
		sort.Slice(chunks, func(i, j int) bool { return chunks[i].first > chunks[j].first })
	} else if twoStarts {
		// two starts at the same pace in time: by the distance in time to the nearer one
		pos := func(n uint) float64 { return float64(n) }
		if pts := sortedPoints(opts.Points); len(pts) >= 2 {
			pos = func(n uint) float64 { return dateAt(pts, n) }
		}
		pc, pa := pos(opts.Center), pos(opts.Also)
		rank := func(c *fastChunk) float64 {
			m := pos(chunkMid(c))
			return math.Min(math.Abs(m-pc), math.Abs(m-pa))
		}
		sort.SliceStable(chunks, func(i, j int) bool { return rank(chunks[i]) < rank(chunks[j]) })
	} else {
		dist := func(c *fastChunk) uint {
			mid := c.first + (c.last-c.first)/2
			if mid > opts.Center {
				return mid - opts.Center
			}
			return opts.Center - mid
		}
		sort.SliceStable(chunks, func(i, j int) bool { return dist(chunks[i]) < dist(chunks[j]) })
	}
	stats.ChunksTotal = len(chunks)
	byPos := append([]*fastChunk(nil), chunks...) // chunks by position, to find the one holding an article
	sort.Slice(byPos, func(i, j int) bool { return byPos[i].first < byPos[j].first })
	chunkAt := func(p uint) *fastChunk {
		i := sort.Search(len(byPos), func(i int) bool { return byPos[i].last >= p })
		if i < len(byPos) && byPos[i].first <= p {
			return byPos[i]
		}
		return nil
	}

	var (
		mu       sync.Mutex
		next     int
		retry    []*fastChunk
		doneN    int
		stopped  bool
		fatalErr error
		hits     = map[uint]struct{}{}
		seen     = &completeness{posts: map[string]*postFiles{}}
		// outage handling (see OutageTimeout): anyData is the last time any request got data
		anyData     atomic.Int64
		outageSince time.Time
		pause       time.Duration
		pauseUntil  time.Time
		probeRetry  []uint              // probes lost in an outage, sent again
		deadAfter   = opts.StallTimeout // grows with the chunk times of a slow server
		chunkTimes  []time.Duration
		pending     []func(alive bool) // failures waiting for the liveness check
		checking    bool               // a liveness check is running
		doneAt      uint               // first article of a chunk read successfully (for the check)
	)
	recovered := func() { // caller holds mu
		if !outageSince.IsZero() {
			ds.log(fmt.Sprintf("Fast scan: the server answers again after %s", time.Since(outageSince).Round(100*time.Millisecond)))
			outageSince, pause = time.Time{}, 0
		}
	}
	status := func() { // caller holds mu
		if opts.OnStatus == nil {
			return
		}
		st := FastScanStatus{Phase: "searching", Probes: stats.Probes, ProbeHit: stats.ProbeHit != 0, Hits: len(hits)}
		st.Files, st.TotalFiles = seen.progress()
		if len(hits) > 0 {
			st.Phase = "collecting"
			if seen.complete() {
				st.Phase = "complete"
			}
		}
		opts.OnStatus(st)
	}

	stopAll := func() { // caller holds mu
		stopped = true
		for _, c := range chunks {
			if !c.done {
				for _, conn := range c.conns {
					conn.Abort() // unblocks readers stuck on the server; their owners discard the conn
				}
			}
		}
	}

	anyData.Store(time.Now().UnixNano())
	gotData := func() { anyData.Store(time.Now().UnixNano()) }
	// suspect: a request sent at sent failed and no request got data since then. Either the
	// server (or the line) is down, or the range is bad and happens to be the only one in
	// flight. A small known range read on another connection tells which: resolve(true) when
	// it delivers (count the failure as usual), resolve(false) when not (an outage: count
	// nothing, pause before asking again, end after OutageTimeout without data). It returns
	// false when the failure is plainly the request's (caller holds mu; resolve runs under mu).
	suspect := func(sent time.Time, err error, resolve func(alive bool)) bool {
		if anyData.Load() >= sent.UnixNano() || stopped {
			return false
		}
		var answer nntp.Error
		if errors.As(err, &answer) {
			return false // the server answered: it is alive
		}
		pending = append(pending, resolve)
		if checking {
			return true
		}
		checking = true
		known := first
		if doneAt > 0 {
			known = doneAt
		}
		go func() {
			mu.Lock()
			wait := time.Until(pauseUntil)
			mu.Unlock()
			if wait > 0 {
				select {
				case <-ctx.Done():
				case <-time.After(wait):
				}
			}
			alive := false
			if conn, cerr := ds.getConn(ctx); cerr == nil {
				stall := time.AfterFunc(min(opts.StallTimeout, 5*time.Second), conn.Abort)
				cerr = conn.HeaderLines("Subject", int(known), int(min(known+9, last)), func(int, []byte) error { return nil })
				stall.Stop()
				if cerr != nil || conn.Aborted() {
					conn.Close()
				}
				ds.pool.Put(conn)
				alive = cerr == nil
			}
			mu.Lock()
			defer mu.Unlock()
			checking = false
			if alive {
				gotData()
				recovered()
			} else if !stopped {
				now := time.Now()
				if outageSince.IsZero() {
					outageSince, pause = now, outagePauseMin
					ds.log(fmt.Sprintf("Fast scan: the server delivers nothing (%v) - pausing", err))
				} else {
					pause = min(2*pause, outagePauseMax)
				}
				pauseUntil = now.Add(pause)
				stats.OutageWaits += len(pending)
				if silent := now.Sub(time.Unix(0, anyData.Load())); silent > opts.OutageTimeout {
					if fatalErr == nil {
						fatalErr = fmt.Errorf("%w for %s (last error: %v)", ErrServerSilent, silent.Round(time.Second), err)
					}
					stopAll()
				}
			}
			todo := pending
			pending = nil
			for _, r := range todo {
				r(alive)
			}
		}()
		return true
	}
	// pick returns up to opts.Depth chunks to pipeline on one connection (a hedged
	// re-request is always a single chunk); more=false when the scan is over.
	pick := func() ([]*fastChunk, bool) {
		mu.Lock()
		defer mu.Unlock()
		if stopped || doneN == len(chunks) {
			return nil, false
		}
		if time.Now().Before(pauseUntil) {
			return nil, true // the server delivers nothing: wait before asking again
		}
		// a chunk hanging on the server is re-requested before any new chunk: chunks are
		// ordered by distance to the center, so a straggler near it (possibly holding the
		// missing segment of the post) would otherwise let the scan run far outward
		now := time.Now()
		idle := next == len(chunks) && len(retry) == 0 // no new chunk left for this connection
		for _, x := range chunks[:next] {
			if x.done || x.copies == 0 {
				continue
			}
			last := x.started
			if x.hedgedAt.After(last) {
				last = x.hedgedAt
			}
			// a copy that is still receiving lines is slow, not hanging: large chunks on old
			// ranges can take longer than StallTimeout in total
			if d := x.lastData.Load(); d > last.UnixNano() {
				last = time.Unix(0, d)
			}
			// every copy hangs: abort them all (the reads fail, the chunk is retried or, after
			// OverviewRetries, given up); without this a server that never answers two
			// copies would stall the whole scan
			// (only copies actually waiting on a connection count: one still waiting for a
			// free connection from the pool is not hanging on the server)
			if now.Sub(last) > deadAfter && !x.stalled && len(x.conns) == x.copies {
				x.stalled = true
				x.stalledCopies = len(x.conns)
				ds.log(fmt.Sprintf("Fast scan: articles %d-%d hang on %d connections for %s - aborting them", x.first, x.last, x.copies, now.Sub(last).Round(time.Second)))
				for _, conn := range x.conns {
					conn.Abort()
				}
				continue
			}
			// another copy, at growing intervals (HedgeAfter, then 2x, 3x ...); when there is
			// nothing new to hand out, an idle connection takes it over much sooner: at the end
			// of a scan many connections would otherwise wait for one straggler
			hedge := opts.HedgeAfter
			if idle {
				hedge = min(hedge, fastIdleHedge)
			}
			if x.copies < fastMaxCopies && !x.stalled && now.Sub(last) > hedge*time.Duration(x.copies) {
				x.copies++
				x.hedgedAt = now
				stats.ChunksHedged++
				return []*fastChunk{x}, true
			}
		}
		var batch []*fastChunk
		if len(retry) > 0 && retry[0].fails > 0 {
			// a chunk that failed is retried alone: in a pipelined batch, the failure of one
			// request fails all of them, and a range the server cannot deliver would keep
			// taking its neighbours down with it
			c := retry[0]
			retry = retry[1:]
			if c.copies == 0 {
				c.started = time.Now()
			}
			c.copies++
			return []*fastChunk{c}, true
		}
		for len(batch) < opts.Depth && len(retry) > 0 && retry[0].fails == 0 {
			batch = append(batch, retry[0])
			retry = retry[1:]
		}
		for len(batch) < opts.Depth && next < len(chunks) {
			batch = append(batch, chunks[next])
			next++
		}
		if len(batch) == 0 {
			return nil, true // nothing to do right now, but not finished
		}
		for _, c := range batch {
			if c.copies == 0 {
				c.started = time.Now()
			}
			c.copies++
		}
		return batch, true
	}

	// release gives the batch's chunks back after a failure of a request sent at sent
	// (caller holds mu)
	var count func(batch []*fastChunk, err error)
	release := func(batch []*fastChunk, err error, sent time.Time) {
		if isFinal(err) && !stopped {
			if fatalErr == nil {
				fatalErr = err
			}
			ds.log(fmt.Sprintf("Fast scan: the server refuses the request: %v", err))
			stopAll()
		}
		if suspect(sent, err, func(alive bool) {
			if alive {
				count(batch, err)
				return
			}
			for _, c := range batch { // an outage: count nothing
				c.copies--
				if c.copies == 0 {
					c.stalled = false
					if !c.done && !stopped {
						retry = append(retry, c)
					}
				}
			}
		}) {
			return
		}
		count(batch, err)
	}

	// count is release for a failure of the request itself (caller holds mu)
	count = func(batch []*fastChunk, err error) {
		connFault := isConnFault(err) // a dead connection, not a problem of the chunk
		for _, c := range batch {
			c.copies--
			if c.done || stopped {
				continue
			}
			if c.stalled { // aborted for hanging on every copy: the server cannot deliver this
				// range (seen live: always the same range); retrying only costs more time
				if c.copies == 0 {
					c.stalled = false
					c.fails++
					if c.stalledCopies >= 2 {
						c.fails = ds.config.OverviewRetries + 1
					}
				}
			} else {
				if connFault {
					c.connFaults++
				}
				if !connFault || c.connFaults > 10 {
					c.fails++
				}
			}
			if c.fails > ds.config.OverviewRetries {
				// give this chunk up and go on: one bad range must not cost the whole group;
				// only when most of the scan fails is the server considered unusable
				c.done = true
				doneN++
				stats.ChunksFailed++
				stats.FailedArticles += c.last - c.first + 1
				ds.log(fmt.Sprintf("Fast scan: giving up articles %d-%d after %d failures: %v", c.first, c.last, c.fails, err))
				if stats.ChunksFailed*2 > len(chunks) {
					if fatalErr == nil {
						fatalErr = ErrRetrievingMessageOverview(c.first, c.last, err)
					}
					stopAll()
					return
				}
				continue
			}
			if c.copies == 0 {
				retry = append(retry, c)
			}
		}
	}

	// worker scans chunks until the scan is over or, if until is set, that time has passed
	worker := func(until time.Time) {
		for {
			if !until.IsZero() && time.Now().After(until) {
				return
			}
			batch, more := pick()
			if !more {
				return
			}
			if batch == nil {
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			sent := time.Now()
			conn, err := ds.getConn(ctx)
			if err != nil {
				mu.Lock()
				release(batch, err, sent)
				mu.Unlock()
				if ctx.Err() != nil {
					return
				}
				continue
			}
			mu.Lock()
			live := batch[:0:0]
			for _, c := range batch {
				if c.done || stopped {
					c.copies--
					continue
				}
				c.conns = append(c.conns, conn)
				live = append(live, c)
			}
			mu.Unlock()
			if len(live) == 0 {
				ds.pool.Put(conn)
				continue
			}

			// a second copy or a retry of a chunk asks for it in parts: the test provider cuts off some
			// compressed answers for an exact range (always the same range, the stream just
			// stops), and other bounds give other compressed bytes; every further copy uses a
			// different number of parts
			var ranges [][2]int
			var owner []int // range -> index in live
			mu.Lock()
			for i, c := range live {
				n := 1
				if len(live) == 1 && (c.copies >= 2 || c.fails > 0) {
					n = min(8, c.copies+int(c.fails))
				}
				size := c.last - c.first + 1
				n = int(min(uint(n), size))
				for j := range n {
					a := c.first + size*uint(j)/uint(n)
					b := c.first + size*uint(j+1)/uint(n) - 1
					ranges = append(ranges, [2]int{int(a), int(b)})
					owner = append(owner, i)
				}
			}
			mu.Unlock()
			type part struct {
				hits     []uint
				subjects []string
				lines    uint64
				bytes    uint64
			}
			parts := make([]part, len(live))
			matcher := newHeaderMatcher(ms.header)
			err = conn.HeaderLinesPipelined("Subject", ranges, func(i, num int, v []byte) error {
				p := &parts[owner[i]]
				if p.lines&255 == 0 {
					live[owner[i]].lastData.Store(time.Now().UnixNano())
					gotData()
				}
				p.lines++
				p.bytes += uint64(len(v))
				if opts.SubjectSink != nil {
					opts.SubjectSink(uint(num), v)
				}
				if matcher.match(v) {
					p.hits = append(p.hits, uint(num))
					p.subjects = append(p.subjects, string(v))
				}
				return nil
			})

			mu.Lock()
			for _, c := range live {
				for i, x := range c.conns {
					if x == conn {
						c.conns = append(c.conns[:i], c.conns[i+1:]...)
						break
					}
				}
			}
			if err != nil {
				release(live, err, sent)
			} else {
				recovered()
				if doneAt == 0 && len(live) > 0 {
					doneAt = live[0].first
				}
				for i, c := range live {
					c.copies--
					if c.done {
						continue // the other copy was faster
					}
					c.done = true
					doneN++
					// a slow server: no chunk counts as dead before 3x the 90th percentile of
					// the chunk times (checked at 16, 32, 64 ... chunks)
					chunkTimes = append(chunkTimes, time.Since(c.started))
					if n := len(chunkTimes); n >= 16 && n&(n-1) == 0 {
						ts := append([]time.Duration(nil), chunkTimes...)
						sort.Slice(ts, func(i, j int) bool { return ts[i] < ts[j] })
						deadAfter = max(opts.StallTimeout, 3*ts[n*9/10])
					}
					p := parts[i]
					stats.ChunksScanned++
					stats.SubjectsRead += p.lines
					ms.messagesRead.Add(p.lines)
					ms.bytesRead.Add(p.bytes)
					for range p.lines {
						ms.iterationNotifier.Enqueue()
					}
					for j, n := range p.hits {
						if len(hits) == 0 && twoStarts {
							// the post is at one start: stop the other front and collect it
							// around the hit (one start does that by itself)
							twoStarts = false
							rest := chunks[next:]
							sort.SliceStable(rest, func(i, j int) bool { return absDiff(chunkMid(rest[i]), n) < absDiff(chunkMid(rest[j]), n) })
						}
						hits[n] = struct{}{}
						seen.add(p.subjects[j])
					}
					for _, other := range c.conns { // a slower copy is still running: cancel it
						other.Abort()
					}
				}
				if len(parts) > 0 {
					status()
				}
				if opts.StopWhenComplete && len(hits) > 0 && seen.complete() && !stopped {
					stats.StoppedEarly = doneN < len(chunks)
					stopAll()
				}
			}
			mu.Unlock()
			if err != nil || conn.Aborted() { // aborted after its read finished: discard as well
				conn.Close()
			}
			ds.pool.Put(conn)
		}
	}

	// ---- battleship probing ----
	conns := max(1, int(ds.config.Connections))
	probeConns := 0
	var probes []uint
	coarseEnd, keepProbing := 0, 0 // after the coarse grid only keepProbing connections go on probing
	if opts.ProbeSpacing > 0 && conns >= 8 {
		probeConns = opts.ProbeConns
		if probeConns <= 0 {
			probeConns = conns
		}
		probeConns = min(probeConns, conns)
		if opts.ProbeWindow == 0 {
			opts.ProbeWindow = 100
		}
		center := opts.Center
		if center == 0 || center > last {
			center = last
		}
		probes, coarseEnd = probeGrid(center, first, last, opts.ProbeSpacing, 2*opts.OuterChunk, 20000)
		keepProbing = min(probeConns, max(4, conns/5))
		if opts.OnEvent != nil && len(probes) > 0 {
			opts.OnEvent(fmt.Sprintf("Probing: %d connections sample %d subjects every %s articles outward from the start (%d positions on the coarse grid)",
				probeConns, opts.ProbeWindow, FormatNumberWithApostrophe(opts.ProbeSpacing), coarseEnd))
		}
	}
	var (
		probeNext int
		probeDone bool
		scanStart = time.Now()
		probing   = probeConns // probe workers still probing
	)
	// recenter re-orders the chunks not started yet by distance to the hit (caller holds mu)
	recenter := func(hit uint) {
		twoStarts = false
		rest := chunks[next:]
		sort.SliceStable(rest, func(i, j int) bool { return absDiff(chunkMid(rest[i]), hit) < absDiff(chunkMid(rest[j]), hit) })
	}
	probeWorker := func() {
		defer worker(time.Time{}) // when probing is over, help scanning
		// with a delay: first scan like everybody else (most posts sit near the center and
		// are found within seconds); probe only if there is no hit after ProbeDelay
		if opts.ProbeDelay > 0 {
			worker(scanStart.Add(opts.ProbeDelay))
			mu.Lock()
			if len(hits) > 0 || stopped {
				probeDone = true
			}
			mu.Unlock()
		}
		for {
			mu.Lock()
			if stopped || probeDone || probeNext >= len(probes) {
				// hit found, or nothing left to hand out (probes still in flight may hit)
				mu.Unlock()
				return
			}
			if probeNext >= coarseEnd && probing > keepProbing {
				if probing == probeConns && opts.OnEvent != nil {
					opts.OnEvent(fmt.Sprintf("Probing: coarse grid done without a hit after %s - scanning outward from the start, %d connections keep probing finer",
						time.Since(scanStart).Round(100*time.Millisecond), keepProbing))
				}
				// coarse grid done (it catches large posts): extra probe connections scan now,
				// a few keep probing the finer grids for medium-sized posts
				probing--
				mu.Unlock()
				return
			}
			if time.Now().Before(pauseUntil) {
				mu.Unlock()
				select {
				case <-ctx.Done():
					return
				case <-time.After(200 * time.Millisecond):
				}
				continue
			}
			var p uint
			if n := len(probeRetry); n > 0 {
				p, probeRetry = probeRetry[n-1], probeRetry[:n-1]
			} else {
				p = probes[probeNext]
				probeNext++
			}
			if c := chunkAt(p); c != nil && (c.done || c.copies > 0) {
				mu.Unlock()
				continue // the scan is already there
			}
			stats.Probes++
			status()
			mu.Unlock()

			sent := time.Now()
			lost := func(err error) { // a probe lost in an outage is sent again
				mu.Lock()
				suspect(sent, err, func(alive bool) {
					if !alive {
						probeRetry = append(probeRetry, p)
					}
				})
				mu.Unlock()
			}
			conn, err := ds.getConn(ctx)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				lost(err)
				continue
			}
			var hit uint
			matcher := newHeaderMatcher(ms.header)
			stall := time.AfterFunc(opts.StallTimeout, conn.Abort) // a probe must not hang forever either
			got := false
			err = conn.HeaderLines("Subject", int(p), int(min(p+opts.ProbeWindow-1, last)), func(num int, v []byte) error {
				if !got {
					got = true
					gotData()
				}
				if hit == 0 && matcher.match(v) {
					hit = uint(num)
				}
				return nil
			})
			stall.Stop()
			if err != nil || conn.Aborted() {
				conn.Close()
			}
			ds.pool.Put(conn)
			if err != nil {
				lost(err)
			}
			if hit != 0 {
				mu.Lock()
				if stats.ProbeHit == 0 {
					probeDone = true
					stats.ProbeHit = hit
					stats.ProbeHitAfter = time.Since(scanStart)
					recenter(hit)
					if opts.OnEvent != nil {
						opts.OnEvent(fmt.Sprintf("Probing: hit at message %s after %d probes / %s (%s articles from the start) - scanning around it",
							FormatNumberWithApostrophe(hit), stats.Probes, stats.ProbeHitAfter.Round(100*time.Millisecond),
							FormatNumberWithApostrophe(absDiff(hit, opts.Center))))
					}
				}
				mu.Unlock()
				return
			}
		}
	}

	var wg sync.WaitGroup
	for range conns - probeConns {
		wg.Go(func() { worker(time.Time{}) })
	}
	for range probeConns {
		wg.Go(probeWorker)
	}
	wg.Wait()
	if fatalErr != nil {
		return nil, fatalErr
	}
	if ctx.Err() != nil {
		return nil, ErrMessageScannerCancelled
	}
	return hits, nil
}

// FastOverviewChunk: at most this many articles per XOVER request when fetching the
// overview lines of the hits. Smaller requests spread the work over more connections and
// stall less often (see docs/turbo.md); one straggler of 5,000 articles held up a whole
// 100 GB post for 39 s.
var FastOverviewChunk uint = 2000

// fastOverviewIdle: when no range is left to start, an idle connection takes over the rest
// of a range that has received nothing for this long.
const fastOverviewIdle = time.Second

// fastOverviewStall: copies of a range that received nothing for this long are aborted.
var fastOverviewStall = 20 * time.Second

// fastFetchOverviews reads the overview lines of the hit articles and feeds them to the
// line scanners. XOVER answers in ascending order, so a range that is slow or hangs is taken
// over from its last received line by an idle connection; every line is delivered once.
func (ds *DirectSearch) fastFetchOverviews(ctx context.Context, ms *messageScanner, hits map[uint]struct{}) error {
	nums := make([]uint, 0, len(hits))
	for n := range hits {
		nums = append(nums, n)
	}
	sort.Slice(nums, func(i, j int) bool { return nums[i] < nums[j] })
	type ovRange struct {
		a, b     uint
		covered  uint      // every hit in a..covered has been delivered (a-1 = none yet)
		lastData time.Time // last line or start of the newest copy
		copies   int       // copies running
		attempts uint      // failed copies
		done     bool
		conns    []*nntpPool.NNTPConn
	}
	var ranges []*ovRange
	lo, prev := nums[0], nums[0]
	for _, n := range nums[1:] {
		if n-prev > 1000 || n-lo >= FastOverviewChunk {
			ranges = append(ranges, &ovRange{a: lo, b: prev, covered: lo - 1})
			lo = n
		}
		prev = n
	}
	ranges = append(ranges, &ovRange{a: lo, b: prev, covered: lo - 1})

	var (
		mu        sync.Mutex
		next      int
		left      = len(ranges)
		firstErr  error
		delivered = make(map[uint]struct{}, len(hits))
		durs      []time.Duration
		lines     atomic.Int64
		takeovers int
		span      uint
	)
	for _, r := range ranges {
		span += r.b - r.a + 1
	}
	start := time.Now()
	defer func() {
		sort.Slice(durs, func(i, j int) bool { return durs[i] < durs[j] })
		q := func(f float64) time.Duration { return durs[int(f*float64(len(durs)-1))].Round(10 * time.Millisecond) }
		if len(durs) > 0 {
			ds.log(fmt.Sprintf("Overviews: %d hits in %d ranges (%d articles, %d lines read, %d taken over) in %s; per range p50 %s p90 %s max %s",
				len(hits), len(ranges), span, lines.Load(), takeovers, time.Since(start).Round(100*time.Millisecond), q(.5), q(.9), q(1)))
		}
	}()
	// changed is closed (and replaced) whenever a range finishes or fails: every waiting
	// worker wakes at once (a range done may mean all are done, or a straggler to take over)
	changed := make(chan struct{})
	signal := func() { // caller holds mu
		close(changed)
		changed = make(chan struct{})
	}
	// pick returns the range and first article for the next request (caller holds mu)
	pick := func() (*ovRange, uint, bool) {
		for next < len(ranges) {
			r := ranges[next]
			next++
			if !r.done {
				return r, r.a, true
			}
		}
		now := time.Now()
		var best *ovRange
		for _, r := range ranges {
			if !r.done && r.copies > 0 && len(r.conns) == r.copies && now.Sub(r.lastData) > fastOverviewStall {
				for _, c := range r.conns { // every copy hangs: abort them, the range is retried
					c.Abort()
				}
				r.lastData = now
			}
			if r.done || r.covered >= r.b || r.copies >= 3 {
				continue
			}
			wait := fastOverviewIdle * time.Duration(max(1, r.copies))
			if (r.copies == 0 || now.Sub(r.lastData) > wait) && (best == nil || r.lastData.Before(best.lastData)) {
				best = r
			}
		}
		if best == nil {
			return nil, 0, false
		}
		if best.copies > 0 {
			takeovers++
		}
		return best, best.covered + 1, true
	}
	worker := func() {
		for {
			mu.Lock()
			if left == 0 || ctx.Err() != nil {
				mu.Unlock()
				return
			}
			r, from, ok := pick()
			if !ok {
				wait := changed
				mu.Unlock()
				select { // nothing to do now: wait for a change or the next idle check
				case <-wait:
				case <-time.After(200 * time.Millisecond):
				case <-ctx.Done():
				}
				continue
			}
			r.copies++
			r.lastData = time.Now()
			mu.Unlock()

			t0 := time.Now()
			conn, err := ds.getConn(ctx)
			if err == nil {
				mu.Lock()
				if r.done {
					mu.Unlock()
					ds.pool.Put(conn)
					mu.Lock()
					r.copies--
					mu.Unlock()
					continue
				}
				r.conns = append(r.conns, conn)
				mu.Unlock()
				var batch []string
				err = conn.OverviewLines(int(from), int(r.b), func(line []byte) error {
					lines.Add(1)
					tab := indexByte(line, '\t')
					if tab <= 0 {
						return nil
					}
					n := atou(line[:tab])
					mu.Lock()
					r.lastData = time.Now()
					if n > r.covered {
						r.covered = n
					}
					_, hit := hits[n]
					_, dup := delivered[n]
					if hit && !dup {
						delivered[n] = struct{}{}
					}
					mu.Unlock()
					if hit && !dup {
						batch = append(batch, string(line))
						if len(batch) >= 64 {
							if err := sendLines(ctx, ms, batch); err != nil {
								return err
							}
							batch = batch[:0]
						}
					}
					return nil
				})
				if err == nil {
					err = sendLines(ctx, ms, batch)
				} else {
					sendLines(ctx, ms, batch) // lines already marked delivered must not be lost
				}
				if err != nil {
					conn.Close()
				}
				mu.Lock()
				for i, c := range r.conns {
					if c == conn {
						r.conns = append(r.conns[:i], r.conns[i+1:]...)
						break
					}
				}
				mu.Unlock()
				ds.pool.Put(conn)
			}
			mu.Lock()
			r.copies--
			switch {
			case r.done:
			case err == nil:
				r.done = true
				left--
				durs = append(durs, time.Since(t0))
				for _, c := range r.conns {
					c.Abort() // slower copies of a finished range
				}
			case r.copies == 0:
				r.attempts++
				if r.attempts > ds.config.OverviewRetries {
					if firstErr == nil {
						firstErr = ErrRetrievingMessageOverview(r.a, r.b, err)
					}
					r.done = true // given up; the other ranges go on
					left--
				} else {
					r.lastData = time.Time{} // to be taken over at once
				}
			}
			signal()
			mu.Unlock()
		}
	}
	var wg sync.WaitGroup
	for range min(len(ranges)*3, max(1, int(ds.config.Connections))) {
		wg.Go(worker)
	}
	wg.Wait()
	if firstErr == nil && ctx.Err() != nil {
		return ctx.Err()
	}
	return firstErr
}

// sendLines hands overview lines to the line scanners.
func sendLines(ctx context.Context, ms *messageScanner, batch []string) error {
	for _, l := range batch {
		select {
		case ms.linesScannerChannel <- l:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return nil
}

// small allocation-free helpers for the hot loop

func indexByte(b []byte, c byte) int {
	for i, x := range b {
		if x == c {
			return i
		}
	}
	return -1
}

func atou(b []byte) uint {
	var n uint
	for _, c := range b {
		if c < '0' || c > '9' {
			return 0
		}
		n = n*10 + uint(c-'0')
	}
	return n
}

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}

// probeGrid returns probe positions around center, coarse to fine: first every `spacing`
// articles, then the midpoints, then the quarter points, ... until the pitch drops below
// minPitch. Within each level positions are ordered by distance to center. coarseEnd is
// the number of positions of the first (coarse) level.
func probeGrid(center, first, last, spacing, minPitch uint, maxProbes int) (out []uint, coarseEnd int) {
	add := func(off uint) bool {
		ok := false
		if center+off <= last && center+off >= center {
			out = append(out, center+off)
			ok = true
		}
		if off > 0 && center >= first+off {
			out = append(out, center-off)
			ok = true
		}
		return ok
	}
	for j := uint(0); add(j * spacing); j++ {
		if len(out) >= maxProbes {
			return out, len(out)
		}
	}
	coarseEnd = len(out)
	for pitch := spacing; pitch/2 >= minPitch; pitch /= 2 {
		for j := uint(0); add(j*pitch + pitch/2); j++ {
			if len(out) >= maxProbes {
				return out, coarseEnd
			}
		}
	}
	return out, coarseEnd
}

// laneChunks splits first..last into chunks: InnerChunk articles within InnerRadius of the
// center (the newest article when there is none), OuterChunk articles elsewhere.
func laneChunks(first, last uint, opts FastScanOptions) []*fastChunk {
	center := opts.Center
	if center == 0 || center > last {
		center = last
	}
	center = max(center, first)
	innerLo := first
	if center-first > opts.InnerRadius {
		innerLo = center - opts.InnerRadius
	}
	innerHi := last
	if last-center > opts.InnerRadius {
		innerHi = center + opts.InnerRadius
	}
	var chunks []*fastChunk
	cut := func(a, b, size uint) {
		for x := a; x <= b; x += size {
			chunks = append(chunks, &fastChunk{first: x, last: min(x+size-1, b)})
			if x+size < x || x+size-1 >= b { // overflow guard / done
				break
			}
		}
	}
	if innerLo > first {
		cut(first, innerLo-1, opts.OuterChunk)
	}
	cut(innerLo, innerHi, opts.InnerChunk)
	if innerHi < last {
		cut(innerHi+1, last, opts.OuterChunk)
	}
	return chunks
}

func chunkMid(c *fastChunk) uint { return c.first + (c.last-c.first)/2 }

// sortedPoints: the dated points in article order, without points whose date runs
// backwards (a single odd date must not turn the ranking around).
func sortedPoints(points []DatePoint) []DatePoint {
	var pts []DatePoint
	for _, p := range points {
		if !p.Date.IsZero() {
			pts = append(pts, p)
		}
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	out := pts[:0]
	for _, p := range pts {
		if len(out) == 0 || p.Date.After(out[len(out)-1].Date) {
			out = append(out, p)
		}
	}
	return out
}

// dateAt: the time of article n (Unix seconds) interpolated between the points (sorted,
// at least two); outside them extrapolated from the nearest pair.
func dateAt(pts []DatePoint, n uint) float64 {
	i := sort.Search(len(pts), func(i int) bool { return pts[i].Article >= n })
	switch {
	case i == 0:
		i = 1
	case i == len(pts):
		i = len(pts) - 1
	}
	lo, hi := pts[i-1], pts[i]
	f := (float64(n) - float64(lo.Article)) / (float64(hi.Article) - float64(lo.Article))
	t0, t1 := float64(lo.Date.UnixNano())/1e9, float64(hi.Date.UnixNano())/1e9
	return t0 + f*(t1-t0)
}

func absDiff(a, b uint) uint {
	if a > b {
		return a - b
	}
	return b - a
}
