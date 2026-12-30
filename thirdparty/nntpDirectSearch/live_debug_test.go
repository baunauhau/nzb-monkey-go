package nntpDirectSearch

// Live debugging replay for the beyond-retention positioning pathology
// (issue #32). Runs FastBoundariesWithOptions against a real server with the
// production date cache file and logs what brackets form.
//
// env: NZBLNK_LIVE_MEASURE=1 NNTP_HOST NNTP_PORT NNTP_SSL NNTP_USER NNTP_PASS
//      NNTP_GROUP (default alt.binaries.frogs)
//      DATECACHE_FILE (optional path to a datecache file: "article unixdate")
//      TARGET_FROM / TARGET_TO (unix seconds; defaults match the Feuer incident)

import (
	"bufio"
	"context"
	"fmt"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Tensai75/nntpPool"
)

type fileDateCache struct {
	pts []DatePoint
}

func (c *fileDateCache) Points(string) []DatePoint { return c.pts }
func (c *fileDateCache) Add(string, []DatePoint)   {}

func liveDS(t *testing.T) (*DirectSearch, context.CancelFunc) {
	host, port := os.Getenv("NNTP_HOST"), os.Getenv("NNTP_PORT")
	if host == "" || port == "" {
		t.Skip("NNTP_HOST/NNTP_PORT not set")
	}
	p, _ := strconv.Atoi(port)
	pool, err := nntpPool.New(&nntpPool.Config{
		Name:     host,
		Host:     host,
		Port:     uint32(p),
		SSL:      os.Getenv("NNTP_SSL") == "1",
		User:     os.Getenv("NNTP_USER"),
		Pass:     os.Getenv("NNTP_PASS"),
		MaxConns: 20,
	}, 0)
	if err != nil {
		t.Fatalf("pool: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Minute)
	ds, err := New(pool, ctx)
	if err != nil {
		t.Fatalf("ds: %v", err)
	}
	if err := ds.SetConfig(DirectSearchConfig{Connections: 20, Step: 20000, OverviewTimeout: 15, OverviewRetries: 2, BoundariesScannerStep: 500, BoundariesScannerTolerance: 300}); err != nil {
		t.Fatalf("config: %v", err)
	}
	group := os.Getenv("NNTP_GROUP")
	if group == "" {
		group = "alt.binaries.frogs"
	}
	if err := ds.SwitchToGroup(group); err != nil {
		t.Fatalf("group: %v", err)
	}
	return ds, cancel
}

func loadDatePoints(t *testing.T, path string) []DatePoint {
	fh, err := os.Open(path)
	if err != nil {
		t.Fatalf("datecache: %v", err)
	}
	defer fh.Close()
	var pts []DatePoint
	sc := bufio.NewScanner(fh)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		var a int64
		var unix int64
		if _, err := fmt.Sscanf(line, "%d %d", &a, &unix); err == nil {
			pts = append(pts, DatePoint{Article: int(a), Date: time.Unix(unix, 0)})
		}
	}
	return pts
}

func TestLiveBoundariesReplay(t *testing.T) {
	if os.Getenv("NZBLNK_LIVE_MEASURE") == "" {
		t.Skip("set NZBLNK_LIVE_MEASURE=1 to replay against a live server")
	}
	ds, cancel := liveDS(t)
	defer cancel()
	go func() {
		for m := range ds.Log {
			t.Log("ds:", m)
		}
	}()

	var cache DateCache
	if path := os.Getenv("DATECACHE_FILE"); path != "" {
		pts := loadDatePoints(t, path)
		t.Logf("loaded %d cache points", len(pts))
		cache = &fileDateCache{pts: pts}
	}

	from, _ := strconv.ParseInt(os.Getenv("TARGET_FROM"), 10, 64)
	to, _ := strconv.ParseInt(os.Getenv("TARGET_TO"), 10, 64)
	if from == 0 {
		from = 1667574584 + 3600 // Feuer incident, shifted window
	}
	if to == 0 {
		to = from + 12*3600
	}
	center := from + 6*3600
	targets := []time.Time{time.Unix(from, 0), time.Unix(to, 0), time.Unix(center, 0)}

	first, last := ds.GroupRange()
	t.Logf("group range: %d..%d", first, last)
	var stats FastDateStats
	res, err := ds.FastBoundariesWithOptions(targets, FastDateOptions{
		Workers:   20,
		Tolerance: 300 * time.Second,
		Cache:     cache,
		Stats:     &stats,
		Window: func(mn, mx int) {
			t.Logf("window now: %d..%d articles", mn, mx)
		},
	})
	if err != nil {
		t.Fatalf("boundaries: %v", err)
	}
	t.Logf("stats: %d probes, %d checks, %d map, %d first", stats.Probes, stats.Checks, stats.Map, stats.First)
	for i, b := range res {
		t.Logf("target %d %s: low=%d (%s) high=%d (%s) fromCache=%v",
			i, targets[i].Format("2006-01-02 15:04"), b.Low, b.LowDate.Format("2006-01-02 15:04"),
			b.High, b.HighDate.Format("2006-01-02 15:04"), b.FromCache)
	}
}
