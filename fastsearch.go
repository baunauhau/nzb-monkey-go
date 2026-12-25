package main

// The fast direct search (fast_scan = true): the search window of all groups is looked up
// at the same time, the group with the fewest articles is searched first, outward from the
// date in the link, and a complete post ends the search. If the post found is incomplete,
// the other groups are searched only around its time span.

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
	"github.com/Tensai75/nzbparser"
	progressbar "github.com/schollz/progressbar/v3"
)

// narrowMargin: the other groups of a crosspost are searched this far around the post
const narrowMargin = time.Hour

type fastPlan struct {
	group               string
	ds                  *nntpDirectSearch.DirectSearch
	first, center, last uint
	err                 error
}

func (p *fastPlan) size() uint { return p.last - p.first + 1 }

func fastSearchGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, name string) error {
	targets := []time.Time{time.Unix(startDate, 0), time.Unix(args.UnixDate, 0), time.Unix(endDate, 0)}
	Log.Info("Looking up the search window from %s to %s in %d group(s) ...",
		targets[0].Format("02.01.2006 15:04 MST"), targets[2].Format("02.01.2006 15:04 MST"), len(args.Groups))
	t0 := time.Now()
	plans := planGroups(ctx, cfg, targets)
	Log.Info("Search window found in %s", time.Since(t0).Round(100*time.Millisecond))

	var span []int64 // earliest and latest file date of a post found incomplete
	searched := 0
	for _, p := range plans {
		if p.err != nil {
			Log.Error("Group '%s': %v", p.group, p.err)
			continue
		}
		if searched > 0 && conf.Directsearch.FirstGroupOnly {
			Log.Info("Skipping other groups based on config settings.")
			return nil
		}
		if span != nil {
			narrow(p, span)
		}
		searched++
		Log.Info("Searching in group '%s' (%s articles) ...", p.group, FormatNumberWithApostrophe(p.size()))
		nzbs, err := fastScanGroup(p)
		if err != nil {
			Log.Error("Group '%s': %v", p.group, err)
			continue
		}
		if len(nzbs) == 0 {
			Log.Warn("No result found in group '%s'", p.group)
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
			processResult(nzb, name)
			if nzb.Files.Len() >= nzb.TotalFiles && nzb.Segments >= nzb.TotalSegments {
				complete = true
			}
		}
		if complete && conf.Directsearch.StopWhenComplete {
			Log.Info("Complete post found in '%s': skipping the remaining groups", p.group)
			return nil
		}
		if !complete && span == nil {
			span = nzbDateSpan(nzbs)
		}
	}
	return nil
}

// planGroups looks up the window of every group at the same time, each with its own
// DirectSearch on the shared pool, and returns the groups smallest window first (failed
// lookups last).
func planGroups(ctx context.Context, cfg nntpDirectSearch.DirectSearchConfig, targets []time.Time) []*fastPlan {
	plans := make([]*fastPlan, len(args.Groups))
	var wg sync.WaitGroup
	for i, g := range args.Groups {
		p := &fastPlan{group: g}
		plans[i] = p
		wg.Go(func() {
			p.ds, p.err = nntpDirectSearch.New(pool, ctx)
			if p.err != nil {
				return
			}
			logForwarders.Go(func() { forwardLog(ctx, p.ds) })
			c := cfg
			c.Connections = max(4, cfg.Connections/uint(len(args.Groups)))
			if p.err = p.ds.SetConfig(c); p.err != nil {
				return
			}
			if p.err = p.ds.SwitchToGroup(g); p.err != nil {
				return
			}
			res, err := p.ds.FastBoundaries(targets, tolerance())
			if err != nil {
				p.err = fmt.Errorf("date lookup failed: %v", err)
				return
			}
			p.first, p.center, p.last = res[0].Low, res[1].Low, res[2].High
			p.ds.SetConfig(cfg) // the scan uses all connections
		})
	}
	wg.Wait()
	sort.SliceStable(plans, func(i, j int) bool {
		if (plans[i].err == nil) != (plans[j].err == nil) {
			return plans[i].err == nil
		}
		return plans[i].size() < plans[j].size()
	})
	return plans
}

// narrow limits a group to the time span of a post found incomplete in another group.
func narrow(p *fastPlan, span []int64) {
	from, to := time.Unix(span[0], 0).Add(-narrowMargin), time.Unix(span[1], 0).Add(narrowMargin)
	res, err := p.ds.FastBoundaries([]time.Time{from, time.Unix(span[0], 0), to}, tolerance())
	if err != nil {
		Log.Debug("Narrowing the search in '%s' failed: %v", p.group, err)
		return
	}
	p.first, p.center, p.last = res[0].Low, res[1].Low, res[2].High
	Log.Info("Post found incomplete: searching '%s' only from %s to %s", p.group,
		from.Format("02.01.2006 15:04 MST"), to.Format("02.01.2006 15:04 MST"))
}

func fastScanGroup(p *fastPlan) ([]*nzbparser.Nzb, error) {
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
	bar := progressbar.NewOptions(int(p.size()), opts...)
	t0 := time.Now()
	nzbs, err := p.ds.FastMessageScanner(args.Header, p.first, p.last, nntpDirectSearch.FastScanOptions{
		Center:           p.center,
		StopWhenComplete: conf.Directsearch.StopWhenComplete,
		ProbeSpacing:     probeSpacing(p.size()),
	}, func() { bar.Add(1) })
	bar.ChangeMax64(int64(p.ds.GetLinesRead()))
	bar.Finish()
	fmt.Println()
	Log.Info("Scan completed in %s, %s subjects read", time.Since(t0).Round(100*time.Millisecond),
		FormatNumberWithApostrophe(uint(p.ds.GetLinesRead())))
	return nzbs, err
}

// probeSpacing: about 5 minutes of the group's volume, at least 20,000 articles
func probeSpacing(size uint) uint {
	secs := endDate - startDate
	if secs <= 0 {
		return 0
	}
	return max(uint(float64(size)/float64(secs)*300), 20000)
}

func tolerance() time.Duration {
	return time.Duration(conf.Directsearch.BoundariesScannerTolerance) * time.Second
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

// logForwarders: the goroutines of forwardLog (they end with the search context)
var logForwarders sync.WaitGroup

func forwardLog(ctx context.Context, ds *nntpDirectSearch.DirectSearch) {
	for {
		select {
		case <-ctx.Done():
			return
		case m := <-ds.Log:
			Log.Debug("NNTPDirectSearch: %s", m)
		}
	}
}
