package main

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

func TestSameNumbering(t *testing.T) {
	dir := t.TempDir()
	// a-b and b-c: a counts alike with c through b.
	for _, pair := range [][2]string{{"a-key", "b-key"}, {"b-key", "c-key"}} {
		if ok, err := addSameNumbering(dir, pair[0], pair[1], "test"); err != nil || !ok {
			t.Fatalf("addSameNumbering(%v) = %v, %v", pair, ok, err)
		}
	}
	same := sameNumbering(dir)
	if got := fmt.Sprint(same["a-key"]); got != "[b-key c-key]" {
		t.Fatalf("same[a-key] = %s", got)
	}
	if got := fmt.Sprint(same["c-key"]); got != "[a-key b-key]" {
		t.Fatalf("same[c-key] = %s", got)
	}
	// Already implied pairs are not recorded again.
	if ok, err := addSameNumbering(dir, "a-key", "c-key", "test"); err != nil || ok {
		t.Fatalf("addSameNumbering(transitive) = %v, %v", ok, err)
	}
	if ok, err := addSameNumbering(dir, "x", "x", "test"); err != nil || ok {
		t.Fatalf("addSameNumbering(same) = %v, %v", ok, err)
	}
	// The file is append-only text: unknown servers and comments are ignored.
	if err := os.WriteFile(filepath.Join(dir, sameNumberingFile),
		[]byte("# comment\na-key b-key points\nb-key c-key points\nbroken-line\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := fmt.Sprint(sameNumbering(dir)["a-key"]); got != "[b-key c-key]" {
		t.Fatalf("same after rewrite = %s", got)
	}
}

// spoolPoints returns count points, one per day, articles step apart.
func spoolPoints(base, step, count int) []nntpDirectSearch.DatePoint {
	var pts []nntpDirectSearch.DatePoint
	for i := 0; i < count; i++ {
		pts = append(pts, nntpDirectSearch.DatePoint{
			Article: base + i*step,
			Date:    time.Unix(1_700_000_000+int64(i)*86400, 0),
		})
	}
	return pts
}

// jittered returns the same numbering sampled at slightly different articles
// and times of the same days, as a second host of the same provider records
// them.
func jittered(pts []nntpDirectSearch.DatePoint, artShift int) []nntpDirectSearch.DatePoint {
	out := make([]nntpDirectSearch.DatePoint, 0, len(pts))
	for i, p := range pts {
		out = append(out, nntpDirectSearch.DatePoint{
			Article: p.Article + artShift + i%5,
			Date:    p.Date.Add(time.Duration(i%7) * time.Minute),
		})
	}
	return out
}

func TestCompareAndDetectSameNumbering(t *testing.T) {
	dir := t.TempDir()
	ca := newDirectsearchDateCache(dir, "News.A.example:563", 1<<20)
	cb := newDirectsearchDateCache(dir, "news.b.example:563", 1<<20)
	cc := newDirectsearchDateCache(dir, "news.c.example:563", 1<<20)

	// Five groups with 25 days each: 125 compared days.
	for g := 0; g < 5; g++ {
		group := fmt.Sprintf("a.b.group%d", g)
		pts := spoolPoints(1000, 50, 25)
		ca.add(group, 1, 1_000_000, pts)
		cb.add(group, 1, 1_000_000, jittered(pts, 3))
		cc.add(group, 1, 1_000_000, spoolPoints(500_000, 37, 25))
	}
	// A group only a has cannot decide anything.
	ca.add("a.b.only-a", 1, 1_000_000, spoolPoints(10, 5, 25))

	if v, n := compareNumbering(ca.root, ca.serverKey, cb.serverKey); v != numberingSame || n < compareAllDays {
		t.Fatalf("compare a/b = %v (%d)", v, n)
	}
	if v, _ := compareNumbering(ca.root, ca.serverKey, cc.serverKey); v != numberingDifferent {
		t.Fatalf("compare a/c = %v", v)
	}

	found := detectSameNumbering(ca.root)
	if len(found) != 1 || found[0][0] != ca.serverKey || found[0][1] != cb.serverKey {
		t.Fatalf("detect = %v", found)
	}
	if again := detectSameNumbering(ca.root); len(again) != 0 {
		t.Fatalf("detect again = %v", again)
	}
	if same := sameNumbering(ca.root); len(same[ca.serverKey]) != 1 || same[ca.serverKey][0] != cb.serverKey {
		t.Fatalf("same[%s] = %v", ca.serverKey, same)
	}
}

func TestCompareNumberingUndecided(t *testing.T) {
	dir := t.TempDir()
	ca := newDirectsearchDateCache(dir, "a:119", 1<<20)
	cb := newDirectsearchDateCache(dir, "b:119", 1<<20)
	// Too few days to judge (less than compareMinDays).
	ca.add("g", 1, 1_000_000, spoolPoints(100, 10, 5))
	cb.add("g", 1, 1_000_000, spoolPoints(102, 10, 5))
	if v, _ := compareNumbering(ca.root, ca.serverKey, cb.serverKey); v != numberingUndecided {
		t.Fatalf("compare = %v", v)
	}
}

func TestDateCachePeerPoints(t *testing.T) {
	dir := t.TempDir()
	ca := newDirectsearchDateCache(dir, "a:119", 1<<20)
	cb := newDirectsearchDateCache(dir, "b:119", 1<<20)
	ca.peers = []string{cb.serverKey}

	ca.add("g", 1, 1_000_000, []nntpDirectSearch.DatePoint{datePoint(100, 0), datePoint(300, 2)})
	cb.add("g", 1, 1_000_000, []nntpDirectSearch.DatePoint{datePoint(200, 1), datePoint(400, 3)})

	got := ca.points("g", 1, 1_000_000)
	if len(got) != 4 {
		t.Fatalf("merged points = %+v", got)
	}
	var arts []int
	for _, p := range got {
		arts = append(arts, p.Article)
	}
	if !sort.IntsAreSorted(arts) {
		t.Fatalf("merged points not sorted: %v", arts)
	}

	// A peer file written for a newer article range is not reused.
	cb.add("g", 1, 5_000_000, []nntpDirectSearch.DatePoint{datePoint(2_000_000, 4)})
	for _, p := range ca.points("g", 1, 1_000_000) {
		if p.Article > 1_000_000 {
			t.Fatalf("stale peer generation leaked point %+v", p)
		}
	}
}

func TestDatesAsServerKey(t *testing.T) {
	servers := []UsenetServer{
		{Host: "News.A.example", Port: 563},
		{Host: "news.b.example", Port: 443},
	}
	if key, ok := datesAsServerKey("news.a.example", servers); !ok || key != namespaceKey("news.a.example:563") {
		t.Fatalf("host match = %q, %v", key, ok)
	}
	if key, ok := datesAsServerKey("news.b.example:443", servers); !ok || key != namespaceKey("news.b.example:443") {
		t.Fatalf("host:port match = %q, %v", key, ok)
	}
	if _, ok := datesAsServerKey("news.b.example:563", servers); ok {
		t.Fatal("wrong port must not match")
	}
	if _, ok := datesAsServerKey("news.c.example", servers); ok {
		t.Fatal("unknown host must not match")
	}
}
