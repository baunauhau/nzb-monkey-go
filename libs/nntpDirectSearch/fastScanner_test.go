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
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tensai75/nntpPool"
)

// fake NNTP server: articles 1..total; the wanted post (3 files, 2+2+1 segments) is
// spread around article 70,000; one XHDR chunk hangs once to exercise re-requesting.
type fakeNNTP struct {
	total      int
	hits       map[int]string
	hangChunk  int // first article of the chunk that hangs on its first request
	hung       atomic.Bool
	badChunk   int    // first article of a subject chunk the server always fails (0 = none)
	deadChunk  int    // first article of a subject chunk the server never answers (0 = none)
	cutRange   [2]int // exact subject range whose answer stops midway, like the test provider's compressed bug
	overHang   int    // the first XOVER covering this article sends the lines before it, then hangs
	overHung   atomic.Bool
	dateDelay  func(a, b int) time.Duration // optional: delay of an XHDR Date answer
	noCompress bool                         // the server rejects XFEATURE COMPRESS
	compressed atomic.Int64                 // answers sent compressed
	xoverReqs  atomic.Int64
	xhdrCalls  atomic.Int64
	xhdrArts   atomic.Int64
	// outage: from the outageAfter-th XHDR on, every XHDR closes the connection for outageFor
	// (forever when outageFor is 0)
	outageAfter int64
	outageFor   time.Duration
	outageStart atomic.Int64
}

