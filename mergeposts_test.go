package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Tensai75/nzbparser"
)

// upload builds an NZB of 4 files with 3 segments each. have lists the segments per file
// number; the message ids carry the upload's name.
func upload(t *testing.T, name, pattern string, date, bytes int, have map[int]string) *nzbparser.Nzb {
	t.Helper()
	nzb := &nzbparser.Nzb{}
	for n := 1; n <= 4; n++ {
		if have[n] == "" {
			continue
		}
		f := nzbparser.NzbFile{Subject: fmt.Sprintf(`[%d/4] - "`+pattern+`" yEnc (1/3)`, n, n), Date: date, Groups: []string{"g." + name}}
		for _, c := range have[n] {
			f.Segments = append(f.Segments, nzbparser.NzbSegment{Bytes: bytes, Number: int(c - '0'), Id: fmt.Sprintf("%s%d%c", name, n, c)})
		}
		nzb.Files = append(nzb.Files, f)
	}
	nzbparser.ScanNzbFile(nzb)
	return nzb
}

func TestMergeNZBs(t *testing.T) {
	all := map[int]string{1: "123", 2: "123", 3: "123", 4: "123"}
	const pat = "foo.part%d.rar"
	up := func(name string, date int, have map[int]string) *nzbparser.Nzb {
		return upload(t, name, pat, date, 1000, have)
	}
	for _, c := range []struct {
		name string
		in   []*nzbparser.Nzb
		want string
	}{
		{"two complete uploads are not mixed, the newest counts", []*nzbparser.Nzb{up("a", 1, all), up("b", 2, all)},
			"b11 b12 b13 b21 b22 b23 b31 b32 b33 b41 b42 b43"},
		{"complete, then a file posted again", []*nzbparser.Nzb{up("a", 1, all), up("b", 2, map[int]string{2: "123"})},
			"a11 a12 a13 b21 b22 b23 a31 a32 a33 a41 a42 a43"},
		{"an older part does not replace anything", []*nzbparser.Nzb{up("a", 1, map[int]string{2: "123"}), up("b", 2, all)},
			"b11 b12 b13 b21 b22 b23 b31 b32 b33 b41 b42 b43"},
		{"a file is missing and was posted again", []*nzbparser.Nzb{up("a", 1, map[int]string{1: "123", 2: "123", 4: "123"}), up("b", 2, map[int]string{3: "123"})},
			"a11 a12 a13 a21 a22 a23 b31 b32 b33 a41 a42 a43"},
		{"gaps are filled from the other upload", []*nzbparser.Nzb{up("a", 1, map[int]string{1: "12", 2: "123", 3: "123", 4: "123"}), up("b", 2, map[int]string{1: "3", 2: "1"})},
			"a11 a12 b13 a21 a22 a23 a31 a32 a33 a41 a42 a43"},
		{"another post", []*nzbparser.Nzb{up("a", 1, map[int]string{1: "123", 2: "123"}), upload(t, "b", "bar.part%d.rar", 2, 1000, map[int]string{3: "123"})},
			"a11 a12 a13 a21 a22 a23"},
		{"packed anew: other segment size", []*nzbparser.Nzb{up("a", 1, map[int]string{1: "12", 2: "123", 3: "123", 4: "123"}), upload(t, "b", pat, 2, 1500, map[int]string{1: "123"})},
			"a11 a12 a21 a22 a23 a31 a32 a33 a41 a42 a43"},
		{"one upload", []*nzbparser.Nzb{up("a", 1, map[int]string{1: "1"})}, "a11"},
	} {
		t.Run(c.name, func(t *testing.T) {
			before := c.in[0].Segments
			got := mergeNZBs(c.in)
			var ids []string
			for _, f := range got.Files {
				for _, s := range f.Segments {
					ids = append(ids, s.Id)
				}
			}
			if s := strings.Join(ids, " "); s != c.want {
				t.Errorf("got  %s\nwant %s", s, c.want)
			}
			if got.Segments != len(ids) || got.Segments > got.TotalSegments {
				t.Errorf("counts %d of %d segments, has %d", got.Segments, got.TotalSegments, len(ids))
			}
			if c.in[0].Segments != before {
				t.Error("the input was changed")
			}
		})
	}
}

func TestComfortSettings(t *testing.T) {
	oldConf, oldFile := conf, confFile
	defer func() { conf, confFile = oldConf, oldFile }()
	for _, c := range []struct {
		name, text string
		want       Comfort
	}{
		{"none", "", defaultComfort},
		{"default configuration", defaultConfig(), defaultComfort},
		{"own", "[COMFORT]\nask_date = -1\nask_widen = 0\nask_search_on = 3\nask_result = 7\nmerge_same_poster_results = false\nenough_missing_segments_percent = 0\n",
			Comfort{false, 0, -1, 0, 3, 7}},
		{"from the old places", "[INDEXER]\nmerge_same_poster_results = false\nprompt_for_multiple_results = false\n[NZBCheck]\nenough_missing_segments_percent = 2\n",
			Comfort{false, 2, 5, 10, 10, 0}},
		{"the new place goes first", "[INDEXER]\nprompt_for_multiple_results = false\nmerge_same_poster_results = false\n[COMFORT]\nask_result = 9\nmerge_same_poster_results = true\n",
			Comfort{true, 0.5, 5, 10, 10, 9}},
	} {
		t.Run(c.name, func(t *testing.T) {
			text := c.text
			if !strings.Contains(text, "[SEARCHENGINES]") {
				text += "[SEARCHENGINES]\nnzbindex = 1\n"
			}
			if !strings.Contains(text, "[GENERAL]") {
				text += "[GENERAL]\ntarget = \"EXECUTE\"\n"
			}
			confFile = filepath.Join(t.TempDir(), "c.conf")
			if err := os.WriteFile(confFile, []byte(text), 0600); err != nil {
				t.Fatal(err)
			}
			loadConfig()
			if conf.Comfort != c.want {
				t.Errorf("got %+v, want %+v", conf.Comfort, c.want)
			}
		})
	}
}
