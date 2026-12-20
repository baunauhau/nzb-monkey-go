package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

// buildDateCacheCmd (--build-date-cache): fills the date cache of the -g groups for the
// last --cache-days days, coarse first, one point per day. Ctrl+C stops after the current
// round; everything probed so far is kept and a later run goes on from there.
func buildDateCacheCmd() int {
	if !conf.Directsearch.DateCache {
		Log.Error("The date cache is switched off (date_cache = false)")
		return 1
	}
	cache := newFileDateCache(conf.Directsearch.Host)
	if cache == nil {
		Log.Error("The date cache directory could not be created")
		return 1
	}
	ds, ctx, done, err := toolSearch()
	if err != nil {
		Log.Error("%v", err)
		return 1
	}
	defer done()
	ds.SetDateCache(cache)

	to := time.Now()
	from := to.AddDate(0, 0, -max(1, args.CacheDays))
	Log.Info("Building the date cache for %d days (%s to %s), coarse first; Ctrl+C stops, a later run resumes",
		max(1, args.CacheDays), from.Format("02.01.2006"), to.Format("02.01.2006"))
	Log.Info("Cache: %s", cache.dir)
	code := 0
	for _, g := range args.Groups {
		start := time.Now()
		var last time.Duration
		probed, err := ds.BuildDateCache(g, nntpDirectSearch.DateCacheBuildOptions{
			From: from, To: to,
			OnRound: func(points int, widest time.Duration) {
				last = widest
				fmt.Printf("\r   %s: %d points, widest gap %s, %s      ", g, points, formatGap(widest), time.Since(start).Round(time.Second))
			},
		})
		fmt.Println()
		switch {
		case ctx.Err() != nil:
			Log.Warn("%s: stopped after %d probes (%s); the points so far are kept", g, probed, time.Since(start).Round(time.Second))
			return 130
		case err != nil:
			Log.Error("%s: %v", g, err)
			code = 1
		default:
			if last == 0 {
				Log.Info("%s: complete, %d probes in %s", g, probed, time.Since(start).Round(time.Second))
			} else {
				Log.Info("%s: done, %d probes in %s (a gap of %s could not be split further)", g, probed, time.Since(start).Round(time.Second), formatGap(last))
			}
		}
	}
	return code
}

func formatGap(d time.Duration) string {
	if d >= 48*time.Hour {
		return fmt.Sprintf("%d days", int(d.Hours()/24))
	}
	return d.Round(time.Minute).String()
}

// toolSearch sets up the connection pool and a DirectSearch for the builder commands; Ctrl+C
// cancels its context. done closes everything.
func toolSearch() (*nntpDirectSearch.DirectSearch, context.Context, func(), error) {
	if err := initNntpPool(); err != nil {
		return nil, nil, nil, err
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	done := func() {
		stop()
		pool.Close()
	}
	ds, err := nntpDirectSearch.New(pool, ctx)
	if err != nil {
		done()
		return nil, nil, nil, err
	}
	if err := ds.SetConfig(nntpDirectSearch.DirectSearchConfig{
		Connections:                uint(conf.Directsearch.Connections),
		Step:                       uint(conf.Directsearch.Step),
		OverviewRetries:            uint(conf.Directsearch.OverviewRetries),
		OverviewTimeout:            uint(conf.Directsearch.OverviewTimeout),
		BoundariesScannerStep:      uint(conf.Directsearch.BoundariesScannerStep),
		BoundariesScannerTolerance: uint(conf.Directsearch.BoundariesScannerTolerance),
		FastBoundariesMinSpan:      5000,
	}); err != nil {
		done()
		return nil, nil, nil, err
	}
	go func() {
		for m := range ds.Log {
			Log.Debug("NNTPDirectSearch: %s", m)
		}
	}()
	return ds, ctx, done, nil
}
