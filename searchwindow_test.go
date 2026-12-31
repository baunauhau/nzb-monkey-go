package main

import (
	"bufio"
	"io"
	"net"
	"strings"
	"sync"
	"testing"
	"time"
)

// keepSearchState restores everything a search changes
func keepSearchState(t *testing.T) {
	t.Helper()
	oldArgs, oldConf, oldPool, oldStart, oldEnd, oldCache, oldResults := args, conf, pool, startDate, endDate, cacheStore, results
	reset := func() { noDateWindow, dateGuessed, widenFactor, scanned = false, false, 1, map[string][2]uint{} }
	reset()
	t.Cleanup(func() {
		args, conf, pool, results = oldArgs, oldConf, oldPool, oldResults
		startDate, endDate, cacheStore = oldStart, oldEnd, oldCache
		reset()
	})
}

func TestParseDateHint(t *testing.T) {
	now := time.Date(2026, 12, 5, 2, 30, 0, 0, time.Local)
	cases := []struct {
		in     string
		center time.Time
		isDay  bool
		bad    bool
	}{
		{"2026-12-03", time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local), true, false},
		{"03.12.2026", time.Date(2026, 12, 3, 12, 0, 0, 0, time.Local), true, false},
		{"yesterday", time.Date(2026, 12, 4, 12, 0, 0, 0, time.Local), true, false},
		{"Heute", time.Date(2026, 12, 5, 12, 0, 0, 0, time.Local), true, false},
		{"3d", now.Add(-72 * time.Hour), false, false},
		{"12h", now.Add(-12 * time.Hour), false, false},
		{"90m", now.Add(-90 * time.Minute), false, false},
		{"2026-02-30", time.Time{}, false, true},
		{"2026-12-07", time.Time{}, false, true}, // future
		{"next week", time.Time{}, false, true},
	}
	for _, c := range cases {
		h, err := parseDateHint(c.in, now)
		if c.bad {
			if err == nil {
				t.Errorf("%q: expected an error, got %+v", c.in, h)
			}
			continue
		}
		if err != nil || !h.set || !h.center.Equal(c.center) || h.isDay != c.isDay {
			t.Errorf("%q: got %+v, %v; want center %v isDay %v", c.in, h, err, c.center, c.isDay)
		}
	}
}

func TestExactTime(t *testing.T) {
	keepSearchState(t)
	args.IsTimestamp, args.UnixDate = true, 1797505201
	if !exactTime() {
		t.Error("a time to the second is not taken as exact")
	}
	args.UnixDate = 1797505200 // on the full hour
	if exactTime() {
		t.Error("a time on the full hour is taken as exact")
	}
	args.UnixDate++
	widenFactor = 2 // the place itself has been searched
	if exactTime() {
		t.Error("exact after widening")
	}
	widenFactor, dateGuessed = 1, true
	if exactTime() {
		t.Error("a typed time is taken as exact")
	}
}

func TestSearchWindow(t *testing.T) {
	keepSearchState(t)
	conf.Directsearch.Hours, conf.Directsearch.ForwardHours, conf.Directsearch.NoDateHours = 12, 6, 72
	args.UnixDate, args.IsTimestamp, args.NoWait = 1_000_000_000, true, true
	check := func(name string, back, fwd int64) {
		t.Helper()
		setSearchWindow()
		if startDate != args.UnixDate-back*3600 || endDate != args.UnixDate+fwd*3600 {
			t.Errorf("%s: window -%d h / +%d h, want -%d / +%d", name, (args.UnixDate-startDate)/3600, (endDate-args.UnixDate)/3600, back, fwd)
		}
	}
	check("time", 12, 6)
	args.IsTimestamp = false
	check("day", 12, 30)

	conf.Directsearch.WidenWindow = 2
	if !widenWindow() {
		t.Fatal("not widened")
	}
	check("widened once", 24, 36)
	if !widenWindow() {
		t.Fatal("not widened twice")
	}
	check("widened twice", 48, 48)
	if widenWindow() {
		t.Fatal("widened a third time without asking")
	}
	widenFactor, conf.Directsearch.WidenWindow = 1, 0
	if widenWindow() {
		t.Fatal("widened although switched off")
	}

	args.UnixDate = 0
	chooseDate() // nobody to ask
	if !noDateWindow || args.UnixDate == 0 || exactTime() {
		t.Fatalf("no date: noDateWindow %v, date %d, exact %v", noDateWindow, args.UnixDate, exactTime())
	}
	check("no date", 72, 0)
}

// a prompt that timed out leaves its read waiting: the next prompt gets the line
func TestInputWithin(t *testing.T) {
	old := stdinReader
	r, w := io.Pipe()
	stdinReader = bufio.NewReader(r)
	t.Cleanup(func() { stdinReader, pendingInput = old, nil; w.Close() })
	if text, ok := inputWithin(20 * time.Millisecond); ok || text != "" {
		t.Fatalf("got %q, %v without input", text, ok)
	}
	go io.WriteString(w, "3d\nx\n")
	if text, ok := inputWithin(5 * time.Second); !ok || text != "3d" {
		t.Fatalf("got %q, %v, want 3d", text, ok)
	}
	if text := inputReader(); text != "x" {
		t.Fatalf("got %q, want x", text)
	}
}

// Nothing found: the window is widened twice, and what was searched is not read again.
func TestDirectSearchWidens(t *testing.T) {
	keepSearchState(t)
	listener := serveTinyNNTP(t)
	defer listener.Close()
	var mu sync.Mutex
	read := make([]int, tinyGroups["alt.binaries.small"]+1)
	record := func(first, last int) {
		mu.Lock()
		defer mu.Unlock()
		for i := first; i <= last; i++ {
			read[i]++
		}
	}
	tinySubjects.Store(&record)
	defer tinySubjects.Store(nil)

	args.Header, args.Groups, args.NoWait = "unlikely-subject", []string{"alt.binaries.small"}, true
	args.UnixDate, args.IsTimestamp = tinyEpoch.Add(50000*time.Second).Unix(), true
	conf.Directsearch = DirectSearch{
		Host: "127.0.0.1", Port: listener.Addr().(*net.TCPAddr).Port, Username: "u", Password: "p", Connections: 4,
		Hours: 3, ForwardHours: 3, WidenWindow: 2, FastScan: true, StopWhenComplete: true, MaxScanArticles: 1_000_000,
	}
	cacheStore, results = nil, nil
	out, _ := captureLogs(t, func() {
		if err := nzbdirectsearch(SearchEngine{}, "test"); err != nil {
			t.Error(err)
		}
	})
	if n := strings.Count(out, "widening the search window"); n != 2 {
		t.Errorf("widened %d times, want 2:\n%s", n, out)
	}
	// 3 h = 10,800 articles, 12 h = 43,200 on each side of article 50,000
	covered, total := 0, 0
	for i, n := range read {
		total += n
		if n > 0 {
			covered++
		} else if i > 8000 && i < 92000 {
			t.Fatalf("article %d never read", i)
		}
	}
	if total > covered*13/10 {
		t.Errorf("%d articles read for %d in the window: read again after widening", total, covered)
	}
	t.Logf("%d articles read, %d different ones", total, covered)
}
