package main

import (
	"testing"

	"github.com/Tensai75/nzbparser"
)

func TestRepairable(t *testing.T) {
	old := conf.Nzbcheck
	t.Cleanup(func() { conf.Nzbcheck = old })
	post := func(missing, par int, files int) *nzbparser.Nzb {
		n := &nzbparser.Nzb{TotalFiles: 3, TotalSegments: 10_000, Segments: 10_000 - missing}
		n.Files = nzbparser.NzbFiles{
			{Filename: "a.rar", Segments: make(nzbparser.NzbSegments, 9_000)},
			{Filename: "a.par2", Segments: make(nzbparser.NzbSegments, 1)},
			{Subject: `[3/3] - "a.vol00+10.PAR2" yEnc (1/50)`, Segments: make(nzbparser.NzbSegments, par)},
		}[:files]
		return n
	}
	for _, c := range []struct {
		name                string
		missing, par, files int
		enough, maximum     float64
		want                bool
	}{
		{"a few segments, par2 there", 8, 100, 3, 0.5, 1, true},
		{"complete", 0, 100, 3, 0.5, 1, false},
		{"at the limit", 50, 1000, 3, 0.5, 1, false},
		{"just below it", 49, 1000, 3, 0.5, 1, true},
		{"too little par2", 49, 90, 3, 0.5, 1, false},
		{"a file missing", 8, 100, 2, 0.5, 1, false},
		{"switched off", 8, 100, 3, 0, 1, false},
		{"stricter max_missing_segments_percent", 20, 100, 3, 0.5, 0.1, false},
	} {
		conf.Nzbcheck.EnoughMissingPercent, conf.Nzbcheck.MaxMissingSegmentsPercent = c.enough, c.maximum
		if got := repairable(post(c.missing, c.par, c.files)); got != c.want {
			t.Errorf("%s: %v, want %v", c.name, got, c.want)
		}
	}
}
