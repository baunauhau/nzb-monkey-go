package nntpDirectSearch

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tensai75/nntp"
	"github.com/Tensai75/nntpPool"
	"github.com/Tensai75/nzbparser"
)

// fake NNTP server: articles 1..total; the wanted post (3 files, 2+2+1 segments) is
// spread around article 70,000; one XHDR chunk hangs once to exercise re-requesting.
type fakeNNTP struct {
	total        int
	hits         map[int]string
	hangChunk    int // first article of the chunk that hangs on its first request
	hung         atomic.Bool
	badChunk     int    // first article of a subject chunk the server always fails (0 = none)
	deadChunk    int    // first article of a subject chunk the server never answers (0 = none)
	cutRange     [2]int // exact subject range whose answer stops midway, like the test provider's compressed bug
	overHang     int    // the first XOVER covering this article sends the lines before it, then hangs
	overHung     atomic.Bool
	dateDelay    func(a, b int) time.Duration  // optional: delay of an XHDR Date answer
	subjectDelay func(a, b int) time.Duration  // optional: delay of an XHDR Subject answer
	dateFunc     func(n int) (time.Time, bool) // optional: custom/missing article date
	// dateRefuse, if set, makes the XHDR Date answer for the given range fail
	// with an error (the check fails, no dates are read).
	dateRefuse     func(a, b int) bool
	dateRequestsMu sync.Mutex
	dateRequests   [][2]int     // XHDR Date ranges, for cache verification tests
	accepted       atomic.Int64 // connections the server accepted
	noCompress     bool         // the server rejects XFEATURE COMPRESS
	xzCaps         bool         // like noCompress, but CAPABILITIES lists XZHDR/XZVER and those commands work compressed
	// subjectHook, if set, injects faults into XHDR Subject answers: refuse
	// answers 503 at once; otherwise lines >= 0 sends that many lines, then the
	// connection either drops (closeIt) or goes silent without closing (a stall) -
	// or, with a gate, waits for it to close and then finishes the answer normally.
	// lines < 0: answer normally
	subjectHook func(a, b int) (lines int, refuse, closeIt bool, gate <-chan struct{})
	// the status code a refusing subjectHook answer carries: 503 says the
	// server itself is down (an outage candidate), a 4xx outside 400-409
	// refuses this range only
	refuseCode    int
	subjectMu     sync.Mutex
	subjectRanges [][2]int // XHDR Subject ranges in the order they arrived
	xoverMu       sync.Mutex
	xoverRanges   [][2]int // XOVER ranges in the order they arrived
	compressed    atomic.Int64
	xzReqs        atomic.Int64 // XZHDR/XZVER requests
	plainReads    atomic.Int64 // plain XHDR/XOVER requests (0 on an xz-only server)
	xoverReqs     atomic.Int64
	xhdrCalls     atomic.Int64
	xhdrArts      atomic.Int64

	// xoverHook, if set, makes an XOVER answer come after delay, and without lines if empty
	xoverHook func(a, b int) (empty bool, delay time.Duration)
	groupCmds atomic.Int64 // GROUP commands
	overDates bool         // XOVER lines carry the articles' own dates, not one for all
	// overForeign, if set: this XOVER is answered with the next articles after the range
	overForeign func() bool
}

func newFakeNNTP() *fakeNNTP {
	f := &fakeNNTP{total: 200000, hits: map[int]string{}, hangChunk: 60001}
	post := []struct {
		name string
		segs int
	}{{"secret.part1.rar", 2}, {"secret.part2.rar", 2}, {"secret.par2", 1}}
	n := 70010
	for i, p := range post {
		for s := 1; s <= p.segs; s++ {
			f.hits[n] = fmt.Sprintf(`[%d/3] - "%s" yEnc (%d/%d)`, i+1, p.name, s, p.segs)
			n += 37
		}
	}
	return f
}

func (f *fakeNNTP) subject(n int) string {
	if s, ok := f.hits[n]; ok {
		return s
	}
	return fmt.Sprintf(`[1/9] - "noise%07d.rar" yEnc (1/1)`, n)
}

// one article per second from fakeEpoch; every 7th article carries a skewed date
var fakeEpoch = time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)

func (f *fakeNNTP) date(n int) time.Time {
	d := fakeEpoch.Add(time.Duration(n) * time.Second)
	if n%7 == 0 {
		d = d.Add(-5 * time.Hour) // a poster with a wrong clock
	}
	return d
}

func (f *fakeNNTP) articleDate(n int) (time.Time, bool) {
	if f.dateFunc != nil {
		return f.dateFunc(n)
	}
	return f.date(n), true
}

func (f *fakeNNTP) dateRanges() [][2]int {
	f.dateRequestsMu.Lock()
	defer f.dateRequestsMu.Unlock()
	out := make([][2]int, len(f.dateRequests))
	copy(out, f.dateRequests)
	return out
}

func (f *fakeNNTP) subjectRequests() [][2]int {
	f.subjectMu.Lock()
	defer f.subjectMu.Unlock()
	out := make([][2]int, len(f.subjectRanges))
	copy(out, f.subjectRanges)
	return out
}

func (f *fakeNNTP) resetDateRanges() {
	f.dateRequestsMu.Lock()
	f.dateRequests = nil
	f.dateRequestsMu.Unlock()
}

func (f *fakeNNTP) serve(t *testing.T, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
		f.accepted.Add(1)
		go f.handle(c)
	}
}

