package main

import (
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

// TestSearchWindowDay: a day only covers hours before it, the day, and at most dayAfter
// (times the widening) after it; an exact time covers hours / forward_hours around it.
func TestSearchWindowDay(t *testing.T) {
	oldArgs, oldConf, oldF, oldND := args, conf, widenFactor, noDateWindow
	t.Cleanup(func() { args, conf, widenFactor, noDateWindow = oldArgs, oldConf, oldF, oldND })
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.Local)
	args.UnixDate, args.IsTimestamp, noDateWindow = day.Unix(), false, false
	conf.Directsearch.Hours, conf.Directsearch.ForwardHours = 30, 12
	h := int64(3600)
	for _, c := range []struct {
		factor     int
		start, end int64 // hours relative to the day
	}{{1, -30, 28}, {2, -60, 32}, {4, -120, 40}, {16, -480, 24 + 64}} {
		widenFactor = c.factor
		setSearchWindow()
		if startDate != day.Unix()+c.start*h || endDate != day.Unix()+c.end*h {
			t.Fatalf("factor %d: %+d h / %+d h, want %+d / %+d", c.factor,
				(startDate-day.Unix())/h, (endDate-day.Unix())/h, c.start, c.end)
		}
	}
	if got := time.Unix(scanCenterUnix(), 0); got.Hour() != 16 {
		t.Fatalf("day link starts at %v, want 16:00", got)
	}
	if got := time.Unix(alsoUnix(), 0); got.Hour() != 6 {
		t.Fatalf("second start at %v, want 06:00", got)
	}
	args.IsTimestamp, widenFactor = true, 1
	setSearchWindow()
	if startDate != day.Unix()-30*h || endDate != day.Unix()+12*h || alsoUnix() != 0 {
		t.Fatalf("exact time: %+d h / %+d h, also %d", (startDate-day.Unix())/h, (endDate-day.Unix())/h, alsoUnix())
	}
}

// TestWidenWindow: doubled twice without asking, then (no terminal in tests) stop.
func TestWidenWindow(t *testing.T) {
	oldArgs, oldConf, oldF := args, conf, widenFactor
	t.Cleanup(func() { args, conf, widenFactor = oldArgs, oldConf, oldF })
	conf.Directsearch.Hours, conf.Directsearch.ForwardHours = 30, 12
	args.IsTimestamp, widenFactor = true, 1
	for _, want := range []int{2, 4} {
		if !widenWindow() || widenFactor != want {
			t.Fatalf("automatic widening: factor %d, want %d", widenFactor, want)
		}
	}
	if widenWindow() {
		t.Fatal("widened a third time without asking")
	}
}

// TestAlsoArticle: the second start is placed from the lookup's date points.
func TestAlsoArticle(t *testing.T) {
	oldArgs, oldND := args, noDateWindow
	t.Cleanup(func() { args, noDateWindow = oldArgs, oldND })
	day := time.Date(2026, 12, 5, 0, 0, 0, 0, time.Local)
	args.UnixDate, args.IsTimestamp, noDateWindow = day.Unix(), false, false
	pts := []nntpDirectSearch.DatePoint{{Article: 1000, Date: day}, {Article: 2200, Date: day.Add(12 * time.Hour)}}
	if a := alsoArticle(pts, 500, 5000); a != 1600 {
		t.Fatalf("second start at %d, want 1600 (06:00)", a)
	}
	if a := alsoArticle(pts, 1700, 5000); a != 0 {
		t.Fatalf("outside the window: %d, want 0", a)
	}
	args.IsTimestamp = true
	if a := alsoArticle(pts, 500, 5000); a != 0 {
		t.Fatalf("exact time: %d, want no second start", a)
	}
}