func (f *fakeNNTP) inOutage() bool {
	if f.outageAfter == 0 || f.xhdrCalls.Load() < f.outageAfter {
		return false
	}
	now := time.Now().UnixNano()
	f.outageStart.CompareAndSwap(0, now)
	return f.outageFor == 0 || now-f.outageStart.Load() < int64(f.outageFor)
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

func (f *fakeNNTP) serve(t *testing.T, l net.Listener) {
	for {
		c, err := l.Accept()
		if err != nil {
			return
		}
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
			if f.noCompress {
				fmt.Fprint(w, "500 Unknown command\r\n")
				break
			}
			compress = true
			terminator = strings.Contains(strings.ToUpper(line), "TERMINATOR")
			fmt.Fprint(w, "290 ok\r\n")
		case "DATE":
			fmt.Fprint(w, "111 20261205000000\r\n")
		case "GROUP":
			fmt.Fprintf(w, "211 %d 1 %d %s\r\n", f.total, f.total, cmd[1])
		case "XHDR":
			var a, b int
			fmt.Sscanf(cmd[2], "%d-%d", &a, &b)
			f.xhdrCalls.Add(1)
			if f.inOutage() {
				return // the line is down: the connection just ends
			}
			if f.badChunk != 0 && a == f.badChunk && !strings.EqualFold(cmd[1], "Date") {
				fmt.Fprint(w, "503 internal error\r\n")
				w.Flush()
				continue
			}
			if f.deadChunk != 0 && a == f.deadChunk && !strings.EqualFold(cmd[1], "Date") {
				w.Flush()
				time.Sleep(time.Hour) // until the client gives up and closes the connection
				return
			}
			if f.cutRange[0] != 0 && a == f.cutRange[0] && b == f.cutRange[1] && !strings.EqualFold(cmd[1], "Date") {
				fmt.Fprintf(w, "221 Subject follows\r\n%d %s\r\n", a, f.subject(a)) // a few lines, then nothing
				w.Flush()
				time.Sleep(time.Hour)
				return
			}
			if f.dateDelay != nil && strings.EqualFold(cmd[1], "Date") {
				if d := f.dateDelay(a, b); d > 0 {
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
				if strings.EqualFold(cmd[1], "Date") {
					fmt.Fprintf(&sb, "%d %s\r\n", n, f.date(n).Format(time.RFC1123Z))
				} else {
					fmt.Fprintf(&sb, "%d %s\r\n", n, f.subject(n))
				}
			}
			f.xhdrArts.Add(int64(b - a + 1))
			send("221", sb.String())
		case "OVER":
			fmt.Fprint(w, "400 Unrecognized command\r\n")
		case "XOVER":
			var a, b int
			fmt.Sscanf(cmd[1], "%d-%d", &a, &b)
			f.xoverReqs.Add(1)
			hang := f.overHang != 0 && a <= f.overHang && f.overHang <= b && f.overHung.CompareAndSwap(false, true)
			var sb strings.Builder
			for n := a; n <= b && n <= f.total; n++ {
				if hang && n == f.overHang {
					break
				}
				fmt.Fprintf(&sb, "%d\t%s\tposter <p@x>\tSat, 05 Dec 2026 00:00:00 GMT\t<id%d@x>\t\t700000\t5000\r\n", n, f.subject(n), n)
			}
			if hang { // the lines so far, then nothing until the client gives up
				if compress {
					var buf bytes.Buffer
					z := zlib.NewWriter(&buf)
					z.Write([]byte(sb.String()))
					z.Flush()
					fmt.Fprint(w, "224 ok [COMPRESS=GZIP]\r\n")
					w.Write(buf.Bytes())
				} else {
					fmt.Fprintf(w, "224 ok\r\n%s", sb.String())
				}
				w.Flush()
				io.Copy(io.Discard, r)
				return
			}
			send("224", sb.String())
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
	ds, err := New(pool, context.Background())
	if err != nil {
		t.Fatal(err)
	}
	go func() {
		for range ds.Log {
		}
	}()
	if err := ds.SetConfig(DirectSearchConfig{Connections: 8, OverviewTimeout: 5, OverviewRetries: 3, BoundariesScannerTolerance: 30}); err != nil {
		t.Fatal(err)
	}
	if err := ds.SwitchToGroup("alt.binaries.test"); err != nil {
		t.Fatal(err)
	}
	return ds, func() { pool.Close(); l.Close(); close(stop) }
}

func TestFastMessageScanner(t *testing.T) {
	cases := []struct {
		name        string
		center      uint
		stop        bool
		hedgeAfter  time.Duration
		wantMaxArts int64 // upper bound for articles read via XHDR
		wantStopped bool
	}{
		{"outward + early stop", 75000, true, 1500 * time.Millisecond, 110000, true}, // a full scan reads 200000; chunks in flight when it stops (8 conns x 2 pipelined x 5000, + chunks being started) are still answered
		{"full scan with a hanging chunk", 75000, false, 1500 * time.Millisecond, 210000, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFakeNNTP()
			ds, done := newTestSearch(t, f)
			defer done()
			var stats FastScanStats
			var mu sync.Mutex
			progress := 0
			nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
				Center: tc.center, StopWhenComplete: tc.stop, HedgeAfter: tc.hedgeAfter, ChunkSize: 5000,
				Stats: func(s FastScanStats) { stats = s },
			}, func() { mu.Lock(); progress++; mu.Unlock() })
			if err != nil {
				t.Fatal(err)
			}
			if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
				t.Fatalf("want 1 nzb with 3 files, got %d nzbs %+v", len(nzbs), nzbs)
			}
			segs := 0
			for _, fl := range nzbs[0].Files {
				segs += len(fl.Segments)
			}
			if segs != 5 {
				t.Fatalf("want 5 segments, got %d", segs)
			}
			if stats.StoppedEarly != tc.wantStopped {
				t.Fatalf("stopped early = %v, want %v (stats %+v)", stats.StoppedEarly, tc.wantStopped, stats)
			}
			t.Logf("XHDR articles %d, phase1 %s, phase2 %s", f.xhdrArts.Load(), stats.Phase1, stats.Phase2)
			if a := f.xhdrArts.Load(); a > tc.wantMaxArts {
				t.Fatalf("read %d articles via XHDR, want <= %d (stats %+v)", a, tc.wantMaxArts, stats)
			}
			if !tc.stop && stats.ChunksHedged == 0 {
				t.Fatalf("hanging chunk was not re-requested (stats %+v)", stats)
			}
			// regression: connections aborted after their read had finished must not be
			// reused by the next scan (seen live: "use of closed network connection")
			f.hung.Store(false)
			for again := 0; again < 2; again++ {
				nzbs2, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
					Center: tc.center, StopWhenComplete: tc.stop, HedgeAfter: tc.hedgeAfter,
				}, nil)
				if err != nil || len(nzbs2) != 1 {
					t.Fatalf("follow-up scan %d: %v, %d nzbs", again, err, len(nzbs2))
				}
			}
			t.Logf("stats %+v, XHDR calls %d, articles %d, progress %d", stats, f.xhdrCalls.Load(), f.xhdrArts.Load(), progress)
		})
	}
}

