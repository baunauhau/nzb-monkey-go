package nntp

// Live measurement: the cost of reading a range as XHDR Subject versus as
// XOVER on a real server. Run with:
//
//	NZBLNK_LIVE_MEASURE=1 NNTP_HOST=news.example.com NNTP_PORT=563 NNTP_SSL=1 \
//	NNTP_USER=u NNTP_PASS=p NNTP_GROUP=alt.binaries.test \
//	go test -run TestLiveXoverVsXhdrCost -v ./...
//
// The question behind it: a scan chunk read as XOVER costs how much more than
// the same chunk read as XHDR Subject? The overview line carries the subject
// plus the fields the NZB build needs, so a scan could skip the second read of
// its hits if the per-line cost is about equal. Compressed, alternating and
// repeated reads on one connection, the per-line cost of both forms is what
// this measures.

import (
	"crypto/tls"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func liveConn(t *testing.T) *Conn {
	t.Helper()
	host, port := os.Getenv("NNTP_HOST"), os.Getenv("NNTP_PORT")
	if host == "" || port == "" {
		t.Skip("NNTP_HOST/NNTP_PORT not set")
	}
	var c *Conn
	var err error
	if os.Getenv("NNTP_SSL") == "1" {
		c, err = DialTLS("tcp", host+":"+port, &tls.Config{ServerName: host})
	} else {
		c, err = Dial("tcp", host+":"+port)
	}
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	if u, p := os.Getenv("NNTP_USER"), os.Getenv("NNTP_PASS"); u != "" {
		if err := c.Authenticate(u, p); err != nil {
			t.Fatalf("auth: %v", err)
		}
	}
	if !c.EnableCompression() {
		t.Log("warning: server refused compression - sizes are uncompressed")
	}
	return c
}

// readCost reads the range begin..end twice per form, alternating, and returns
// the best wall time per form. Best-of because server load and network jitter
// only add time, never remove it. Lines and bytes are what the read delivered.
func readCost(c *Conn, form string, begin, end int) (best time.Duration, lines, bytes int, err error) {
	for rep := 0; rep < 2; rep++ {
		start := time.Now()
		lines, bytes = 0, 0
		switch form {
		case "xhdr":
			_, err = c.HeaderLinesPipelinedDetailed("Subject", [][2]int{{begin, end}}, func(_, n int, v []byte) error {
				lines++
				bytes += len(v)
				return nil
			})
		case "xover":
			err = c.OverviewLines(begin, end, func(l []byte) error {
				lines++
				bytes += len(l)
				return nil
			})
		}
		if err != nil {
			return 0, 0, 0, fmt.Errorf("%s %d-%d: %w", form, begin, end, err)
		}
		if d := time.Since(start); best == 0 || d < best {
			best = d
		}
	}
	return best, lines, bytes, nil
}

func TestLiveXoverVsXhdrCost(t *testing.T) {
	if os.Getenv("NZBLNK_LIVE_MEASURE") == "" {
		t.Skip("set NZBLNK_LIVE_MEASURE=1 to measure against a live server")
	}
	c := liveConn(t)
	defer c.Quit()

	group := os.Getenv("NNTP_GROUP")
	if group == "" {
		group = "alt.binaries.test"
	}
	_, low, high, err := c.Group(group)
	if err != nil {
		t.Fatalf("group: %v", err)
	}
	t.Logf("%s: articles %d-%d", group, low, high)

	// measure near the end of the group: those articles certainly exist. Sizes
	// around the production chunk size, plus one small and one large.
	for _, size := range []int{1000, 2500, 5000, 10000} {
		end := high - 1000
		begin := end - size + 1
		if begin < low {
			t.Fatalf("group too small for the measurement")
		}
		type res struct {
			d          time.Duration
			lines, byt int
		}
		var rs [2]res
		for i, form := range []string{"xhdr", "xover"} {
			d, lines, byt, err := readCost(c, form, begin, end)
			if err != nil {
				t.Fatal(err)
			}
			rs[i] = res{d, lines, byt}
		}
		if rs[0].lines == 0 || rs[1].lines == 0 {
			t.Fatalf("no lines in %d-%d - dead range, pick another group", begin, end)
		}
		perLineXhdr := rs[0].d / time.Duration(rs[0].lines)
		perLineXover := rs[1].d / time.Duration(rs[1].lines)
		t.Logf("size %5d: xhdr %v/line (%d lines, %d B/line), xover %v/line (%d lines, %d B/line), cost ratio %.2f",
			size, perLineXhdr, rs[0].lines, rs[0].byt/maxInt(rs[0].lines, 1),
			perLineXover, rs[1].lines, rs[1].byt/maxInt(rs[1].lines, 1),
			float64(perLineXover)/float64(perLineXhdr))
	}
}

// TestLiveXoverVsXhdrCold measures generation cost on cold ranges: at spread
// positions XHDR reads one range and XOVER the disjoint neighbor, so neither
// form profits from the other warming the server's storage cache. This is the
// cost structure a real scan sees - the warm measurement answers the wire
// question, this one the server question.
//
//	NZBLNK_LIVE_MEASURE=1 NNTP_HOST=... NNTP_COLD=1 go test -run TestLiveXoverVsXhdrCold -v ./...
func TestLiveXoverVsXhdrCold(t *testing.T) {
	if os.Getenv("NZBLNK_LIVE_MEASURE") == "" {
		t.Skip("set NZBLNK_LIVE_MEASURE=1 to measure against a live server")
	}
	c := liveConn(t)
	defer c.Quit()

	group := os.Getenv("NNTP_GROUP")
	if group == "" {
		group = "alt.binaries.test"
	}
	_, low, high, err := c.Group(group)
	if err != nil {
		t.Fatalf("group: %v", err)
	}
	t.Logf("%s: articles %d-%d", group, low, high)

	const size = 2500   // production scan chunk
	const samples = 8   // positions per form pairing
	const stride = 5000 // gap between sample pairs, keeps them cache-disjoint
	// sample the fresh end of the group where articles certainly exist, walking
	// backwards so reruns of the measurement do not hit what earlier runs read
	base := high - 1000 - samples*2*stride
	if base-size*2 < low {
		t.Fatalf("group too small for the cold measurement")
	}
	var xhdrCost, xoverCost []time.Duration
	for s := 0; s < samples; s++ {
		p := base + s*2*stride
		a := [2]int{p, p + size - 1}
		b := [2]int{p + size, p + 2*size - 1}
		// alternate which form reads the lower range - position bias cancels
		ranges := map[string][2]int{"xhdr": a, "xover": b}
		if s%2 == 1 {
			ranges["xhdr"], ranges["xover"] = b, a
		}
		for _, form := range []string{"xhdr", "xover"} {
			r := ranges[form]
			start := time.Now()
			lines := 0
			var err error
			switch form {
			case "xhdr":
				_, err = c.HeaderLinesPipelinedDetailed("Subject", [][2]int{r}, func(_, n int, v []byte) error {
					lines++
					return nil
				})
			case "xover":
				err = c.OverviewLines(r[0], r[1], func(l []byte) error {
					lines++
					return nil
				})
			}
			if err != nil {
				t.Fatalf("%s %v: %v", form, r, err)
			}
			if lines == 0 {
				continue
			}
			d := time.Since(start) / time.Duration(lines)
			if form == "xhdr" {
				xhdrCost = append(xhdrCost, d)
			} else {
				xoverCost = append(xoverCost, d)
			}
		}
	}
	median := func(ds []time.Duration) time.Duration {
		if len(ds) == 0 {
			return 0
		}
		for i := 0; i < len(ds); i++ {
			for j := i + 1; j < len(ds); j++ {
				if ds[j] < ds[i] {
					ds[i], ds[j] = ds[j], ds[i]
				}
			}
		}
		return ds[len(ds)/2]
	}
	mx, mo := median(xhdrCost), median(xoverCost)
	t.Logf("cold xhdr median %v/line over %d samples: %v", mx, len(xhdrCost), xhdrCost)
	t.Logf("cold xover median %v/line over %d samples: %v", mo, len(xoverCost), xoverCost)
	if mx > 0 && mo > 0 {
		t.Logf("cold cost ratio xover/xhdr: %.2f", float64(mo)/float64(mx))
	}
}

// TestLiveConcurrentThroughput measures how per-connection throughput scales
// when many connections read at once, reproducing the production scan pattern:
// pipelined chunk pairs, cold disjoint ranges. The question behind it: single
// cold reads measure tens of microseconds per line, production scans aggregate
// a millisecond per line per connection - where does the concurrency go?
//
//	NZBLNK_LIVE_MEASURE=1 NNTP_HOST=... go test -run TestLiveConcurrentThroughput -v ./...
func TestLiveConcurrentThroughput(t *testing.T) {
	if os.Getenv("NZBLNK_LIVE_MEASURE") == "" {
		t.Skip("set NZBLNK_LIVE_MEASURE=1 to measure against a live server")
	}
	group := os.Getenv("NNTP_GROUP")
	if group == "" {
		group = "alt.binaries.frogs"
	}

	// group bounds via a probe connection
	probe := liveConn(t)
	_, low, high, err := probe.Group(group)
	probe.Quit()
	if err != nil {
		t.Fatalf("group: %v", err)
	}
	const size = 2500
	levels := []int{1, 4, 8, 12, 16, 20}
	if v := os.Getenv("NNTP_LEVELS"); v != "" {
		levels = nil
		for _, s := range strings.Split(v, ",") {
			n, err := strconv.Atoi(strings.TrimSpace(s))
			if err != nil {
				t.Fatalf("NNTP_LEVELS %q: %v", v, err)
			}
			levels = append(levels, n)
		}
	}
	rest := time.Duration(0)
	if v := os.Getenv("NNTP_REST"); v != "" {
		n, err := strconv.Atoi(v)
		if err != nil {
			t.Fatalf("NNTP_REST %q: %v", v, err)
		}
		rest = time.Duration(n) * time.Second
	}
	for level, connsWanted := range levels {
		if rest > 0 {
			t.Logf("resting %v before level %d conns", rest, connsWanted)
			time.Sleep(rest)
		}
		// disjoint cold ranges per connection, strided apart - and every level
		// shifted 20M articles deeper, so no level re-reads what an earlier one
		// warmed in the server's cache and the levels spread over a wider span
		// of the group instead of only its newest end
		type result struct {
			lines int
			d     time.Duration
			err   error
		}
		results := make(chan result, connsWanted)
		var binned int64
		binStop := make(chan struct{})
		binDone := make(chan struct{})
		go func() {
			defer close(binDone)
			tick := time.NewTicker(5 * time.Second)
			defer tick.Stop()
			last := int64(0)
			started := time.Now()
			for {
				select {
				case <-binStop:
					return
				case now := <-tick.C:
					cur := atomic.LoadInt64(&binned)
					t.Logf("  %2d conns +%4.0fs: %d lines (%.0f lines/s in bin)",
						connsWanted, now.Sub(started).Seconds(), cur, float64(cur-last)/5)
					last = cur
				}
			}
		}()
		start := time.Now()
		for w := 0; w < connsWanted; w++ {
			go func(w int) {
				c, err := dialLive()
				if err != nil {
					results <- result{err: err}
					return
				}
				defer c.Quit()
				if _, _, _, err := c.Group(group); err != nil {
					results <- result{err: err}
					return
				}
				// each worker owns a contiguous 400k-article slab strided from the
				// group end and reads forward through it for 20 seconds, sustained
				base := high - 2000 - level*20_000_000 - (w+1)*400000
				if base < low {
					results <- result{err: fmt.Errorf("range outside group")}
					return
				}
				lines := 0
				wstart := time.Now()
				deadline := wstart.Add(20 * time.Second)
				pos := base
				for time.Now().Before(deadline) {
					a := base + (pos-base)%(400000-4*size)
					ranges := [][2]int{{a, a + size - 1}, {a + size, a + 2*size - 1}}
					_, err := c.HeaderLinesPipelinedDetailed("Subject", ranges, func(_, n int, v []byte) error {
						lines++
						atomic.AddInt64(&binned, 1)
						return nil
					})
					if err != nil {
						results <- result{err: err}
						return
					}
					pos = a + 2*size
				}
				results <- result{lines: lines, d: time.Since(wstart)}
			}(w)
		}
		totalLines := 0
		var maxD time.Duration
		for w := 0; w < connsWanted; w++ {
			r := <-results
			if r.err != nil {
				t.Fatalf("conn %d conns: %v", connsWanted, r.err)
			}
			totalLines += r.lines
			if r.d > maxD {
				maxD = r.d
			}
		}
		close(binStop)
		<-binDone
		wall := time.Since(start)
		perConn := float64(totalLines) / float64(connsWanted) / maxD.Seconds()
		agg := float64(totalLines) / wall.Seconds()
		t.Logf("%2d conns: %.0f lines/s per conn, %.0f lines/s aggregate (%d lines in %v wall)",
			connsWanted, perConn, agg, totalLines, wall.Round(time.Millisecond))
	}
}

// dialLive is liveConn without the testing.T helper, for use in goroutines.
func dialLive() (*Conn, error) {
	host, port := os.Getenv("NNTP_HOST"), os.Getenv("NNTP_PORT")
	var c *Conn
	var err error
	if os.Getenv("NNTP_SSL") == "1" {
		c, err = DialTLS("tcp", host+":"+port, &tls.Config{ServerName: host})
	} else {
		c, err = Dial("tcp", host+":"+port)
	}
	if err != nil {
		return nil, err
	}
	if u, p := os.Getenv("NNTP_USER"), os.Getenv("NNTP_PASS"); u != "" {
		if err := c.Authenticate(u, p); err != nil {
			return nil, err
		}
	}
	c.EnableCompression()
	return c, nil
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