func (f *fakeNNTP) handle(c net.Conn) {
	defer c.Close()
	r := bufio.NewReader(c)
	w := bufio.NewWriter(c)
	compress, terminator := false, false
	fmt.Fprint(w, "200 fake\r\n")
	w.Flush()
	send := func(code, text string) {
		if compress {
			f.compressed.Add(1)
			var buf bytes.Buffer
			z := zlib.NewWriter(&buf)
			z.Write([]byte(text + ".\r\n"))
			z.Close()
			fmt.Fprintf(w, "%s ok [COMPRESS=GZIP]\r\n", code)
			w.Write(buf.Bytes())
			if !terminator { // TERMINATOR mode: the terminator is inside the stream
				w.WriteString(".\r\n")
			}
		} else {
			fmt.Fprintf(w, "%s ok\r\n%s.\r\n", code, text)
		}
	}
	sendXZ := func(code, text string) { // XZHDR/XZVER answer: compressed by definition, no [COMPRESS=GZIP] mark
		f.compressed.Add(1)
		var buf bytes.Buffer
		z := zlib.NewWriter(&buf)
		z.Write([]byte(text + ".\r\n"))
		z.Close()
		fmt.Fprintf(w, "%s data follows\r\n", code)
		w.Write(buf.Bytes())
	}
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.Fields(strings.TrimSpace(line))
		if len(cmd) == 0 {
			continue
		}
		switch strings.ToUpper(cmd[0]) {
		case "AUTHINFO":
			if strings.ToUpper(cmd[1]) == "USER" {
				fmt.Fprint(w, "381 more\r\n")
			} else {
				fmt.Fprint(w, "281 ok\r\n")
			}
		case "XFEATURE":
			if f.noCompress || f.xzCaps {
				fmt.Fprint(w, "500 Unknown command\r\n")
				break
			}
			compress = true
			terminator = strings.Contains(strings.ToUpper(line), "TERMINATOR")
			fmt.Fprint(w, "290 ok\r\n")
		case "CAPABILITIES":
			if !f.xzCaps {
				fmt.Fprint(w, "500 Unknown command\r\n")
				break
			}
			fmt.Fprint(w, "101 capability list follows\r\nVERSION 2\r\nXZHDR\r\nXZVER\r\n.\r\n")
		case "DATE":
			fmt.Fprint(w, "111 20261205000000\r\n")
		case "GROUP":
			f.groupCmds.Add(1)
			fmt.Fprintf(w, "211 %d 1 %d %s\r\n", f.total, f.total, cmd[1])
		case "XHDR", "XZHDR":
			xz := strings.EqualFold(cmd[0], "XZHDR")
			if xz {
				f.xzReqs.Add(1)
			} else {
				f.plainReads.Add(1)
			}
			var a, b int
			fmt.Sscanf(cmd[2], "%d-%d", &a, &b)
			f.xhdrCalls.Add(1)
			f.xhdrArts.Add(int64(b - a + 1)) // requested coverage, answered or not
			isDate := strings.EqualFold(cmd[1], "Date")
			if isDate {
				f.dateRequestsMu.Lock()
				f.dateRequests = append(f.dateRequests, [2]int{a, b})
				f.dateRequestsMu.Unlock()
			} else {
				f.subjectMu.Lock()
				f.subjectRanges = append(f.subjectRanges, [2]int{a, b})
				f.subjectMu.Unlock()
			}
			if isDate && f.dateRefuse != nil && f.dateRefuse(a, b) {
				fmt.Fprint(w, "503 internal error\r\n")
				w.Flush()
				continue
			}
			if f.subjectHook != nil && !isDate {
				linesBeforeFault, refuse, closeIt, gate := f.subjectHook(a, b)
				if refuse {
					code := f.refuseCode
					if code == 0 {
						code = 503
					}
					fmt.Fprintf(w, "%d refused\r\n", code)
					w.Flush()
					continue
				}
				if linesBeforeFault >= 0 {
					var sb strings.Builder
					for n := a; n <= b && n <= f.total && n < a+linesBeforeFault; n++ {
						fmt.Fprintf(&sb, "%d %s\r\n", n, f.subject(n))
					}
					if compress {
						// the provider fault, faithfully: a compressed stream that
						// ends or stalls in the middle, the valid lines included
						f.compressed.Add(1)
						var buf bytes.Buffer
						z := zlib.NewWriter(&buf)
						z.Write([]byte(sb.String()))
						z.Flush()
						fmt.Fprint(w, "221 ok [COMPRESS=GZIP]\r\n")
						w.Write(buf.Bytes())
						w.Flush()
						z.Close() // keep the deflate state valid for the bytes already sent
					} else {
						fmt.Fprintf(w, "221 Subject follows\r\n%s", sb.String())
						w.Flush()
					}
					if closeIt {
						return // the connection drops in the middle of the answer
					}
					if gate != nil {
						<-gate
						var rest strings.Builder
						for n := a + linesBeforeFault; n <= b && n <= f.total; n++ {
							fmt.Fprintf(&rest, "%d %s\r\n", n, f.subject(n))
						}
						if compress {
							// the stream broke off at the gate: it cannot continue validly,
							// so the rest never arrives (the client recovers or retries)
							io.Copy(io.Discard, r)
							return
						}
						fmt.Fprintf(w, "%s.\r\n", rest.String())
						w.Flush()
						continue
					}
					io.Copy(io.Discard, r) // a stall: silent until the client gives up
					return
				}
			}
			if f.badChunk != 0 && a == f.badChunk && !isDate {
				fmt.Fprint(w, "503 internal error\r\n")
				w.Flush()
				continue
			}
			if f.deadChunk != 0 && a == f.deadChunk && !isDate {
				w.Flush()
				time.Sleep(time.Hour) // until the client gives up and closes the connection
				return
			}
			if f.cutRange[0] != 0 && a == f.cutRange[0] && b == f.cutRange[1] && !isDate {
				fmt.Fprintf(w, "221 Subject follows\r\n%d %s\r\n", a, f.subject(a)) // a few lines, then nothing
				w.Flush()
				time.Sleep(time.Hour)
				return
			}
			if f.dateDelay != nil && isDate {
				if d := f.dateDelay(a, b); d > 0 {
					w.Flush()
					time.Sleep(d)
				}
			}
			if f.subjectDelay != nil && !isDate {
				if d := f.subjectDelay(a, b); d > 0 {
					w.Flush()
					time.Sleep(d)
				}
			}
			if a == f.hangChunk && f.hung.CompareAndSwap(false, true) {
				w.Flush()
				time.Sleep(3 * time.Second) // server-side stall
			}
			var sb strings.Builder
			for n := a; n <= b && n <= f.total; n++ {
				if isDate {
					if d, ok := f.articleDate(n); ok {
						fmt.Fprintf(&sb, "%d %s\r\n", n, d.Format(time.RFC1123Z))
					}
				} else {
					fmt.Fprintf(&sb, "%d %s\r\n", n, f.subject(n))
				}
			}
			if xz {
				sendXZ("221", sb.String())
			} else {
				send("221", sb.String())
			}
		case "OVER":
			fmt.Fprint(w, "400 Unrecognized command\r\n")
		case "XOVER", "XZVER":
			xz := strings.EqualFold(cmd[0], "XZVER")
			if xz {
				f.xzReqs.Add(1)
			} else {
				f.plainReads.Add(1)
			}
			var a, b int
			fmt.Sscanf(cmd[1], "%d-%d", &a, &b)
			f.xoverReqs.Add(1)
			f.xoverMu.Lock()
			f.xoverRanges = append(f.xoverRanges, [2]int{a, b})
			f.xoverMu.Unlock()
			if f.xoverHook != nil {
				empty, delay := f.xoverHook(a, b)
				w.Flush()
				time.Sleep(delay)
				if empty {
					send("224", "")
					break
				}
			}
			if f.overForeign != nil && f.overForeign() {
				a, b = b+1, b+10
			}
			hang := f.overHang != 0 && a <= f.overHang && f.overHang <= b && f.overHung.CompareAndSwap(false, true)
			var sb strings.Builder
			for n := a; n <= b && n <= f.total; n++ {
				if hang && n == f.overHang {
					break
				}
				date := "Sat, 05 Dec 2026 00:00:00 GMT"
				if f.overDates {
					date = f.date(n).Format(time.RFC1123Z)
				}
				fmt.Fprintf(&sb, "%d\t%s\tposter <p@x>\t%s\t<id%d@x>\t\t700000\t5000\r\n", n, f.subject(n), date, n)
			}
			if hang { // the lines so far, then nothing until the client gives up
				if compress || xz {
					var buf bytes.Buffer
					z := zlib.NewWriter(&buf)
					z.Write([]byte(sb.String()))
					z.Flush()
					if xz {
						fmt.Fprint(w, "224 data follows\r\n")
					} else {
						fmt.Fprint(w, "224 ok [COMPRESS=GZIP]\r\n")
					}
					w.Write(buf.Bytes())
				} else {
					fmt.Fprintf(w, "224 ok\r\n%s", sb.String())
				}
				w.Flush()
				io.Copy(io.Discard, r)
				return
			}
			if xz {
				sendXZ("224", sb.String())
			} else {
				send("224", sb.String())
			}
		case "QUIT":
			fmt.Fprint(w, "205 bye\r\n")
			w.Flush()
			return
		default:
			fmt.Fprint(w, "500 what\r\n")
		}
		w.Flush()
	}
}

func newTestSearch(t *testing.T, f *fakeNNTP) (*DirectSearch, func()) {
	return newTestSearchContext(t, f, context.Background())
}

func newTestSearchContext(t *testing.T, f *fakeNNTP, ctx context.Context) (*DirectSearch, func()) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	go f.serve(t, l)
	stop := make(chan struct{})
	go func() { // the pool logs to unbuffered channels
		for {
			select {
			case <-nntpPool.LogChan:
			case <-nntpPool.WarnChan:
			case <-stop:
				return
			}
		}
	}()
	pool, err := nntpPool.New(&nntpPool.Config{
		Host: "127.0.0.1", Port: uint32(l.Addr().(*net.TCPAddr).Port), User: "u", Pass: "p",
		MaxConns: 8, ConnWaitTime: time.Second, IdleTimeout: 30 * time.Second, HealthCheck: true,
		Compression: true,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	ds, err := New(pool, ctx)
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for m := range ds.Log {
			if testing.Verbose() {
				t.Log(m)
			}
		}
	}()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 8, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 1000, BoundariesScannerTolerance: 30}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SwitchToGroup("alt.binaries.test"); err != nil {
		t.Fatal(err)
	}
	return ds, func() { pool.Close(); l.Close(); close(stop) }
}

// shorter hedging and stall times for one test
func quickTimes(t *testing.T, hedge, stall time.Duration) {
	h, s, d, i, dd, o, pm, px := fastHedge, fastStall, fastDrain, fastIdleHedge, fastDeadAfter, fastOutage, fastPauseMin, fastPauseMax
	fastHedge, fastStall, fastDrain, fastIdleHedge, fastDeadAfter, fastOutage, fastPauseMin, fastPauseMax = hedge, stall, stall/10, hedge/4, hedge*3, stall*3, hedge/2, hedge*5
	t.Cleanup(func() {
		fastHedge, fastStall, fastDrain, fastIdleHedge, fastDeadAfter, fastOutage, fastPauseMin, fastPauseMax = h, s, d, i, dd, o, pm, px
	})
}

func checkPost(t *testing.T, nzbs []*nzbparser.Nzb) {
	t.Helper()
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs %+v", len(nzbs), nzbs)
	}
	segs := 0
	for _, fl := range nzbs[0].Files {
		segs += len(fl.Segments)
		if len(fl.Segments) > 0 && fl.Segments[0].Id == "" {
			t.Fatalf("segment without message id: %+v", fl)
		}
	}
	if segs != 5 {
		t.Fatalf("want 5 segments, got %d", segs)
	}
}

func TestFastMessageScanner(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	cases := []struct {
		name           string
		stop           bool
		noCompress     bool
		xzCaps         bool
		wantCompressed bool
		wantMaxArts    int64
	}{
		// a full scan reads 200,000; chunks in flight when it stops are still answered
		{"outward + early stop", true, false, false, true, 110000},
		{"outward + early stop, server without compression", true, true, false, false, 110000},
		// XFEATURE refused but XZHDR/XZVER in CAPABILITIES: compressed subject
		// and overview reads anyway (issue #16)
		{"outward + early stop, xz-only server", true, false, true, true, 110000},
		{"full scan with a hanging chunk", false, false, false, true, 215000},
		{"full scan, xz-only server", false, false, true, true, 215000},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNNTP()
			f.noCompress = tc.noCompress
			f.xzCaps = tc.xzCaps
			ds, done := newTestSearch(t, f)
			defer done()
			progress := atomic.Int64{}
			nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
				Center: 75000, StopWhenComplete: tc.stop,
			}, func() { progress.Add(1) })
			if err != nil {
				t.Fatal(err)
			}
			checkPost(t, nzbs)
			if got := len(ds.GetMatchedLines()); got != 5 {
				t.Fatalf("got %d matched overview lines, want 5", got)
			}
			a := f.xhdrArts.Load()
			t.Logf("XHDR articles %d, subjects read %d", a, ds.GetLinesRead())
			if a > tc.wantMaxArts {
				t.Fatalf("read %d articles via XHDR, want <= %d", a, tc.wantMaxArts)
			}
			if !tc.stop && ds.GetLinesRead() < uint64(f.total) {
				t.Fatalf("full scan read only %d subjects", ds.GetLinesRead())
			}
			if n := f.compressed.Load(); tc.wantCompressed && n == 0 || !tc.wantCompressed && n != 0 {
				t.Fatalf("%d compressed answers (wantCompressed: %v)", n, tc.wantCompressed)
			}
			if tc.xzCaps {
				if f.xzReqs.Load() == 0 {
					t.Fatal("no XZHDR/XZVER requests on an xz-only server")
				}
				if n := f.plainReads.Load(); n != 0 {
					t.Fatalf("%d plain header/overview reads on an xz-only server, want 0", n)
				}
			}
			if progress.Load() == 0 {
				t.Fatal("no progress reported")
			}
			stats := ds.GetFastScanStats()
			// the snapshot happens when phase 1 ends; workers still draining may
			// deliver a few more lines after it, so the counts cannot be equal -
			// but the snapshot can never exceed the final counter
			if stats.Subjects == 0 || stats.Subjects > int(ds.GetLinesRead()) {
				t.Fatalf("stats.Subjects = %d, GetLinesRead %d - want 0 < subjects <= lines read", stats.Subjects, ds.GetLinesRead())
			}
			if stats.Overviews < 5 {
				t.Fatalf("stats.Overviews = %d, want at least the 5 hit lines of the post", stats.Overviews)
			}
			if stats.ScanMS <= 0 {
				t.Fatalf("stats.ScanMS = %d after a scan that took real time", stats.ScanMS)
			}
		})
	}
}