func TestFastBoundaries(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	targets := []time.Time{
		fakeEpoch.Add(50000 * time.Second),
		fakeEpoch.Add(150000 * time.Second),
		fakeEpoch.Add(-time.Hour),           // before the first article
		fakeEpoch.Add(999999 * time.Second), // after the last article
	}
	start := f.xhdrCalls.Load()
	res, err := ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	want := []uint{50000, 150000, 1, uint(f.total)}
	for i, r := range res {
		if r.Low.MessageID > want[i]+bracketSlack || r.High.MessageID+bracketSlack < want[i] && i < 3 {
			t.Errorf("target %d: bracket %d-%d does not contain %d", i, r.Low.MessageID, r.High.MessageID, want[i])
		}
		if i < 2 && r.High.MessageID-r.Low.MessageID > 200 {
			t.Errorf("target %d: bracket %d-%d too wide", i, r.Low.MessageID, r.High.MessageID)
		}
	}
	t.Logf("results %+v, probes %d", res, f.xhdrCalls.Load()-start)
}

// a large post far away from the center (articles 750,000-770,000 of 1,000,000, scan
// starting at 20,000): probing must find it with far fewer subjects read
func newBigPostNNTP() *fakeNNTP {
	f := &fakeNNTP{total: 1000000, hits: map[int]string{}, hangChunk: -1}
	n := 750000
	for file := 1; file <= 20; file++ {
		for seg := 1; seg <= 100; seg++ {
			f.hits[n] = fmt.Sprintf(`[%02d/20] - "bigpost.part%02d.rar" yEnc (%d/100)`, file, file, seg)
			n += 10 // every 10th article belongs to the post
		}
	}
	return f
}

func TestFastMessageScannerProbing(t *testing.T) {
	read := map[bool]int64{}
	for _, probe := range []bool{false, true} {
		f := newBigPostNNTP()
		ds, done := newTestSearch(t, f)
		var stats FastScanStats
		opts := FastScanOptions{Center: 20000, StopWhenComplete: true, HedgeAfter: 2 * time.Second,
			Stats: func(s FastScanStats) { stats = s }}
		if probe {
			opts.ProbeSpacing = 5000
			opts.ProbeDelay = time.Millisecond // the fake server is far faster than a real one
		}
		nzbs, err := ds.FastMessageScanner("BIGPOST", 1, uint(f.total), opts, nil)
		done()
		if err != nil {
			t.Fatal(err)
		}
		if len(nzbs) != 1 || len(nzbs[0].Files) != 20 {
			t.Fatalf("probe=%v: want 1 nzb with 20 files, got %d", probe, len(nzbs))
		}
		segs := 0
		for _, fl := range nzbs[0].Files {
			segs += len(fl.Segments)
		}
		if segs != 2000 {
			t.Fatalf("probe=%v: want 2000 segments, got %d", probe, segs)
		}
		if probe && stats.ProbeHit == 0 {
			t.Fatalf("no probe hit (stats %+v)", stats)
		}
		read[probe] = f.xhdrArts.Load()
		t.Logf("probe=%v: XHDR articles %d, stats %+v", probe, read[probe], stats)
	}
	if read[true] >= read[false]*2/3 {
		t.Fatalf("probing did not save enough: %d vs %d articles", read[true], read[false])
	}
}

// several groups at the same time, without selecting one (planning of crossposts)
func TestFastBoundariesInGroupParallel(t *testing.T) {
	f := newFakeNNTP()
	ds, done := newTestSearch(t, f)
	defer done()
	targets := []time.Time{fakeEpoch.Add(50000 * time.Second), fakeEpoch.Add(150000 * time.Second)}
	want := []uint{50000, 150000}
	var wg sync.WaitGroup
	for g := range 3 {
		wg.Go(func() {
			res, first, last, err := ds.FastBoundariesInGroup(fmt.Sprintf("alt.test.%d", g), targets, 30*time.Second, 4, nil)
			if err != nil {
				t.Errorf("group %d: %v", g, err)
				return
			}
			if first != 1 || last != uint(f.total) {
				t.Errorf("group %d: range %d-%d", g, first, last)
			}
			for i, r := range res {
				// dates scatter (skewed articles), so the bracket may sit a few articles off
				if r.Low.MessageID > want[i]+bracketSlack || r.High.MessageID+bracketSlack < want[i] || r.High.MessageID-r.Low.MessageID > 200 {
					t.Errorf("group %d target %d: bracket %d-%d for %d", g, i, r.Low.MessageID, r.High.MessageID, want[i])
				}
			}
		})
	}
	wg.Wait()
}

