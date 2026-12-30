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

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}