// fusion mode "all": every scan chunk is read as overview lines, so the hits
// reach the NZB build during the scan already and no hit range is read again
func TestFastScanXoverFusionAll(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 8, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 1000, BoundariesScannerTolerance: 30, XoverScan: "all"}); err != nil {
		t.Fatal(err)
	}
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: true,
	}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if got := len(ds.GetMatchedLines()); got != 5 {
		t.Fatalf("got %d matched overview lines, want 5", got)
	}
	stats := ds.GetFastScanStats()
	if stats.XoverChunks == 0 {
		t.Fatal("no scan chunks read as overview lines in all mode")
	}
	if stats.FusionHits != 5 {
		t.Fatalf("FusionHits = %d, want 5 - every hit fed during the scan", stats.FusionHits)
	}
	if stats.Overviews != 0 {
		t.Fatalf("Overviews = %d, want 0 - delivered hits need no second read", stats.Overviews)
	}
}

// fusion mode "near": chunks are read as overview lines once they overlap the
// neighborhood of a hit, chunks before the first hit and far chunks stay XHDR.
// One connection and no pipelining serialize the scan: every chunk is decided
// after the chunks before it finished reading, so the hit window of the first
// hit is always active when the chunks of the later hits are sent.
func TestFastScanXoverFusionNear(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	depth := fastDepth
	fastDepth = 1
	t.Cleanup(func() { fastDepth = depth })
	f := newFakeNNTP()
	// the post spread over distant chunks: the hits 8000 articles apart chain
	// inside the 10000 near radius (each extends the hit window within reach of
	// the next), the far hit at 115158 stays outside the window forever
	f.hits = map[int]string{}
	post := []struct {
		name string
		segs int
	}{{"secret.part1.rar", 2}, {"secret.part2.rar", 2}, {"secret.par2", 1}}
	positions := []int{75010, 67010, 83010, 91010, 115158}
	k := 0
	for i, p := range post {
		for s := 1; s <= p.segs; s++ {
			f.hits[positions[k]] = fmt.Sprintf(`[%d/3] - "%s" yEnc (%d/%d)`, i+1, p.name, s, p.segs)
			k++
		}
	}
	ds, done := newTestSearch(t, f)
	defer done()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 1, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 1000, BoundariesScannerTolerance: 30, XoverScan: "near"}); err != nil {
		t.Fatal(err)
	}
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: true,
	}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if got := len(ds.GetMatchedLines()); got != 5 {
		t.Fatalf("got %d matched overview lines, want 5", got)
	}
	stats := ds.GetFastScanStats()
	if stats.XoverChunks == 0 {
		t.Fatal("no scan chunks read as overview lines although hits were near")
	}
	// the first hit lands before its window exists, the three hits chaining
	// inside the near radius are fused, the far hit is not
	if stats.FusionHits != 3 {
		t.Fatalf("FusionHits = %d, want 3 - the hits inside the chaining window", stats.FusionHits)
	}
	// the two non-fused hits are read again in phase 2, far enough apart to form
	// one single-article range each
	if stats.Overviews != 2 {
		t.Fatalf("Overviews = %d, want 2 - the non-fused hit lines", stats.Overviews)
	}
	t.Logf("fusion: %d hits during the scan, %d overview lines in phase 2, %d xover chunks",
		stats.FusionHits, stats.Overviews, stats.XoverChunks)
}

// fusion mode "near" without any hit: nothing is near, everything stays XHDR
func TestFastScanXoverFusionNearMiss(t *testing.T) {
	quickTimes(t, 4*time.Second, 20*time.Second)
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 8, Step: 20000, OverviewTimeout: 5, OverviewRetries: 3,
		BoundariesScannerStep: 1000, BoundariesScannerTolerance: 30, XoverScan: "near"}); err != nil {
		t.Fatal(err)
	}
	nzbs, err := ds.FastMessageScanner("NOSUCHPOST", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: true,
	}, func() {})
	if err != nil {
		t.Fatal(err)
	}
	if nzbs != nil {
		t.Fatalf("nzbs = %v for a scan without hits", nzbs)
	}
	stats := ds.GetFastScanStats()
	if stats.XoverChunks != 0 {
		t.Fatalf("XoverChunks = %d for a scan without hits, want 0", stats.XoverChunks)
	}
	if stats.FusionHits != 0 {
		t.Fatalf("FusionHits = %d for a scan without hits, want 0", stats.FusionHits)
	}
}

// a chunk the server keeps failing is read again in pieces; only the piece
// with the same failing request bounds is given up, the rest is searched
// finishReq runs a queue-driven request through its lifecycle without a server:
// started like a real copy, then ended with the given per-item results.
func finishReq(q *fastQueue, items []*fastItem, ok []bool, err error) {
	r := &fastReq{items: items}
	q.start(r)
	q.finish(r, ok, err, func(string) {})
}

func TestFastScanSplitsFailingChunk(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	f.badChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if got := ds.GetLinesRead(); got < uint64(f.total)-uint64(fastChunk)/2 {
		t.Fatalf("read %d subjects, want all but one quarter chunk", got)
	}
}

func TestFastQueueSplitsFailingChunk(t *testing.T) {
	chunk := &fastItem{first: 1, last: 1000}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	finishReq(q, items, make([]bool, len(items)), context.DeadlineExceeded)

	if !chunk.done {
		t.Fatal("failed parent chunk is still open")
	}
	if len(q.retry) != fastRescueParts {
		t.Fatalf("got %d rescue pieces, want %d", len(q.retry), fastRescueParts)
	}
	wantFirst := uint(1)
	for _, piece := range q.retry {
		if !piece.piece || !piece.queued || piece.done {
			t.Fatalf("invalid rescue piece %+v", piece)
		}
		if piece.first != wantFirst {
			t.Fatalf("piece starts at %d, want %d", piece.first, wantFirst)
		}
		wantFirst = piece.last + 1
	}
	if wantFirst != 1001 {
		t.Fatalf("pieces end at %d, want 1001", wantFirst)
	}
	if q.open != fastRescueParts || q.coverageOpen != fastRescueParts {
		t.Fatalf("coverage after split: open %d coverageOpen %d", q.open, q.coverageOpen)
	}

	for len(q.retry) > 0 {
		batch := q.take(1)
		if len(batch) != 1 {
			t.Fatalf("rescue take returned %d items", len(batch))
		}
		finishReq(q, batch, []bool{false}, context.DeadlineExceeded)
	}
	if q.failed != fastRescueParts || q.failedArticles != 1000 {
		t.Fatalf("dropped coverage: %d ranges, %d articles", q.failed, q.failedArticles)
	}
	if !q.stopped {
		t.Fatal("queue did not stop after the rescue pieces were given up")
	}
}

// a chunk that never gets an answer is given up after the stall time, nothing waits forever
func TestFastScanAbortsDeadChunk(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 2*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.deadChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	t0 := time.Now()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	t.Logf("done after %s", time.Since(t0).Round(time.Millisecond))
	if time.Since(t0) > 30*time.Second {
		t.Fatal("waited too long for the dead chunk")
	}
}

// a large post far from the center: the coarse probe grid hits it, and the scan goes on
// from there instead of reading everything in between
func TestFastScanProbing(t *testing.T) {
	f := newFakeNNTP()
	f.total = 600000
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 500000, StopWhenComplete: true, ProbeSpacing: 10000, // a probe at 70,000: the post spans 70,010-70,195
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	// outward from 500,000 the scan would read ~860,000 (all) before reaching 70,000
	if a := f.xhdrArts.Load(); a > 250000 {
		t.Fatalf("read %d articles via XHDR: the probe hit did not move the scan", a)
	}
	t.Logf("XHDR articles %d", f.xhdrArts.Load())
}

// phase 2: an overview range that hangs midway is sent again and the NZB is complete
// the overview heartbeat: a copy that delivered lines before it died leaves
// coverage, so the next copy resumes after them instead of re-reading - and its
// data feeds the outage detection, without which every dead connection in
// phase 2 would look like a server outage
func TestFastOverviewsCoverageResumesAfterDeliveredLines(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.overHang = 70047 // lines for 70010-70046, then silence
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	resumed := false
	for _, r := range f.xoverRanges {
		if r[0] >= 70047 && r[0] <= 70158 {
			resumed = true
		}
	}
	if !resumed {
		t.Fatalf("no XOVER copy resumed after the delivered prefix: %v", f.xoverRanges)
	}
}

func TestFastOverviewsHedged(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.overHang = 70047
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if f.xoverReqs.Load() < 2 {
		t.Fatalf("hanging overview range was not sent again (%d XOVER)", f.xoverReqs.Load())
	}
}