// a range the server never delivers must not cost the whole scan: it is skipped and reported
func TestFastScanSkipsFailingChunk(t *testing.T) {
	f := newFakeNNTP()
	f.badChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: false, ChunkSize: 5000, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	if stats.ChunksFailed != 1 || stats.FailedArticles != 5000 {
		t.Fatalf("want 1 failed chunk of 5000 articles, stats %+v", stats)
	}
}

// a range the server never answers, on any connection, must not stall the scan: its copies
// are aborted after StallTimeout and the chunk is given up after the retries
func TestFastScanAbortsDeadChunk(t *testing.T) {
	f := newFakeNNTP()
	f.deadChunk = 100001
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	t0 := time.Now()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: false, HedgeAfter: 100 * time.Millisecond, ChunkSize: 5000,
		StallTimeout: 2 * time.Second, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	if stats.ChunksFailed != 1 {
		t.Fatalf("want the dead chunk given up, stats %+v", stats)
	}
	t.Logf("done after %s, stats %+v", time.Since(t0).Round(time.Millisecond), stats)
}

// a short outage (every request fails at once) must not cost the scan: the failures are not
// counted, the scan pauses and goes on when the server answers again
func TestFastScanOutage(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	f.outageAfter, f.outageFor = 10, 2*time.Second
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 150000, StopWhenComplete: false, ChunkSize: 5000, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	if stats.ChunksFailed != 0 || stats.OutageWaits == 0 {
		t.Fatalf("want no chunk given up and waits for the outage, stats %+v", stats)
	}
}

// a server that stays silent ends the scan after OutageTimeout, with ErrServerSilent
func TestFastScanServerSilent(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	f.outageAfter = 10
	ds, done := newTestSearch(t, f)
	defer done()
	t0 := time.Now()
	_, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 150000, StopWhenComplete: false, ChunkSize: 5000, OutageTimeout: 2 * time.Second,
	}, nil)
	if !errors.Is(err, ErrServerSilent) {
		t.Fatalf("want ErrServerSilent, got %v", err)
	}
	if d := time.Since(t0); d > 30*time.Second {
		t.Fatalf("ended only after %v", d)
	}
}

// The test provider cuts off the compressed answer for an exact range: the chunk is asked for again in
// parts, which the server answers, so nothing is lost
func TestFastScanSplitsCutChunk(t *testing.T) {
	f := newFakeNNTP()
	f.cutRange = [2]int{100001, 105000}
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: false, HedgeAfter: 100 * time.Millisecond, ChunkSize: 5000,
		StallTimeout: 2 * time.Second, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	if stats.ChunksFailed != 0 || stats.SubjectsRead < uint64(f.total) {
		t.Fatalf("want every chunk read, stats %+v", stats)
	}
}

// two lanes: small chunks around the center, large ones outside; together they cover the
// range exactly once
func TestLaneChunks(t *testing.T) {
	opts := FastScanOptions{Center: 50000, InnerChunk: 1000, OuterChunk: 4000, InnerRadius: 5000}
	chunks := laneChunks(1, 100000, opts)
	sort.Slice(chunks, func(i, j int) bool { return chunks[i].first < chunks[j].first })
	next := uint(1)
	for _, c := range chunks {
		if c.first != next || c.last < c.first {
			t.Fatalf("gap or overlap at %d-%d (expected start %d)", c.first, c.last, next)
		}
		size := c.last - c.first + 1
		inner := c.first >= 45000 && c.last <= 55000
		if inner && size > 1000 || !inner && size > 4000 {
			t.Errorf("chunk %d-%d has %d articles", c.first, c.last, size)
		}
		next = c.last + 1
	}
	if next != 100001 {
		t.Fatalf("range not covered: ends at %d", next-1)
	}
	// center at an edge and a range smaller than the radius
	for _, o := range []FastScanOptions{{Center: 1, InnerChunk: 1000, OuterChunk: 4000, InnerRadius: 5000},
		{Center: 0, InnerChunk: 1000, OuterChunk: 4000, InnerRadius: 5000},
		{Center: 500, InnerChunk: 1000, OuterChunk: 4000, InnerRadius: 50000}} {
		cs := laneChunks(1, 30000, o)
		var n uint
		for _, c := range cs {
			n += c.last - c.first + 1
		}
		if n != 30000 {
			t.Errorf("center %d: %d articles covered, want 30000", o.Center, n)
		}
	}
}

