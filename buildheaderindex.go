package main

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

// indexBuildBlock: articles read per step of --build-header-index; each finished block is
// recorded, so a stopped build resumes with the next one
const indexBuildBlock = 2_000_000

// a header no subject contains: the scan reads the whole range without stopping
const neverHeader = "~~nzb-monkey-header-index-build~~"

// buildHeaderIndexCmd (--build-header-index): reads the subjects of --from..--to in the -g
// groups and stores the names in the header index.
func buildHeaderIndexCmd() int {
	if !conf.Directsearch.HeaderIndex {
		Log.Error("The header index is switched off (header_index = false)")
		return 1
	}
	from, err := time.ParseInLocation("02.01.2006", args.From, time.Local)
	if err != nil {
		Log.Error("--from needs a day as DD.MM.YYYY")
		return 1
	}
	to := time.Now()
	if args.To != "" {
		t, err := time.ParseInLocation("02.01.2006", args.To, time.Local)
		if err != nil {
			Log.Error("--to needs a day as DD.MM.YYYY")
			return 1
		}
		to = t.AddDate(0, 0, 1) // the whole last day
	}
	if !to.After(from) {
		Log.Error("--to must not be before --from")
		return 1
	}
	ix := newHeaderIndex(conf.Directsearch.Host, conf.Directsearch.HeaderIndexMaxMB)
	if ix == nil {
		Log.Error("The header index directory could not be created")
		return 1
	}
	ds, ctx, done, err := toolSearch()
	if err != nil {
		Log.Error("%v", err)
		return 1
	}
	defer done()
	if conf.Directsearch.DateCache {
		if c := newFileDateCache(conf.Directsearch.Host); c != nil {
			ds.SetDateCache(c)
		}
	}
	Log.Info("Building the header index from %s to %s; Ctrl+C stops, a later run resumes", from.Format("02.01.2006"), to.Add(-time.Second).Format("02.01.2006"))
	Log.Info("Index: %s (limit %d MB)", ix.dir, conf.Directsearch.HeaderIndexMaxMB)

	for _, g := range args.Groups {
		res, _, _, err := ds.FastBoundariesInGroup(g, []time.Time{from, to}, boundaryTolerance(), 0, nil)
		if err != nil {
			Log.Error("%s: %v", g, err)
			continue
		}
		first, last := res[0].Low.MessageID, res[1].High.MessageID
		if err := ds.SwitchToGroup(g); err != nil {
			Log.Error("%s: %v", g, err)
			continue
		}
		cov := loadCoverage(ix, g)
		total := last - first + 1
		Log.Info("%s: articles %s to %s (%s)", g, FormatNumberWithApostrophe(first), FormatNumberWithApostrophe(last), FormatNumberWithApostrophe(total))
		start := time.Now()
		var read uint
		names := 0
		// blocks on a fixed grid, so a later run (whose date bounds differ a little) finds the
		// same blocks
		for a := first; a <= last; a = (a/indexBuildBlock + 1) * indexBuildBlock {
			b := min((a/indexBuildBlock+1)*indexBuildBlock-1, last)
			if cov.covers(a, b) {
				read += b - a + 1
				continue
			}
			c := newIndexCollector(ix, g)
			_, err := ds.FastMessageScanner(neverHeader, a, b, nntpDirectSearch.FastScanOptions{SubjectSink: c.Sink}, nil)
			if ctx.Err() != nil {
				fmt.Println()
				Log.Warn("%s: stopped; %s of %s articles are indexed, a later run goes on", g, FormatNumberWithApostrophe(read), FormatNumberWithApostrophe(total))
				return 130
			}
			if err != nil {
				fmt.Println()
				Log.Error("%s: articles %d-%d: %v", g, a, b, err)
				continue
			}
			added, full, err := c.Flush()
			if err != nil {
				fmt.Println()
				Log.Error("%s: %v", g, err)
				return 1
			}
			names += added
			read += b - a + 1
			cov.add(a, b)
			fmt.Printf("\r   %s: %d %% (%s of %s articles), %d names, %s      ", g, read*100/total,
				FormatNumberWithApostrophe(read), FormatNumberWithApostrophe(total), names, time.Since(start).Round(time.Second))
			if full {
				fmt.Println()
				Log.Warn("The header index reached its limit of %d MB (header_index_max_mb)", conf.Directsearch.HeaderIndexMaxMB)
				return 1
			}
		}
		fmt.Println()
		Log.Info("%s: done, %d names in %s", g, names, time.Since(start).Round(time.Second))
	}
	return 0
}

// coverage: the article ranges of a group already read by --build-header-index
type coverage struct {
	path   string
	ranges [][2]uint
}

func loadCoverage(ix *headerIndex, group string) *coverage {
	return loadCoverageFrom(filepath.Join(ix.groupDir(group), "built.txt"))
}

func loadCoverageFrom(path string) *coverage {
	c := &coverage{path: path}
	if f, err := os.Open(c.path); err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			var a, b uint
			if n, _ := fmt.Sscanf(strings.TrimSpace(sc.Text()), "%d %d", &a, &b); n == 2 {
				c.ranges = append(c.ranges, [2]uint{a, b})
			}
		}
		f.Close()
	}
	return c
}

// covers: a..b was read before, give or take coverageSlack articles at the ends (the date
// bounds of the span differ a little from run to run)
func (c *coverage) covers(a, b uint) bool {
	for _, r := range c.ranges {
		if r[0] <= a+coverageSlack && b <= r[1]+coverageSlack {
			return true
		}
	}
	return false
}

const coverageSlack = 100_000

func (c *coverage) add(a, b uint) {
	c.ranges = append(c.ranges, [2]uint{a, b})
	if err := os.MkdirAll(filepath.Dir(c.path), 0o755); err != nil {
		return
	}
	if f, err := os.OpenFile(c.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644); err == nil {
		fmt.Fprintf(f, "%d %d\n", a, b)
		f.Close()
	}
}