func TestFastQueueProbeFailureIsNotDroppedCoverage(t *testing.T) {
	probe := &fastItem{first: 1, last: 100, probe: true}
	q := newFastQueue(nil, []*fastItem{probe}, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	finishReq(q, items, make([]bool, len(items)), context.DeadlineExceeded)
	if q.failed != 0 {
		t.Fatalf("failed probe counted as dropped coverage: %d", q.failed)
	}
	if q.open != 0 {
		t.Fatalf("probe still open: %d", q.open)
	}

	chunk := &fastItem{first: 1, last: 100}
	q = newFastQueue([]*fastItem{chunk}, nil, 0)
	items = q.take(1)
	finishReq(q, items, make([]bool, len(items)), context.DeadlineExceeded)
	if q.failed != 1 {
		t.Fatalf("failed chunk not counted as dropped coverage: %d", q.failed)
	}
}

// every request dying while nothing arrives anywhere is the server's fault,
// not the ranges': the failures pause the sends for a growing moment but do not
// burn the ranges' retries, so the scan resumes when the server answers again
func TestFastScanTransientOutageKeepsRetries(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 2*time.Second) // outage window 6 s
	f := newFakeNNTP()
	f.hangChunk = 0
	f.noCompress = true
	var calls atomic.Int64
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		switch n := calls.Add(1); {
		case n == 1:
			return 100, false, true, nil // a part arrives, then the line dies: good is set
		case n <= 7:
			return 0, false, true, nil // the outage: everything drops, the probe too
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	if err != nil {
		t.Fatalf("scan failed across a transient outage: %v", err)
	}
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects after the outage, want all 2500", got)
	}
	// the drops cost the range nothing: every request after the partial read is
	// a plain retry of the unread rest - never a rescue piece (single-article
	// requests are the alive probe)
	for _, r := range f.subjectRequests() {
		if r != [2]int{1, 2500} && r != [2]int{101, 2500} && r[0] != r[1] {
			t.Fatalf("the outage burned the range's retries into a split: %v", r)
		}
	}
}

// a server that answers nothing at all ends the scan as errServerDown once the
// outage window has passed - not as a pile of failed ranges
func TestFastScanDeadServerIsOutage(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 1*time.Second) // outage window 3 s
	f := newFakeNNTP()
	f.hangChunk = 0
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		return 0, false, true, nil // every answer dies on the wire
	}
	ds, done := newTestSearch(t, f)
	defer done()
	_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	if !errors.Is(err, errServerDown) {
		t.Fatalf("scan error = %v, want errServerDown", err)
	}
}

func TestClassifyError(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want failKind
	}{
		{context.Canceled, failRange},
		{context.DeadlineExceeded, failRange},
		{nntp.Error{Code: 423, Msg: "no such article"}, failRange},
		{nntp.Error{Code: 430, Msg: "no such article"}, failRange},
		{nntp.Error{Code: 400, Msg: "service discontinued"}, failServer},
		{nntp.Error{Code: 502, Msg: "no permission"}, failServer},
		{nntp.Error{Code: 503, Msg: "internal error"}, failServer},
		{nntp.Error{Code: 480, Msg: "auth required"}, failFinal},
		{nntp.Error{Code: 500, Msg: "command not understood"}, failFinal},
		{nntp.Error{Code: 501, Msg: "unknown command"}, failFinal},
		{io.EOF, failServer},
		{nntp.ProtocolError("connection closed"), failServer},
		{fmt.Errorf("anything else"), failServer},
	} {
		if got := classifyError(tc.err); got != tc.want {
			t.Errorf("classifyError(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

// cancellation interrupts requests in flight instead of waiting for the stall timeout
func TestFastScanCancellationInterruptsRequests(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 30*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.deadChunk = 100001
	ctx, cancel := context.WithCancel(context.Background())
	ds, done := newTestSearchContext(t, f, ctx)
	defer done()

	finished := make(chan error, 1)
	go func() {
		_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
		finished <- err
	}()
	time.Sleep(200 * time.Millisecond)
	cancel()

	select {
	case err := <-finished:
		if !errors.Is(err, ErrMessageScannerCancelled) {
			t.Fatalf("scan returned %v, want cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scan was not interrupted by cancellation")
	}
}

func TestFastQueueRequeueWithoutConnectionDoesNotConsumeRetry(t *testing.T) {
	chunk := &fastItem{first: 1, last: 100}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)
	items := q.take(1)
	if len(items) != 1 {
		t.Fatalf("take returned %d items", len(items))
	}
	q.requeue(items)
	if q.failed != 0 || chunk.fails != 0 {
		t.Fatalf("connection failure counted as range failure: failed=%d fails=%d", q.failed, chunk.fails)
	}
	if again := q.take(1); len(again) != 1 || again[0] != chunk {
		t.Fatalf("chunk was not queued again: %+v", again)
	}
}

// connection acquisition errors are retried without dropping coverage, but a
// permanently closed pool must still make the scan fail instead of looping.
func TestFastScanConnectionFailureReturnsError(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	cfg := ds.config
	cfg.Connections = 2
	cfg.OverviewRetries = 1
	if err := ds.SetConfig(cfg); err != nil {
		t.Fatal(err)
	}
	ds.pool.Close()

	t0 := time.Now()
	_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000}, nil)
	if err == nil || errors.Is(err, ErrMessageScannerCancelled) || !strings.Contains(err.Error(), "acquiring a scanning connection") {
		t.Fatalf("scan returned %v, want a connection acquisition error", err)
	}
	if time.Since(t0) > 5*time.Second {
		t.Fatal("connection failure scan took too long")
	}
}

func TestMatchFastSubjectHTMLCleanup(t *testing.T) {
	matcher := newHeaderMatcher("a&b")
	if !matchFastSubject(matcher, []byte(`[1/1] - a&amp;b yEnc (1/1)`)) {
		t.Fatal("HTML-escaped subject did not match")
	}
	if matchFastSubject(matcher, []byte(`[1/1] - noise yEnc (1/1)`)) {
		t.Fatal("noise subject matched")
	}
}

func TestCompletenessRejectsImpossibleCounters(t *testing.T) {
	c := &completeness{posts: map[string]*postFiles{}}
	c.add(`[1/1] - "x.part1.rar" yEnc (0/2)`)
	c.add(`[1/1] - "x.part1.rar" yEnc (3/2)`)
	c.add(`[0/1] - "x.part1.rar" yEnc (1/2)`)
	c.add(`[2/1] - "x.part1.rar" yEnc (2/2)`)
	c.add(`[1/1] - "x.part1.rar" yEnc (1/2)`)
	if c.complete() {
		t.Fatal("impossible counters satisfied completeness")
	}
	c.add(`[1/1] - "x.part1.rar" yEnc (2/2)`)
	if !c.complete() {
		t.Fatal("valid counters did not satisfy completeness")
	}
}

func TestFastQueueProbesDoNotExtendFinishedCoverage(t *testing.T) {
	chunk := &fastItem{first: 1, last: 100}
	probe := &fastItem{first: 50, last: 60, probe: true}
	q := newFastQueue([]*fastItem{chunk}, []*fastItem{probe}, 0)

	probeBatch := q.take(1)
	if len(probeBatch) != 1 || !probeBatch[0].probe {
		t.Fatalf("first batch is not the probe: %+v", probeBatch)
	}
	probeReq := &fastReq{items: probeBatch}
	q.start(probeReq)
	chunkBatch := q.take(1)
	if len(chunkBatch) != 1 || chunkBatch[0].probe {
		t.Fatalf("second batch is not the chunk: %+v", chunkBatch)
	}
	chunkReq := &fastReq{items: chunkBatch}
	q.start(chunkReq)

	if reuse := q.finish(chunkReq, []bool{true}, nil, func(string) {}); !reuse {
		t.Fatal("successful chunk request was not reusable")
	}
	if !q.stopped {
		t.Fatal("queue did not stop after chunk coverage finished")
	}
	if probeReq.cancelled {
		t.Fatal("unfinished probe was cancelled instead of read out")
	}
	if !q.draining {
		t.Fatal("queue is not draining after coverage finished")
	}
}

// a hit found by the scan itself (not by a probe) reorders the remaining
// chunks around it, as a probe hit does: the chunks nearest the hit come first.
func TestFastQueueScanHitRecenter(t *testing.T) {
	// 600,000 articles -> 120 chunks, first sorted by distance to center 100,000
	var chunks []*fastItem
	for a := uint(1); a <= 600000; a += fastChunk {
		chunks = append(chunks, &fastItem{first: a, last: a + fastChunk - 1})
	}
	sort.SliceStable(chunks, func(i, j int) bool {
		return absDiff(chunkMid(chunks[i]), 100000) < absDiff(chunkMid(chunks[j]), 100000)
	})
	q := newFastQueue(chunks, nil, 3)

	// consume until the chunk holding the hit article 60,010 has been sent
	for {
		batch := q.take(2)
		for _, it := range batch {
			if it.first <= 60010 && 60010 <= it.last {
				goto sent
			}
		}
	}
sent:
	q.recenter(60010)

	// the remaining chunks now come out in order of their distance to the hit:
	// the post's other chunks (40,001-45,000 and 20,001-25,000) arrive within
	// the first takes, not interleaved with far-side chunks up to article 600,000
	dist := func(it *fastItem) int {
		m := int(chunkMid(it)) - 60010
		return max(m, -m)
	}
	seen := map[uint]bool{}
	lastDist, popped := -1, 0
	for popped < 12 {
		batch := q.take(1)
		if len(batch) == 0 {
			t.Fatal("queue ran dry")
		}
		it := batch[0]
		if d := dist(it); d < lastDist {
			t.Fatalf("chunk %d-%d at distance %d came after distance %d", it.first, it.last, d, lastDist)
		} else {
			lastDist = d
		}
		seen[it.first] = true
		popped++
	}
	if !seen[40001] || !seen[20001] {
		t.Fatalf("post chunks not pulled forward: %v", seen)
	}
}

// TestFastChunkSweep measures scan time and subject traffic at different chunk
// sizes under a latency model fitted from a measured provider (roughly 0.5 s
// fixed per request plus ~61 us per line). Run with NZBLNK_SWEEP=1.
func TestFastChunkSweep(t *testing.T) {
	if os.Getenv("NZBLNK_SWEEP") == "" {
		t.Skip("set NZBLNK_SWEEP=1 to run the chunk-size sweep")
	}
	quickTimes(t, 4*time.Second, 20*time.Second)
	fit := func(lines int) time.Duration {
		return 490*time.Millisecond + time.Duration(lines)*61*time.Microsecond
	}
	for _, spacing := range []int{37, 500, 3000} {
		for _, chunk := range []uint{1000, 2500, 5000, 10000, 20000} {
			f := newFakeNNTP()
			f.hits = map[int]string{}
			post := []struct {
				name string
				segs int
			}{{"secret.part1.rar", 2}, {"secret.part2.rar", 2}, {"secret.par2", 1}}
			n := 70010
			for i, p := range post {
				for s := 1; s <= p.segs; s++ {
					f.hits[n] = fmt.Sprintf(`[%d/3] - "%s" yEnc (%d/%d)`, i+1, p.name, s, p.segs)
					n += spacing
				}
			}
			f.subjectDelay = func(a, b int) time.Duration { return fit(b - a + 1) }
			ds, done := newTestSearch(t, f)
			old := fastSearchChunk
			fastSearchChunk = chunk
			start := time.Now()
			nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
				Center: 75000, StopWhenComplete: true,
			}, func() {})
			elapsed := time.Since(start)
			fastSearchChunk = old
			done()
			if err != nil {
				t.Fatal(err)
			}
			checkPost(t, nzbs)
			t.Logf("post span ~%d, chunk %5d: scan %6.1fs, XHDR reqs %d, articles %d",
				5*spacing, chunk, elapsed.Seconds(), f.xhdrCalls.Load(), f.xhdrArts.Load())
		}
	}
	// full scan: coverage fixed at the whole group, only request count changes
	for _, chunk := range []uint{1000, 2500, 5000, 10000, 20000} {
		f := newFakeNNTP()
		f.subjectDelay = func(a, b int) time.Duration { return fit(b - a + 1) }
		ds, done := newTestSearch(t, f)
		old := fastChunk
		fastChunk = chunk
		start := time.Now()
		_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
			Center: 75000, StopWhenComplete: false,
		}, func() {})
		elapsed := time.Since(start)
		fastChunk = old
		done()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("full scan, chunk %5d: scan %6.1fs, XHDR reqs %d, articles %d",
			chunk, elapsed.Seconds(), f.xhdrCalls.Load(), f.xhdrArts.Load())
	}
}