// with the default lanes the scan finds the post and reads every article once
func TestFastScanLanes(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = -1
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, StopWhenComplete: false, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 || stats.SubjectsRead != uint64(f.total) {
		t.Fatalf("want 1 nzb with 3 files and every subject once, got %d nzbs, stats %+v", len(nzbs), stats)
	}
	t.Logf("stats %+v", stats)
}

// an overview range that hangs midway is taken over from its last line by an idle
// connection: every segment exactly once, long before the stall timeout
func TestFastOverviewsTakeOver(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = -1
	f.overHang = 70084 // the middle of the post's segments
	ds, done := newTestSearch(t, f)
	defer done()
	start := time.Now()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{Center: 75000, StopWhenComplete: true}, nil)
	if err != nil {
		t.Fatal(err)
	}
	segs := 0
	for _, n := range nzbs {
		for _, file := range n.Files {
			segs += len(file.Segments)
		}
	}
	if len(nzbs) != 1 || segs != 5 || !f.overHung.Load() {
		t.Fatalf("want 1 nzb with 5 segments after a hang, got %d nzbs, %d segments (hung %v)", len(nzbs), segs, f.overHung.Load())
	}
	if d := time.Since(start); d > 8*time.Second {
		t.Fatalf("took %s: the hanging range was not taken over", d)
	}
	t.Logf("%s, %d XOVER requests", time.Since(start).Round(10*time.Millisecond), f.xoverReqs.Load())
}

// slow date probes must not hold up the lookup: after fastProbeHedge the next free
// connection probes next to them, and the lookup ends without waiting for them
func TestFastBoundariesSlowProbes(t *testing.T) {
	defer func(h time.Duration) { fastProbeHedge = h }(fastProbeHedge)
	fastProbeHedge = 100 * time.Millisecond
	f := newFakeNNTP()
	var stalled, endStalled atomic.Int64
	var firstEnd, lastEnd atomic.Bool
	f.dateDelay = func(a, b int) time.Duration {
		// the first probe of each group end stalls: the lookup needs both ends, so only a
		// second copy on another connection gets it done in time
		if (a == 1 && firstEnd.CompareAndSwap(false, true)) || (b == f.total && lastEnd.CompareAndSwap(false, true)) {
			endStalled.Add(1)
			return 3 * time.Second
		}
		near := (a > 48000 && a < 52000) || (a > 148000 && a < 152000)
		if near && b-a+1 < dateCheckWindow && stalled.Add(1) <= 3 {
			return 3 * time.Second // and the first three probes close to a date
		}
		return 0
	}
	ds, done := newTestSearch(t, f)
	defer done()
	targets := []time.Time{fakeEpoch.Add(50000 * time.Second), fakeEpoch.Add(150000 * time.Second)}
	t0 := time.Now()
	res, err := ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("lookup took %v: it waited for stalled probes", d)
	}
	if stalled.Load() < 3 || endStalled.Load() != 2 {
		t.Fatalf("only %d+%d stalled probes: the test proves nothing", stalled.Load(), endStalled.Load())
	}
	for i, want := range []uint{50000, 150000} {
		r := res[i]
		if r.Low.MessageID > want+bracketSlack || r.High.MessageID+bracketSlack < want || r.High.MessageID-r.Low.MessageID > 200 {
			t.Errorf("target %d: bracket %d-%d for %d", i, r.Low.MessageID, r.High.MessageID, want)
		}
	}
}

// a date older than a year gets probes spread over the group from the start; a recent one
// only the galloping probes from the newest end
func TestFastBoundariesOldSpread(t *testing.T) {
	if !hasOld([]time.Time{time.Now().Add(-400 * 24 * time.Hour)}, time.Now()) || hasOld([]time.Time{time.Now().Add(-30 * 24 * time.Hour)}, time.Now()) {
		t.Fatal("hasOld")
	}
}

// a server without compression: every connection falls back to plain answers, and the
// whole search (date lookup, subjects, overviews) finds the same post
func TestFastSearchWithoutCompression(t *testing.T) {
	for _, plain := range []bool{false, true} {
		t.Run(fmt.Sprintf("server without compression=%v", plain), func(t *testing.T) { fastSearchPlain(t, plain) })
	}
}

