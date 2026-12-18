package main

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

func TestFileDateCache(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t0 := time.Date(2026, 1, 30, 12, 0, 0, 0, time.UTC)
	pt := func(n uint, h int) nntpDirectSearch.DatePoint {
		return nntpDirectSearch.DatePoint{Article: n, Date: t0.Add(time.Duration(h) * time.Hour)}
	}
	c := newFileDateCache("News.Example.com:563")
	if c == nil {
		t.Fatal("no cache dir")
	}
	// two points on the same day: one kept; another day: kept too
	c.Add("alt.binaries.test", []nntpDirectSearch.DatePoint{pt(100, 0), pt(110, 1), pt(5000, 48)})
	if got := len(c.Points("alt.binaries.test")); got != 2 {
		t.Fatalf("%d points, want 2 (one per day)", got)
	}
	// another instance wrote a further day in the meantime: merged, not lost
	other := newFileDateCache("News.Example.com:563")
	other.Add("alt.binaries.test", []nntpDirectSearch.DatePoint{pt(9000, 96)})
	c.Add("alt.binaries.test", []nntpDirectSearch.DatePoint{pt(7000, 72)})
	fresh := newFileDateCache("News.Example.com:563")
	if got := len(fresh.Points("alt.binaries.test")); got != 4 {
		t.Fatalf("%d points after merge, want 4", got)
	}
	if _, err := os.Stat(filepath.Join(c.dir, "alt.binaries.test.txt")); err != nil {
		t.Fatal(err)
	}
	if filepath.Base(c.dir) != "news.example.com_563" {
		t.Errorf("server dir %q", filepath.Base(c.dir))
	}
}

func TestEstimateArticle(t *testing.T) {
	t0 := time.Date(2026, 1, 30, 0, 0, 0, 0, time.UTC)
	pts := []nntpDirectSearch.DatePoint{{Article: 3000, Date: t0.Add(48 * time.Hour)}, {Article: 1000, Date: t0}, {Article: 2000, Date: t0.Add(24 * time.Hour)}}
	if n, ok := estimateArticle(pts, t0.Add(36*time.Hour)); !ok || n != 2500 {
		t.Errorf("got %d %v, want 2500", n, ok)
	}
	if _, ok := estimateArticle(pts, t0.Add(72*time.Hour)); ok {
		t.Error("estimated beyond the newest cached point")
	}
}