// When the scan completes with answers still in flight, it does not wait for
// them to read out: the drains finish in the background while the scan result
// is already being built. A drain stuck mid-answer must not block the scan end.
// Once nothing new is left to send, a silent chunk is doubled after the short
// idle threshold, not the regular hedge time: the tail waits on it anyway.
func TestFastQueueIdleHedge(t *testing.T) {
	quickTimes(t, 400*time.Millisecond, 20*time.Second) // idle hedge: 100ms
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	// silent longer than the idle threshold but not the hedge time
	q.mu.Lock()
	r.items[0].sent = time.Now().Add(-200 * time.Millisecond)
	r.sentAt, r.lastData = r.items[0].sent, r.items[0].sent
	q.mu.Unlock()

	start := time.Now()
	batch2 := q.take(1)
	if len(batch2) != 1 || batch2[0] != chunk {
		t.Fatalf("no idle-hedge copy handed out at the tail: %v", batch2)
	}
	// the copy comes out at the idle time, not when the regular hedge time (400ms
	// of silence) would fire
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("idle-hedge copy waited %v, near the regular hedge time", took)
	}
}

// While new work remains, the same silent chunk keeps the regular hedge time:
// the shorter threshold is only for the tail.
func TestFastQueueNoIdleHedgeWithPendingWork(t *testing.T) {
	quickTimes(t, 400*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	pending := &fastItem{first: 2501, last: 5000, queued: true}
	q := newFastQueue([]*fastItem{chunk, pending}, nil, 0)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	q.mu.Lock()
	r.items[0].sent = time.Now().Add(-200 * time.Millisecond)
	q.mu.Unlock()

	// pending work exists: take hands it out instead of doubling the silent chunk
	batch2 := q.take(1)
	if len(batch2) != 1 || batch2[0] != pending {
		t.Fatalf("expected the pending chunk, got %v", batch2)
	}
	if r.items[0].hedged {
		t.Fatal("silent chunk was doubled although new work remained")
	}
}

// A chunk even the newest copy heard nothing from is declared dead once it was
// doubled: its copies are cancelled instead of waiting out the stall timeout.
func TestFastQueueReapDeadChunk(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second) // dead-after: 600ms
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 3)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)
	batch2 := q.take(1)
	r2 := &fastReq{items: batch2}
	q.start(r2) // a second copy is out

	q.mu.Lock()
	chunk.sent = time.Now().Add(-time.Second) // silent past dead-after since doubled
	q.reap()
	q.mu.Unlock()

	if !chunk.dead {
		t.Fatal("black-hole chunk was not declared dead")
	}
	if !r.cancelled || !r2.cancelled {
		t.Fatal("reaped chunk's copies were not cancelled")
	}
}

// A lone copy gets twice the time before it is reaped.
func TestFastQueueReapLoneCopyNeedsTwice(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 3)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	q.mu.Lock()
	chunk.sent = time.Now().Add(-700 * time.Millisecond) // past dead-after, not twice it
	q.reap()
	if chunk.dead {
		t.Fatal("lone copy reaped after dead-after instead of twice it")
	}
	chunk.sent = time.Now().Add(-1300 * time.Millisecond) // past twice dead-after
	q.reap()
	q.mu.Unlock()
	if !chunk.dead {
		t.Fatal("lone copy not reaped after twice dead-after")
	}
	if !r.cancelled {
		t.Fatal("reaped lone copy was not cancelled")
	}
}

