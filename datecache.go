package main

// Date cache: article number -> date per server and group, one point per day, kept between
// searches so the date lookup can start next to the dates in the link instead of galloping
// in from the newest article. The search checks every point it uses again, so stale or
// wrong entries cost time, never a wrong result. Nothing is deleted automatically.
//
// File: <user cache dir>/nzb-monkey-go/dates/<server>/<group>.txt, one "article unixtime"
// per line, sorted by article.

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

type fileDateCache struct {
	dir    string
	mu     sync.Mutex
	groups map[string]map[int64]nntpDirectSearch.DatePoint // group -> day -> point
}

var unsafeName = regexp.MustCompile(`[^A-Za-z0-9._-]`)

// newFileDateCache returns the cache for a server, or nil if there is no cache directory.
func newFileDateCache(server string) *fileDateCache {
	base, err := os.UserCacheDir()
	if err != nil || server == "" {
		return nil
	}
	return &fileDateCache{
		dir:    filepath.Join(base, "nzb-monkey-go", "dates", unsafeName.ReplaceAllString(strings.ToLower(server), "_")),
		groups: map[string]map[int64]nntpDirectSearch.DatePoint{},
	}
}

func (c *fileDateCache) path(group string) string {
	return filepath.Join(c.dir, unsafeName.ReplaceAllString(group, "_")+".txt")
}

func dayOf(p nntpDirectSearch.DatePoint) int64 { return p.Date.Unix() / 86400 }

func (c *fileDateCache) read(group string) map[int64]nntpDirectSearch.DatePoint {
	days := map[int64]nntpDirectSearch.DatePoint{}
	f, err := os.Open(c.path(group))
	if err != nil {
		return days
	}
	defer f.Close()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) != 2 {
			continue
		}
		n, err1 := strconv.ParseUint(fields[0], 10, 64)
		ts, err2 := strconv.ParseInt(fields[1], 10, 64)
		if err1 != nil || err2 != nil || n == 0 {
			continue
		}
		p := nntpDirectSearch.DatePoint{Article: uint(n), Date: time.Unix(ts, 0)}
		days[dayOf(p)] = p
	}
	return days
}

func (c *fileDateCache) load(group string) map[int64]nntpDirectSearch.DatePoint {
	if days, ok := c.groups[group]; ok {
		return days
	}
	days := c.read(group)
	c.groups[group] = days
	return days
}

// Points returns the cached points of a group.
func (c *fileDateCache) Points(group string) []nntpDirectSearch.DatePoint {
	c.mu.Lock()
	defer c.mu.Unlock()
	days := c.load(group)
	out := make([]nntpDirectSearch.DatePoint, 0, len(days))
	for _, p := range days {
		out = append(out, p)
	}
	Log.Debug("Date cache '%s': %d days", group, len(out))
	return out
}

// Add keeps one point per day (the newest observation wins: it was just checked on the
// server) and writes the file, merged with what another instance may have written since.
func (c *fileDateCache) Add(group string, points []nntpDirectSearch.DatePoint) {
	c.mu.Lock()
	defer c.mu.Unlock()
	days := c.load(group)
	for d, p := range c.read(group) { // entries written by another instance in the meantime
		if _, ok := days[d]; !ok {
			days[d] = p
		}
	}
	for _, p := range points {
		if p.Article > 0 && !p.Date.IsZero() {
			days[dayOf(p)] = p
		}
	}
	if err := c.write(group, days); err != nil {
		Log.Debug("Date cache '%s' not saved: %v", group, err)
	}
}

func (c *fileDateCache) write(group string, days map[int64]nntpDirectSearch.DatePoint) error {
	pts := make([]nntpDirectSearch.DatePoint, 0, len(days))
	for _, p := range days {
		pts = append(pts, p)
	}
	sort.Slice(pts, func(i, j int) bool { return pts[i].Article < pts[j].Article })
	if err := os.MkdirAll(c.dir, 0o755); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(c.dir, ".tmp-*")
	if err != nil {
		return err
	}
	w := bufio.NewWriter(tmp)
	for _, p := range pts {
		fmt.Fprintf(w, "%d %d\n", p.Article, p.Date.Unix())
	}
	if err := w.Flush(); err != nil {
		tmp.Close()
		os.Remove(tmp.Name())
		return err
	}
	if err := tmp.Close(); err != nil {
		os.Remove(tmp.Name())
		return err
	}
	return os.Rename(tmp.Name(), c.path(group))
}