func fastSearchPlain(t *testing.T, plain bool) {
	f := newFakeNNTP()
	f.noCompress = plain
	ds, done := newTestSearch(t, f)
	defer done()
	targets := []time.Time{fakeEpoch.Add(60000 * time.Second), fakeEpoch.Add(90000 * time.Second)}
	res, err := ds.FastBoundaries(targets, 30*time.Second, nil)
	if err != nil {
		t.Fatal(err)
	}
	nzbs, err := ds.FastMessageScanner("SECRET", res[0].Low.MessageID, res[1].High.MessageID, FastScanOptions{
		Center: 75000, StopWhenComplete: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	segs := 0
	for _, fl := range nzbs[0].Files {
		segs += len(fl.Segments)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 || segs != 5 {
		t.Fatalf("want 1 nzb with 3 files and 5 segments, got %d nzbs, %d segments", len(nzbs), segs)
	}
	if n := f.compressed.Load(); plain && n != 0 {
		t.Fatalf("%d answers compressed although the server does not support it", n)
	} else if !plain && n == 0 {
		t.Fatal("no answer compressed although the server supports it: the test proves nothing")
	}
}

// a second start (Also) near the post finds it long before the scan from a far center
// would get there; both fronts move at the same pace in time
func TestFastScanAlso(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	pts := []DatePoint{{1, f.date(1)}, {100000, f.date(100000)}, {uint(f.total), f.date(f.total)}}
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 180000, Also: 72000, Points: pts, StopWhenComplete: true,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	// from 180,000 alone the scan reads ~2 x 110,000 articles before it reaches the post
	if a := f.xhdrArts.Load(); a > 80000 {
		t.Fatalf("read %d articles via XHDR: the second start did not help", a)
	}
}

// Skip: a range read completely before (the window was widened) is not read again
func TestFastScanSkip(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	ds, done := newTestSearch(t, f)
	defer done()
	var stats FastScanStats
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 75000, Skip: [2]uint{60001, 90000}, ChunkSize: 5000, Stats: func(s FastScanStats) { stats = s },
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 0 {
		t.Fatalf("the post lies in the skipped range, got %d nzbs", len(nzbs))
	}
	if stats.SubjectsRead != uint64(f.total-30000) {
		t.Fatalf("read %d subjects, want %d", stats.SubjectsRead, f.total-30000)
	}
}

func TestDateAt(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	pts := sortedPoints([]DatePoint{{300, t0.Add(3 * time.Hour)}, {100, t0.Add(time.Hour)}, {200, t0.Add(30 * time.Minute)}, {0, time.Time{}}})
	if len(pts) != 2 || pts[0].Article != 100 || pts[1].Article != 300 {
		t.Fatalf("sortedPoints: %+v (a date running backwards must be dropped)", pts)
	}
	at := func(n uint) time.Duration { return time.Duration(dateAt(pts, n)*1e9) - time.Duration(t0.UnixNano()) }
	if d := at(200); d != 2*time.Hour {
		t.Fatalf("between: %v", d)
	}
	if d := at(400); d != 4*time.Hour {
		t.Fatalf("after the last point: %v", d)
	}
}

// with two starts, the first hit ends the other front: the post is collected around the hit
// (seen live: the other front read another 140,000 articles while the post was collected)
func TestFastScanAlsoCollectsAroundHit(t *testing.T) {
	f := newFakeNNTP()
	f.hangChunk = 0
	f.hits = map[int]string{}
	names := []string{"secret.part1.rar", "secret.part2.rar", "secret.par2"}
	for i := range 5 { // spread over 32,000 articles from the second start upwards
		f.hits[60010+i*8000] = fmt.Sprintf(`[%d/3] - "%s" yEnc (1/1)`, i%3+1, names[i%3])
	}
	ds, done := newTestSearch(t, f)
	defer done()
	nzbs, err := ds.FastMessageScanner("SECRET", 1, uint(f.total), FastScanOptions{
		Center: 180000, Also: 60000, StopWhenComplete: true, ChunkSize: 2500,
	}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(nzbs) != 1 || len(nzbs[0].Files) != 3 {
		t.Fatalf("want 1 nzb with 3 files, got %d nzbs", len(nzbs))
	}
	// around the hit: ~2 x 32,000 plus chunks in flight; with both fronts going on ~2 x that
	if a := f.xhdrArts.Load(); a > 100000 {
		t.Fatalf("read %d articles via XHDR: the second front went on after the hit", a)
	}
	t.Logf("read %d articles", f.xhdrArts.Load())
}