// A chunk reaped while its copies read nothing is retried in pieces, and the
// scan keeps going.
func TestFastScanBlackHoleChunkIsReadInPieces(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	old := fastChunk
	fastChunk = 2500
	t.Cleanup(func() { fastChunk = old })
	f := newFakeNNTP()
	f.hangChunk = 0
	never := make(chan struct{})
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		if a == 95001 && b == 97500 {
			return 0, false, false, never // zero lines, then silence forever
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	start := time.Now()
	_, err := ds.FastMessageScanner("SECRET", 90001, 100000, FastScanOptions{Center: 95000}, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	// the black-hole chunk is given up via pieces, not stalled for a minute:
	// without the reaper its copies each wait out the stall timeout
	if elapsed > 12*time.Second {
		t.Fatalf("scan took %v: the black-hole chunk was not reaped", elapsed)
	}
	// its range was re-asked split into pieces
	var asks [][2]int
	for _, r := range f.subjectRequests() {
		if r[0] >= 95001 && r[1] <= 97500 {
			asks = append(asks, r)
		}
	}
	pieces := 0
	for _, r := range asks {
		if r[1]-r[0]+1 < 2500 {
			pieces++
		}
	}
	if pieces == 0 {
		t.Fatalf("black-hole range was not retried in pieces: %v", asks)
	}
}

func TestFastScanCompletionDoesNotWaitForDrains(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	d := fastDrain
	fastDrain = 10 * time.Second // a synchronous scan end would wait this out measurably
	t.Cleanup(func() { fastDrain = d })

	f := newFakeNNTP()
	f.hangChunk = 0
	never := make(chan struct{})
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		if b < 65001 || a > 80000 {
			// chunks away from the post stall mid-answer: their connections cannot
			// finish draining, while the post chunk and its pipelined neighbours can
			return 50, false, false, never
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	start := time.Now()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	elapsed := time.Since(start)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	if elapsed > 5*time.Second {
		t.Fatalf("scan end waited %v although drains were still stuck", elapsed)
	}
}

// The drained connections come back clean, so the scan end does not cost a
// round of cuts and re-dials: the server sees roughly the initial pool only.
func TestFastScanCompletionReusesDrainedConnections(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	checkPost(t, nzbs)
	t.Logf("server accepted %d connections", f.accepted.Load())
	if got := f.accepted.Load(); got > 12 {
		t.Fatalf("server accepted %d connections: scan-end cuts forced re-dials", got)
	}
}

// A copy that stalls after delivering part of its chunk is hedged after the
// articles already received, not at the chunk start; the overlapping copies
// deliver every article exactly once.
func TestFastScanHedgeResumesAfterReceived(t *testing.T) {
	quickTimes(t, 500*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	var stalled atomic.Bool
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		if a == 1 && b == 2500 && stalled.CompareAndSwap(false, true) {
			return 1000, false, false, nil // 1000 lines, then silence
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	if err != nil {
		t.Fatal(err)
	}
	// exactly once: 2500 articles exist, overlapping copies delivered 2500 lines
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects, want exactly 2500", got)
	}
	// the hedge copied only the unread rest: 2500 + 1500 requested, not 2500 + 2500
	if got := f.xhdrArts.Load(); got != 4000 {
		t.Fatalf("server was asked for %d articles, want 4000 (2500 + resumed 1500)", got)
	}
	var hedgeRange [2]int
	for _, r := range f.subjectRequests() {
		if r[0] != 1 {
			hedgeRange = r
		}
	}
	if hedgeRange != [2]int{1001, 2500} {
		t.Fatalf("hedge read %v, want [1001 2500]", hedgeRange)
	}
}

// A copy whose connection drops after delivering part of its chunk is retried
// after the articles already received, at the beginning, middle and end of a chunk.
func TestFastScanRetryResumesAfterFailure(t *testing.T) {
	quickTimes(t, 500*time.Millisecond, 20*time.Second)
	for _, dropAfter := range []int{0, 1250, 2499} {
		t.Run("", func(t *testing.T) {
			f := newFakeNNTP()
			f.hangChunk = 0
			f.noCompress = true // plain answers are not recovered inside the library
			var dropped atomic.Bool
			f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
				if a == 1 && b == 2500 && dropped.CompareAndSwap(false, true) {
					return dropAfter, false, true, nil // some lines, then the connection drops
				}
				return -1, false, false, nil
			}
			ds, done := newTestSearch(t, f)
			defer done()
			_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
			if err != nil {
				t.Fatal(err)
			}
			if got := ds.GetLinesRead(); got != 2500 {
				t.Fatalf("read %d subjects, want exactly 2500", got)
			}
			wantStart := 1 + dropAfter
			reqs := f.subjectRequests()
			if len(reqs) < 2 {
				t.Fatalf("drop after %d: only %d requests, want the dropped one and a retry", dropAfter, len(reqs))
			}
			if reqs[0] != [2]int{1, 2500} {
				t.Fatalf("drop after %d: first request %v, want [1 2500]", dropAfter, reqs[0])
			}
			if reqs[1] != [2]int{wantStart, 2500} {
				t.Fatalf("drop after %d: retry read %v, want [%d 2500]", dropAfter, reqs[1], wantStart)
			}
			for _, r := range reqs[2:] {
				if r[0] < wantStart {
					t.Fatalf("drop after %d: request %v re-reads already received articles", dropAfter, r)
				}
			}
		})
	}
}

// A chunk whose copies first deliver a part and then fail outright is split
// after the articles already received: the rescue pieces read only the unread
// rest, and coverage completes through them.
func TestFastScanRescueSplitsOnlyUnreadRest(t *testing.T) {
	quickTimes(t, 500*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.noCompress = true
	// a refusal of this range only: it counts against the chunk even while
	// the outage detection watches the server - a 503 would not
	f.refuseCode = 430
	var mu atomic.Int64 // overlapping requests: first drops with progress, the next four refuse
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		if a >= 1 && b <= 2500 {
			switch n := mu.Add(1); {
			case n == 1:
				return 1000, false, true, nil // 1000 lines, then the connection drops
			case n <= 5:
				return 0, true, false, nil // then no answer at all, four times
			}
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects, want exactly 2500", got)
	}
	// after the partial copy the failing retries never read anything: the chunk is
	// split into pieces that start after the received prefix, never before it
	var pieceReqs [][2]int
	for _, r := range f.subjectRequests() {
		// a single-article request is the outage alive probe re-reading a
		// delivered article, not a rescue piece
		if r[1]-r[0]+1 < 1500 && r[0] != r[1] {
			pieceReqs = append(pieceReqs, r)
		}
	}
	if len(pieceReqs) == 0 {
		t.Fatal("no rescue piece requests at all")
	}
	for _, r := range pieceReqs {
		if r[0] < 1001 {
			t.Fatalf("piece %v re-reads already received articles", r)
		}
	}
	// the pieces tile the unread rest exactly: starting at 1001 (after the
	// received prefix), without gaps, together ending at 2500
	seen := map[[2]int]bool{}
	var distinct [][2]int
	for _, r := range pieceReqs {
		if !seen[r] {
			seen[r] = true
			distinct = append(distinct, r)
		}
	}
	for i := 1; i < len(distinct); i++ { // insertion sort by start
		for j := i; j > 0 && distinct[j][0] < distinct[j-1][0]; j-- {
			distinct[j], distinct[j-1] = distinct[j-1], distinct[j]
		}
	}
	if distinct[0][0] != 1001 {
		t.Fatalf("first piece starts at %d, want 1001 (after the received prefix)", distinct[0][0])
	}
	coveredEnd := 1000
	for _, r := range distinct {
		if r[0] != coveredEnd+1 {
			t.Fatalf("piece %v does not continue after %d", r, coveredEnd)
		}
		coveredEnd = r[1]
	}
	if coveredEnd != 2500 {
		t.Fatalf("pieces cover up to %d, want 2500", coveredEnd)
	}
	t.Logf("requests: %v", f.subjectRequests())
}

// the coverage union: spans of ended and of in-flight copies merge only without a gap
func TestFastItemCovered(t *testing.T) {
	newItem := func() *fastItem { return &fastItem{first: 1, last: 2500} }

	t.Run("no copies", func(t *testing.T) {
		if got := newItem().covered(); got != 0 {
			t.Fatalf("covered %d, want 0", got)
		}
	})
	t.Run("finished spans merge contiguously", func(t *testing.T) {
		it := newItem()
		it.finished = [][2]uint{{1, 1000}, {1001, 2000}}
		if got := it.covered(); got != 2000 {
			t.Fatalf("covered %d, want 2000", got)
		}
	})
	t.Run("a gap is not covered", func(t *testing.T) {
		it := newItem()
		it.finished = [][2]uint{{1001, 2500}} // the head is missing
		if got := it.covered(); got != 0 {
			t.Fatalf("covered %d, want 0 (the gap at the head covers nothing)", got)
		}
		it.finished = [][2]uint{{1, 500}, {501, 1000}, {1002, 2500}} // gap at 1001
		if got := it.covered(); got != 1000 {
			t.Fatalf("covered %d, want 1000 (the span behind the gap does not count)", got)
		}
	})
	t.Run("in-flight copies count up to their last line", func(t *testing.T) {
		it := newItem()
		r := &fastReq{items: []*fastItem{it}, starts: []uint{1001}, readTos: []uint{1800}}
		it.reqs = []*fastReq{r}
		it.finished = [][2]uint{{1, 1000}}
		if got := it.covered(); got != 1800 {
			t.Fatalf("covered %d, want 1800", got)
		}
	})
	t.Run("a completed copy covers the articles the server does not have", func(t *testing.T) {
		it := newItem()
		// copy read [1, 2500] completely: the span closes the range although the
		// articles 2000-2500 did not exist and no line for them ever arrived
		it.finished = [][2]uint{{1, 2500}}
		if got := it.covered(); got != 2500 {
			t.Fatalf("covered %d, want 2500", got)
		}
	})
}

// cancellation while several copies of a chunk are in flight (run with -race)
func TestFastScanCancelWithHedgesInFlight(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.noCompress = true
	// every chunk stalls after a few lines: the scan hedges, and cancellation
	// hits requests in flight everywhere
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		return 100, false, false, nil
	}
	ctx, cancel := context.WithCancel(context.Background())
	ds, done := newTestSearchContext(t, f, ctx)
	defer done()

	finished := make(chan error, 1)
	go func() {
		_, err := ds.FastMessageScanner("SECRET", 1, 20000, FastScanOptions{Center: 10000}, nil)
		finished <- err
	}()
	time.Sleep(700 * time.Millisecond) // hedges are out by then
	cancel()

	select {
	case err := <-finished:
		if !errors.Is(err, ErrMessageScannerCancelled) {
			t.Fatalf("scan returned %v, want cancellation", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scan was not interrupted by cancellation")
	}
}

// a compressed stream that drops in the middle: the lines before the drop count
// as received (the connection is dead, there is nothing to recover with), and the
// retry continues after them instead of reading the whole chunk again
func TestFastScanCompressedDropResumesAfterReceived(t *testing.T) {
	quickTimes(t, 500*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	var dropped atomic.Bool
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		if a == 1 && b == 2500 && dropped.CompareAndSwap(false, true) {
			return 1000, false, true, nil // a compressed stream cut after 1000 lines
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects, want exactly 2500", got)
	}
	reqs := f.subjectRequests()
	if len(reqs) < 2 {
		t.Fatalf("only %d requests, want the cut one and a retry", len(reqs))
	}
	// the retry starts after the last line delivered before the cut, not at 1:
	// compression buffering may cost a few lines at the cut edge, but never hundreds
	if reqs[1][0] <= 1 || reqs[1][0] > 1001 {
		t.Fatalf("retry starts at %d, want within (1, 1001]", reqs[1][0])
	}
	if reqs[1][1] != 2500 {
		t.Fatalf("retry reads up to %d, want 2500", reqs[1][1])
	}
	t.Logf("requests: %v", reqs)
}

// exactly once, deterministically: the stalled first copy continues while the
// hedge is still reading, so both deliver the overlap at the same time; the
// sink still sees every article exactly once
func TestFastScanOverlappingCopiesDeliverExactlyOnce(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.noCompress = true // gated continuations are plain
	gateA := make(chan struct{})
	gateB := make(chan struct{})
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		switch a {
		case 1:
			return 1000, false, false, gateA // the original stalls after 1000 lines
		case 1001:
			return 500, false, false, gateB // the hedge stalls after its first 500
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	finished := make(chan error, 1)
	go func() {
		_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
		finished <- err
	}()
	// wait for the hedge to be out: two requests, the second starting at 1001
	deadline := time.Now().Add(5 * time.Second)
	for {
		reqs := f.subjectRequests()
		if len(reqs) >= 2 {
			if reqs[1] != [2]int{1001, 2500} {
				t.Fatalf("hedge read %v, want [1001 2500]", reqs[1])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("no hedge copy was sent, requests: %v", reqs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	// the hedge is parked after 1001-1500; the original now continues and reads
	// the chunk whole: 1001-1500 arrives a second time while the hedge is parked
	close(gateA)
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("scan did not finish after the original copy continued")
	}
	close(gateB) // release the parked server handler
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects, want exactly 2500 although both copies delivered the overlap", got)
	}
}

// a copy that delivered the rest of its chunk but whose connection dropped before
// the end of the answer still completes the chunk: the copies before it had read
// the head, so nothing is read again
func TestFastScanCoverageCompleteDespiteCopyFailure(t *testing.T) {
	quickTimes(t, 300*time.Millisecond, 20*time.Second)
	f := newFakeNNTP()
	f.hangChunk = 0
	f.noCompress = true
	var once atomic.Bool
	f.subjectHook = func(a, b int) (int, bool, bool, <-chan struct{}) {
		switch {
		case a == 1:
			return 1000, false, false, nil // the original stalls after 1000 lines
		case a == 1001 && once.CompareAndSwap(false, true):
			return 1500, false, true, nil // the hedge delivers the whole rest, then drops
		}
		return -1, false, false, nil
	}
	ds, done := newTestSearch(t, f)
	defer done()
	finished := make(chan error, 1)
	go func() {
		_, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
		finished <- err
	}()
	select {
	case err := <-finished:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("scan did not finish")
	}
	if got := ds.GetLinesRead(); got != 2500 {
		t.Fatalf("read %d subjects, want exactly 2500", got)
	}
	// exactly the original and the hedge: coverage completed although the hedge's
	// answer never terminated, so no third request re-reads anything
	if reqs := f.subjectRequests(); len(reqs) != 2 {
		t.Fatalf("%d requests %v, want exactly 2 (coverage completes despite the copy failure)", len(reqs), reqs)
	}
}

// dropped coverage counts only the articles no copy delivered: a chunk given up
// after its first 1000 articles were read drops 1500, not the whole 2500
func TestFastQueueFailedArticlesCountOnlyUnread(t *testing.T) {
	chunk := &fastItem{first: 1, last: 2500, piece: true} // a piece is given up, not split again
	q := newFastQueue([]*fastItem{chunk}, nil, 0)

	// a copy reads 1-1000, then fails: its span covers the prefix
	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)
	q.mu.Lock()
	r.readTos[0] = 1000
	it := batch[0]
	it.set(500) // delivered bits, as the scan callback would record them
	it.set(1000)
	q.mu.Unlock()
	q.finish(r, []bool{false}, context.DeadlineExceeded, func(string) {})

	// the copy delivered a part, so its failure does not count and the chunk is retried
	if chunk.done {
		t.Fatal("chunk was given up although its copy made progress")
	}
	if q.failedArticles != 0 {
		t.Fatalf("failedArticles %d before any give-up, want 0", q.failedArticles)
	}

	// the retry starts at 1001 and reads nothing: now the failure counts, and
	// with retries = 0 the chunk is given up - but only the unread rest counts
	batch = q.take(1)
	r = &fastReq{items: batch}
	q.start(r)
	if r.starts[0] != 1001 {
		t.Fatalf("retry starts at %d, want 1001", r.starts[0])
	}
	q.finish(r, []bool{false}, context.DeadlineExceeded, func(string) {})
	if !chunk.done {
		t.Fatal("chunk was not given up")
	}
	if q.failedArticles != 1500 {
		t.Fatalf("failedArticles %d, want 1500 (2500 minus the 1000 read)", q.failedArticles)
	}
}

// at natural completion a copy with little unread is read out (not cancelled),
// one with a nearly full answer ahead of it is cut: the grace is cheaper there
func TestFastQueueSoftStopDrainsInFlight(t *testing.T) {
	chunk := &fastItem{first: 1, last: 2500}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	// a second copy of the same chunk
	q.mu.Lock()
	chunk.hedged = false
	q.mu.Unlock()
	batch2 := q.take(1)
	if len(batch2) != 1 {
		t.Fatalf("no hedge copy handed out: %v", batch2)
	}
	r2 := &fastReq{items: batch2}
	q.start(r2)

	q.softStop()
	if !q.stopped || !q.draining {
		t.Fatal("soft stop did not leave the queue stopped and draining")
	}
	// no copy is cancelled: every answer in flight is read out so its
	// connection returns to the pool clean instead of counting server-side
	if r.cancelled || r2.cancelled {
		t.Fatal("soft stop cancelled a copy instead of draining it")
	}

	// take hands nothing out once the scan drains
	if batch3 := q.take(1); batch3 != nil {
		t.Fatalf("take handed out work while draining: %v", batch3)
	}

	// a hard stop still cancels what is in flight
	q2 := newFastQueue([]*fastItem{{first: 1, last: 100}}, nil, 0)
	b3 := q2.take(1)
	r3 := &fastReq{items: b3}
	q2.start(r3)
	q2.stop()
	if !r3.cancelled {
		t.Fatal("hard stop did not cancel the copy in flight")
	}
	if q2.draining {
		t.Fatal("hard stop left the queue in drain mode")
	}
}

// A chunk that is still receiving lines, but slowly, is taken over at the scan
// tail once it has run twice the typical chunk time: it never goes silent, so
// the silence hedge alone would never fire for it.
func TestFastQueueSlowTalkerHedgedAtTail(t *testing.T) {
	quickTimes(t, 400*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	q.mu.Lock()
	// the chunk has run for 300ms and its last line arrived just now: never
	// silent, but way past twice the typical 100ms chunk time
	chunk.sent = time.Now().Add(-300 * time.Millisecond)
	chunk.lastData = time.Now()
	q.typical = 100 * time.Millisecond
	q.mu.Unlock()

	start := time.Now()
	batch2 := q.take(1)
	if len(batch2) != 1 || batch2[0] != chunk {
		t.Fatalf("slow-talking chunk was not taken over at the tail: %v", batch2)
	}
	if took := time.Since(start); took > 250*time.Millisecond {
		t.Fatalf("takeover waited %v although the chunk was already past twice the typical time", took)
	}
}

// While the chunk is fast enough - within twice the typical time - or new work
// remains, a talking chunk is not doubled.
func TestFastQueueSlowTalkerNotHedgedWhenFastOrBusy(t *testing.T) {
	quickTimes(t, 400*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	pending := &fastItem{first: 2501, last: 5000, queued: true}
	q := newFastQueue([]*fastItem{chunk, pending}, nil, 0)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	q.mu.Lock()
	chunk.sent = time.Now().Add(-300 * time.Millisecond)
	chunk.lastData = time.Now()
	q.typical = 100 * time.Millisecond
	q.mu.Unlock()

	// pending work: no takeover even past twice the typical time
	if batch2 := q.take(1); len(batch2) != 1 || batch2[0] != pending {
		t.Fatalf("expected the pending chunk, got %v", batch2)
	}
	if chunk.hedged {
		t.Fatal("talking chunk was doubled although new work remained")
	}

	// nothing pending any more, but the chunk is young: within twice the typical.
	// a large typical keeps the elapsed time from growing past the threshold while
	// the test runs - a small one would make the outcome depend on the wall clock
	q.mu.Lock()
	pending.done = true
	chunk.sent = time.Now().Add(-100 * time.Millisecond)
	chunk.lastData = time.Now()
	q.typical = time.Hour
	q.mu.Unlock()
	// hand out nothing: take must block, not double the chunk
	done := make(chan []*fastItem, 1)
	go func() { done <- q.take(1) }()
	select {
	case batch3 := <-done:
		t.Fatalf("young talking chunk was doubled: %v", batch3)
	case <-time.After(300 * time.Millisecond):
	}
	q.stop() // lets the waiting take goroutine return
	<-done
}

// The typical chunk time is the median of the times finished copies needed.
func TestFastQueueTypicalMedian(t *testing.T) {
	quickTimes(t, 400*time.Millisecond, 20*time.Second)
	var items []*fastItem
	for i := 0; i < 4; i++ {
		items = append(items, &fastItem{first: uint(i*100 + 1), last: uint(i*100 + 100), queued: true})
	}
	q := newFastQueue(items, nil, 0)
	// finish the chunks with recorded durations of 100, 200, 300, 400ms: median of
	// the sorted times at index n/2=2 is 300ms (nzblnk-turbo's rule)
	for i, d := range []time.Duration{100, 200, 300, 400} {
		batch := q.take(1)
		r := &fastReq{items: batch}
		q.start(r)
		r.sentAt = time.Now().Add(-d * time.Millisecond)
		r.readTos[0] = items[i].last
		q.finish(r, []bool{true}, nil, func(string) {})
	}
	q.mu.Lock()
	typical := q.typical
	q.mu.Unlock()
	if typical < 290*time.Millisecond || typical > 310*time.Millisecond {
		t.Fatalf("typical = %v, want the median near 300ms", typical)
	}
}

// The scan statistics count the machinery: requests, hedges, retries, reaps.
func TestFastQueueStatsCounters(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 3)

	batch := q.take(1)
	r := &fastReq{items: batch}
	q.start(r)

	q.mu.Lock()
	if q.stats.Requests != 1 {
		t.Fatalf("Requests = %d after the first copy, want 1", q.stats.Requests)
	}
	q.mu.Unlock()

	// the copy stalls and fails: the range is queued again, and its next copy
	// counts as a retry
	q.finish(r, []bool{false}, context.DeadlineExceeded, func(string) {})
	batch2 := q.take(1)
	if len(batch2) != 1 {
		t.Fatalf("no retry copy handed out: %v", batch2)
	}
	r2 := &fastReq{items: batch2}
	q.start(r2)
	q.mu.Lock()
	if q.stats.Retries != 1 || q.stats.Requests != 2 {
		t.Fatalf("Retries = %d, Requests = %d after the re-sent copy, want 1/2", q.stats.Retries, q.stats.Requests)
	}
	// the copy in flight goes silent: a hedge copy goes out. 300ms is past
	// the 200ms hedge time but inside the 600ms dead-after, or the reaper
	// would take the chunk before the hedge can fire
	chunk.sent = time.Now().Add(-300 * time.Millisecond)
	q.mu.Unlock()

	batch3 := q.take(1)
	if len(batch3) != 1 {
		t.Fatalf("no hedge copy handed out: %v", batch3)
	}
	r3 := &fastReq{items: batch3}
	q.start(r3)
	q.mu.Lock()
	if q.stats.Hedges != 1 || q.stats.Requests != 3 {
		t.Fatalf("Hedges = %d, Requests = %d after the hedge copy, want 1/3", q.stats.Hedges, q.stats.Requests)
	}
	// silent past dead-after although doubled: the reaper takes it
	chunk.sent = time.Now().Add(-time.Second)
	q.reap()
	if q.stats.Reaped != 1 {
		t.Fatalf("Reaped = %d, want 1", q.stats.Reaped)
	}
	q.mu.Unlock()
}

// a losing copy is only soft-cancelled: its lines stop counting, but the rest
// of the answer is read out. One that finishes its stream then returns its
// connection reusable although cancelled - only a copy cut in the middle of
// the answer does not.
func TestFastQueueDrainedLoserConnReusable(t *testing.T) {
	chunk := &fastItem{first: 1, last: 100}
	q := newFastQueue([]*fastItem{chunk}, nil, 0)
	items := q.take(1)

	winner := &fastReq{items: items}
	q.start(winner)
	loser := &fastReq{items: items}
	q.start(loser)

	if reuse := q.finish(winner, []bool{true}, nil, func(string) {}); !reuse {
		t.Fatal("clean winner connection not reusable")
	}
	if !loser.cancelled {
		t.Fatal("losing copy not cancelled after the winner closed the range")
	}
	if reuse := q.finish(loser, []bool{true}, nil, func(string) {}); !reuse {
		t.Fatal("losing copy that read its stream out was not reusable")
	}

	// a copy cut mid-answer (error) is not reusable, cancelled or not
	chunk2 := &fastItem{first: 200, last: 300}
	q2 := newFastQueue([]*fastItem{chunk2}, nil, 0)
	items2 := q2.take(1)
	r := &fastReq{items: items2}
	q2.start(r)
	r.cancelled = true
	if reuse := q2.finish(r, []bool{false}, context.DeadlineExceeded, func(string) {}); reuse {
		t.Fatal("cut connection reported reusable")
	}
}

// A reaped copy whose answer was buffered already can still end "complete": the
// lines it read after the cancel were dropped unchecked, so its range must not count
// as read whole. The rest after its last delivered line is read again.
func TestFastQueueReapedCopyEndingCompleteKeepsTheRest(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	chunk := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{chunk}, nil, 3)

	r := &fastReq{items: q.take(1)}
	q.start(r)
	q.mu.Lock()
	r.readTos[0] = 1000 // delivered up to here, then silent
	chunk.sent = time.Now().Add(-2 * time.Second)
	chunk.lastData = chunk.sent
	q.reap()
	q.mu.Unlock()
	if !chunk.dead || !r.cancelled {
		t.Fatal("silent chunk was not reaped")
	}

	q.finish(r, []bool{true}, nil, func(string) {}) // the buffered answer ended cleanly

	q.mu.Lock()
	defer q.mu.Unlock()
	var rest []*fastItem
	for _, it := range q.retry {
		if !it.done {
			rest = append(rest, it)
		}
	}
	if chunk.done && len(rest) == 0 {
		t.Fatal("articles 1001-2500 count as read although the cancelled copy dropped them")
	}
	if len(rest) == 0 || rest[0].first != 1001 || rest[len(rest)-1].last != 2500 {
		t.Fatalf("rest queued again = %v, want pieces of 1001-2500", spans(rest))
	}
}

func spans(its []*fastItem) [][2]uint {
	var out [][2]uint
	for _, it := range its {
		out = append(out, [2]uint{it.first, it.last})
	}
	return out
}

// A request carrying several chunks is not cancelled when one of them completes through
// another copy: it is still reading the others (cutting it lost their rest in benches).
// A copy that carries only completed chunks is cancelled as before.
func TestFastQueueDoneChunkKeepsCopyWithOtherWork(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	x := &fastItem{first: 1, last: 2500, queued: true}
	y := &fastItem{first: 2501, last: 5000, queued: true}
	q := newFastQueue([]*fastItem{x, y}, nil, 3)

	both := &fastReq{items: q.take(2)} // x and y in one pipeline
	q.start(both)
	if len(both.items) != 2 {
		t.Fatalf("took %d chunks, want 2", len(both.items))
	}
	q.mu.Lock()
	x.queued = true // a second copy of x only
	q.mu.Unlock()
	alone := &fastReq{items: []*fastItem{x}}
	q.start(alone)
	q.mu.Lock()
	both.readTos[0], both.readTos[1] = 2500, 3000 // read x whole, now in y
	q.mu.Unlock()

	q.finish(alone, []bool{false}, errors.New("i/o timeout"), func(string) {}) // x closes: both read it

	q.mu.Lock()
	defer q.mu.Unlock()
	if !x.done {
		t.Fatal("x not done although a copy read it whole")
	}
	if both.cancelled {
		t.Fatal("the request reading y was cancelled because x completed")
	}
}

// A pipelined copy still in the middle of the completed chunk is cut as before (it may be
// stuck, with its other chunks waiting behind it); its other chunks are read again.
func TestFastQueueDoneChunkCutsCopyStillInIt(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	x := &fastItem{first: 1, last: 2500, queued: true}
	y := &fastItem{first: 2501, last: 5000, queued: true}
	q := newFastQueue([]*fastItem{x, y}, nil, 3)
	both := &fastReq{items: q.take(2)}
	q.start(both)
	q.mu.Lock()
	x.queued = true
	both.readTos[0] = 1200 // still inside x
	q.mu.Unlock()
	alone := &fastReq{items: []*fastItem{x}}
	q.start(alone)
	q.finish(alone, []bool{true}, nil, func(string) {})
	q.mu.Lock()
	if !both.cancelled {
		q.mu.Unlock()
		t.Fatal("a copy still inside the completed chunk was not cut")
	}
	q.mu.Unlock()
	q.finish(both, []bool{true, true}, nil, func(string) {}) // its buffered answer ends "complete"
	q.mu.Lock()
	defer q.mu.Unlock()
	if y.done {
		t.Fatal("y counts as read although the cut copy delivered none of it")
	}
}

// A slower copy that carries only the completed chunk is still cancelled.
func TestFastQueueDoneChunkCancelsIdleCopy(t *testing.T) {
	quickTimes(t, 200*time.Millisecond, 20*time.Second)
	x := &fastItem{first: 1, last: 2500, queued: true}
	q := newFastQueue([]*fastItem{x}, nil, 3)
	slow := &fastReq{items: q.take(1)}
	q.start(slow)
	q.mu.Lock()
	x.queued = true
	q.mu.Unlock()
	fast := &fastReq{items: []*fastItem{x}}
	q.start(fast)
	q.finish(fast, []bool{true}, nil, func(string) {})
	q.mu.Lock()
	defer q.mu.Unlock()
	if !slow.cancelled {
		t.Fatal("the slower copy of a completed chunk was not cancelled")
	}
}

// hedgeQueue: a queue of three chunks, the first two sent on one connection age ago.
func hedgeQueue(age time.Duration) (*fastQueue, []*fastItem, *fastReq) {
	items := []*fastItem{{first: 1, last: 100}, {first: 101, last: 200}, {first: 201, last: 300}}
	q := newFastQueue(items, nil, 3)
	r := &fastReq{items: q.take(2)}
	q.start(r)
	r.sentAt = time.Now().Add(-age)
	r.lastData = r.sentAt
	for _, it := range r.items {
		it.sent = r.sentAt
	}
	return q, items, r
}

// On a server whose usual answer takes seconds a chunk is copied later than on a fast one.
func TestFastHedgeWaitsForSlowServer(t *testing.T) {
	for _, c := range []struct {
		name         string
		age, typical time.Duration
		copied       bool
	}{
		{"fast server", 5 * time.Second, 500 * time.Millisecond, true},
		{"slow server, usual wait", 5 * time.Second, 3 * time.Second, false},
		{"slow server, too long", 7 * time.Second, 3 * time.Second, true},
		{"very slow server, bounded", 13 * time.Second, 30 * time.Second, true},
	} {
		t.Run(c.name, func(t *testing.T) {
			q, items, _ := hedgeQueue(c.age)
			q.typical = c.typical
			if got := q.take(1)[0] != items[2]; got != c.copied {
				t.Errorf("copied = %v, want %v", got, c.copied)
			}
		})
	}
}

// A chunk behind another one on the same connection is not silent while that one is read.
func TestFastHedgePipelinedChunkWaits(t *testing.T) {
	q, items, r := hedgeQueue(6 * time.Second)
	items[0].lastData = time.Now()
	r.lastData = items[0].lastData
	if got := q.take(1)[0]; got != items[2] {
		t.Errorf("took %d-%d, want the new chunk", got.first, got.last)
	}
}

// A copy that is held up between receiving a hit and recording it: the second copy of the
// range reads it to the end meanwhile, and the hit must not be lost.
func TestFastScanHitOfASlowCopyIsNotLost(t *testing.T) {
	quickTimes(t, 100*time.Millisecond, 20*time.Second)
	fastDeadAfter = 20 * time.Second // the second copy comes first
	f := newFakeNNTP()
	f.hangChunk, f.hits = 0, map[int]string{}
	for i := 1; i <= 20; i++ {
		f.hits[1000+i] = fmt.Sprintf(`[1/1] - "SECRET.rar" yEnc (%d/20)`, i)
	}
	var held atomic.Bool
	release := make(chan struct{})
	fastHitHook = func(n uint) {
		if n == 1010 && held.CompareAndSwap(false, true) {
			select {
			case <-release:
			case <-time.After(6 * time.Second):
			}
		}
	}
	ds, done := newTestSearch(t, f)
	defer func() { done(); fastHitHook = nil }()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, 2500, FastScanOptions{Center: 1250}, nil)
	close(release)
	if err != nil || len(nzbs) != 1 {
		t.Fatalf("%d posts, %v", len(nzbs), err)
	}
	segs := 0
	for _, file := range nzbs[0].Files {
		segs += len(file.Segments)
	}
	if !held.Load() || segs != 20 {
		t.Errorf("held %v, %d of 20 segments (%+v)", held.Load(), segs, ds.GetFastScanStats())
	}
}
