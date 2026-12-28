package nntp

import (
	"errors"
	"math/rand"
	"testing"
	"time"
)

// "-0800 (UTC)": the numeric offset counts, not the zone comment
func TestParseDateOffsetWithComment(t *testing.T) {
	for _, s := range []string{
		"Fri, 04 Dec 2026 13:53:30 -0800 (UTC)",
		"Fri, 04 Dec 2026 13:53:30 -0800",
	} {
		d, err := parseDate(s)
		if err != nil || d.UTC().Hour() != 21 {
			t.Errorf("%q: got %v, %v; want 21:53:30 UTC", s, d.UTC(), err)
		}
	}
}

// TestFastDate: the hand-written parser gives the instant the layouts give, or
// leaves the string to them. Ported from nzblnk-turbo internal/nzb/date_test.go.
func TestFastDate(t *testing.T) {
	slowDate := func(date string) (time.Time, error) {
		for _, layout := range dateLayouts {
			if tm, err := time.Parse(layout, date); err == nil {
				return tm, nil
			}
		}
		return time.Time{}, errors.New("date cannot be parsed")
	}
	rng := rand.New(rand.NewSource(1))
	zones := []string{"+0000", "-0700", "+0530", "+1400", "-1200", "GMT", "UTC"}
	var cases []string
	for i := 0; i < 20000; i++ {
		tm := time.Unix(rng.Int63n(2_000_000_000), 0).UTC()
		f := []string{"Mon, 02 Jan 2006 15:04:05", "2 Jan 2006 15:04:05", "Mon, 2 Jan 2006 15:04", "02 Jan 2006 15:04"}[rng.Intn(4)]
		cases = append(cases, tm.Format(f)+" "+zones[rng.Intn(len(zones))])
	}
	cases = append(cases, "Sat, 27 Dec 2026 14:03:11 +0000", "Sun, 31 Feb 2016 10:00:00 +0000", "Xyz, 27 Dec 2026 14:03:11 +0000",
		"27 Dec 26 14:03:11 +0000", "27 Dec 2026 14:03:11 EST", "27 Dec 2026 24:03:11 +0000", "27 Dez 2026 14:03:11 +0000",
		"27 Dec 2026 14:03:11 +0060", "27 Dec 2026 14:03:11 +00", "", "garbage", "Sat, 27 Dec 2026 14:03:11")
	fast := 0
	for _, c := range cases {
		want, werr := slowDate(c)
		got, ok := fastDate(c)
		if ok {
			fast++
			if werr != nil || !got.Equal(want) {
				t.Fatalf("%q: fast %v, layouts %v %v", c, got, want, werr)
			}
		}
		g, err := parseDate(c)
		if (err == nil) != (werr == nil) || !g.Equal(want) {
			t.Fatalf("%q: parseDate %v %v, layouts %v %v", c, g, err, want, werr)
		}
	}
	if fast < 20000 {
		t.Fatalf("only %d of the usual forms read fast", fast)
	}
}
