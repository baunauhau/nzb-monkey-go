package main

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func TestJSONSearchCandidates(t *testing.T) {
	var response any
	if err := json.Unmarshal([]byte(`{"data":{"content":[{"id":"one","name":"First","poster":"Poster one","posted":1700000000},{"id":"two","name":"Second","poster":"Poster two","posted":1700000100}]}}`), &response); err != nil {
		t.Fatal(err)
	}
	engine := SearchEngine{jsonPathResults: "data.content.0", jsonPathId: "id", jsonPathSubject: "name", jsonPathPoster: "poster", jsonPathDate: "posted"}
	candidates := engine.jsonSearchCandidates(response)
	if len(candidates) != 2 || strings.Join(candidates[0].id, ",") != "one" || candidates[0].subject != "First" || candidates[0].poster != "Poster one" || !candidates[0].date.Equal(time.Unix(1700000000, 0)) || strings.Join(candidates[1].id, ",") != "two" || candidates[1].subject != "Second" || candidates[1].poster != "Poster two" || !candidates[1].date.Equal(time.Unix(1700000100, 0)) {
		t.Fatalf("candidates = %#v", candidates)
	}
}

func TestLoadNZBMergesCandidates(t *testing.T) {
	responses := map[string]string{
		"/one": `<nzb><head><meta type="source">first</meta></head><file poster="poster" date="1" subject="&quot;alpha.bin&quot; yEnc (1/2)"><groups><group>alt.test</group></groups><segments><segment bytes="5" number="1">segment-one</segment></segments></file></nzb>`,
		"/two": `<nzb><head><meta type="source">second</meta><meta type="extra">value</meta></head><file poster="poster" date="2" subject="&quot;alpha.bin&quot; yEnc (1/2)"><groups><group>alt.test</group></groups><segments><segment bytes="5" number="2">segment-two</segment></segments></file></nzb>`,
	}
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		body, exists := responses[request.URL.Path]
		if !exists {
			http.NotFound(writer, request)
			return
		}
		fmt.Fprint(writer, body)
	}))
	defer server.Close()

	engine := SearchEngine{downloadURL: server.URL + "/%s"}
	merged, err := engine.loadNZB(searchCandidate{id: []string{"one", "two"}})
	if err != nil {
		t.Fatal(err)
	}
	if merged.Files.Len() != 1 || merged.Segments != 2 || merged.TotalSegments != 2 || merged.Bytes != 10 {
		t.Fatalf("merged totals: files=%d/%d segments=%d/%d bytes=%d", merged.Files.Len(), merged.TotalFiles, merged.Segments, merged.TotalSegments, merged.Bytes)
	}
	if len(merged.Files[0].Segments) != 2 || merged.Files[0].Segments[0].Id != "segment-one" || merged.Files[0].Segments[1].Id != "segment-two" {
		t.Errorf("merged duplicate file segments = %#v", merged.Files[0].Segments)
	}
}

func TestMergeCandidatesByPoster(t *testing.T) {
	oldComfort, oldHeader := conf.Comfort, args.Header
	t.Cleanup(func() { conf.Comfort, args.Header = oldComfort, oldHeader })
	args.Header = "x1y2"
	c := func(id, poster, subject string) searchCandidate {
		return searchCandidate{id: []string{id}, poster: poster, subject: subject}
	}
	candidates := []searchCandidate{
		c("a1", "a", `[01/20] - "foo.part01.rar" yEnc (1/50)`),
		c("b1", "b", `[01/20] - "foo.part01.rar" yEnc (1/50)`), // another poster
		c("a2", "a", `[19/20] - "foo.vol03+04.par2" yEnc (1/9)`),
		c("a3", "a", `[01/20] - "bar.part01.rar" yEnc (1/50)`),                   // another post
		c("a4", "a", `x1y2 [3/9] - "q7w8e9.bin" yEnc (1/50)`),                    // names that say nothing,
		c("a5", "a", `x1y2 [4/9] - "z5t4r3.bin" yEnc (1/50)`),                    // but the same header
		c("a6", "a", `[1/2] - "x1y2.e01.part1.rar" yEnc (1/5)`),                  // the header is part of
		c("a7", "a", `[1/2] - "x1y2.e02.part1.rar" yEnc (1/5)`),                  // two different names
		c("n1", "", `"foo.rar" yEnc (1/5)`), c("n2", "", `"foo.rar" yEnc (1/5)`), // unknown poster
	}
	ids := func(list []searchCandidate) string {
		var out []string
		for _, c := range list {
			out = append(out, strings.Join(c.id, "+"))
		}
		return strings.Join(out, " ")
	}
	conf.Comfort.MergeSamePosterResults = true
	if got, want := ids(mergeCandidates(candidates)), "a1+a2 b1 a3 a4+a5 a6 a7 n1 n2"; got != want {
		t.Errorf("joined %s, want %s", got, want)
	}
	conf.Comfort.MergeSamePosterResults = false
	if got := mergeCandidates(candidates); len(got) != len(candidates) {
		t.Errorf("switched off: %s", ids(got))
	}
}

func TestJSONSearchCandidatesCustomPaths(t *testing.T) {
	var response any
	if err := json.Unmarshal([]byte(`{"results":{"items":[{"meta":{"key":42,"labels":["Custom subject"],"poster":"Custom poster","time":"2025-12-11T12:00:00Z"}},{"meta":{"key":"second","time":"1700000000"}},{"meta":{"labels":["No ID"]}}]}}`), &response); err != nil {
		t.Fatal(err)
	}
	engine := SearchEngine{jsonPathResults: "results.items", jsonPathId: "meta.key", jsonPathSubject: "meta.labels.0", jsonPathPoster: "meta.poster", jsonPathDate: "meta.time"}
	candidates := engine.jsonSearchCandidates(response)
	if len(candidates) != 2 {
		t.Fatalf("candidates = %#v", candidates)
	}
	if strings.Join(candidates[0].id, ",") != "42" || candidates[0].subject != "Custom subject" || candidates[0].poster != "Custom poster" || candidates[0].date.Format(time.RFC3339) != "2025-12-11T12:00:00Z" {
		t.Errorf("first candidate = %#v", candidates[0])
	}
	if strings.Join(candidates[1].id, ",") != "second" || candidates[1].subject != "second" || !candidates[1].date.Equal(time.Unix(1700000000, 0)) {
		t.Errorf("second candidate = %#v", candidates[1])
	}
	engine.jsonPathDate = "meta.missing"
	if result := engine.jsonSearchCandidates(response); !result[0].date.IsZero() {
		t.Errorf("missing date = %v", result[0].date)
	}
}

func TestHTMLSearchCandidates(t *testing.T) {
	body := `<a href="/details/first">First &amp; <b>subject</b></a><a href="/details/second">Second subject</a>`
	engine := SearchEngine{regexString: `href="\/details\/([^"]+)"`, groupNoId: 1}
	candidates, err := engine.htmlSearchCandidates(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 || strings.Join(candidates[0].id, ",") != "first" || candidates[0].subject != "First & subject" || strings.Join(candidates[1].id, ",") != "second" || candidates[1].subject != "Second subject" {
		t.Fatalf("candidates = %#v", candidates)
	}
	engine.groupNoId = 2
	if _, err := engine.htmlSearchCandidates(body); err == nil {
		t.Fatal("expected invalid group error")
	}
}

func TestNZBKingSearchCandidates(t *testing.T) {
	body := `<div class='search-subject'>First &amp; subject<br><a href="/nzb:first/">NZB</a><img src="/poster/poster-first"><div class='search-age'>7</div></div><div class='search-subject'>Second subject<br><a href="/nzb:second/">NZB</a><img src="/poster/poster-second"><div class='search-age'>14</div></div>`
	engine := searchEngines["nzbking"]
	candidates, err := engine.htmlSearchCandidates(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 || strings.Join(candidates[0].id, ",") != "first" || candidates[0].subject != "First & subject" || candidates[0].poster != "poster-first" || strings.Join(candidates[1].id, ",") != "second" || candidates[1].subject != "Second subject" || candidates[1].poster != "poster-second" {
		t.Fatalf("candidates = %#v", candidates)
	}
}

// results older than a month are written "1 month", and were not found at all
func TestBinsearchMonths(t *testing.T) {
	engine := searchEngines["binsearch"]
	got, err := engine.htmlSearchCandidates(`<a href="/details/a">A</a><td>1 month</td><a href="/details/b">B</a><td>3 months</td><a href="/details/c">C</a><td>1 year</td>`)
	if err != nil || len(got) != 3 {
		t.Fatalf("candidates = %#v, error = %v", got, err)
	}
	for i, want := range []time.Time{time.Now().AddDate(0, -1, 0), time.Now().AddDate(0, -3, 0), time.Now().AddDate(-1, 0, 0)} {
		if d := got[i].date.Sub(want); d < -time.Minute || d > time.Minute {
			t.Errorf("%s: %v, want %v", got[i].subject, got[i].date, want)
		}
	}
}

// a result without a poster does not get the one of the next result, nor swallow it
func TestSearchCandidatesMissingPoster(t *testing.T) {
	engine := searchEngines["binsearch"]
	got, err := engine.htmlSearchCandidates(`<a href="/details/first">First</a><span>12 days</span><a href="/details/second">Second</a><a href="/search?poster=poster-second">Poster</a><span>14 hours</span>`)
	if err != nil || len(got) != 2 || got[0].poster != "" || got[1].poster != "poster-second" {
		t.Errorf("candidates = %#v, error = %v", got, err)
	}
}

func TestHTMLSearchCandidatesConfiguredGroups(t *testing.T) {
	body := `<a href="/details/first" data-date="2025-12-11" data-poster="poster-first">First &amp; subject</a><a href="/details/second" data-date="1700000000" data-poster="poster-second">Second</a>`
	engine := SearchEngine{regexString: `href="/details/([^\"]+)" data-date="([^\"]+)" data-poster="([^\"]+)">([^<]+)`, groupNoId: 1, groupNoDate: 2, groupNoPoster: 3, groupNoSubject: 4}
	candidates, err := engine.htmlSearchCandidates(body)
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 2 || strings.Join(candidates[0].id, ",") != "first" || candidates[0].subject != "First & subject" || candidates[0].poster != "poster-first" || candidates[0].date.Format(time.DateOnly) != "2025-12-11" || strings.Join(candidates[1].id, ",") != "second" || candidates[1].subject != "Second" || candidates[1].poster != "poster-second" || !candidates[1].date.Equal(time.Unix(1700000000, 0)) {
		t.Fatalf("candidates = %#v", candidates)
	}
	engine.groupNoDate = 5
	if _, err := engine.htmlSearchCandidates(body); err == nil {
		t.Fatal("expected invalid group error")
	}
}

func TestHTMLSearchCandidatesRelativeDates(t *testing.T) {
	for _, test := range []struct {
		name       string
		dateFormat string
		value      string
		days       int
		hours      time.Duration
	}{
		{name: "relative day", dateFormat: "relativeDay", value: "7", days: 7},
		{name: "singular day", dateFormat: "relativeDayHour", value: "1 day", days: 1},
		{name: "plural days", dateFormat: "relativeDayHour", value: "12 days", days: 12},
		{name: "weeks", dateFormat: "relativeDayHour", value: "2 weeks", days: 14},
		{name: "minutes", dateFormat: "relativeDayHour", value: "90 minutes", hours: 90 * time.Minute},
		{name: "singular hour", dateFormat: "relativeDayHour", value: "1 hour", hours: time.Hour},
		{name: "plural hours", dateFormat: "relativeDayHour", value: "14 hours", hours: 14 * time.Hour},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := SearchEngine{regexString: `id="([^"]+)" age="([^"]+)"`, groupNoId: 1, groupNoDate: 2, dateFormat: test.dateFormat}
			before := time.Now()
			candidates, err := engine.htmlSearchCandidates(fmt.Sprintf(`id="result" age="%s"`, test.value))
			after := time.Now()
			if err != nil || len(candidates) != 1 {
				t.Fatalf("candidates = %#v, error = %v", candidates, err)
			}
			earliest := before.AddDate(0, 0, -test.days).Add(-test.hours)
			latest := after.AddDate(0, 0, -test.days).Add(-test.hours)
			if candidates[0].date.Before(earliest) || candidates[0].date.After(latest) {
				t.Errorf("date = %v, want between %v and %v", candidates[0].date, earliest, latest)
			}
		})
	}
}

func TestBinsearchMultiDigitAge(t *testing.T) {
	body := `<a href="/details/first">First</a><a href="/search?poster=poster-first">Poster</a><span>12 days</span><a href="/details/second">Second</a><a href="/search?poster=poster-second">Poster</a><span>14 hours</span>`
	engine := searchEngines["binsearch"]
	candidates, err := engine.htmlSearchCandidates(body)
	if err != nil || len(candidates) != 2 || candidates[0].poster != "poster-first" || candidates[1].poster != "poster-second" || candidates[0].date.IsZero() || candidates[1].date.IsZero() {
		t.Fatalf("candidates = %#v, error = %v", candidates, err)
	}
}

func TestHTMLSearchCandidatesDateFormats(t *testing.T) {
	for _, test := range []struct {
		name       string
		dateFormat string
		value      string
		want       time.Time
	}{
		{name: "unix", dateFormat: "unix timestamp", value: "1700000000", want: time.Unix(1700000000, 0)},
		{name: "custom layout", dateFormat: "02.01.2006", value: "11.12.2025", want: time.Date(2025, 12, 11, 0, 0, 0, 0, time.UTC)},
		{name: "invalid relative unit", dateFormat: "relativeDayHour", value: "2 parsecs"},
		{name: "negative relative age", dateFormat: "relativeDayHour", value: "-2 days"},
		{name: "invalid relative day", dateFormat: "relativeDay", value: "not a day"},
	} {
		t.Run(test.name, func(t *testing.T) {
			engine := SearchEngine{regexString: `id="([^"]+)" age="([^"]+)"`, groupNoId: 1, groupNoDate: 2, dateFormat: test.dateFormat}
			candidates, err := engine.htmlSearchCandidates(fmt.Sprintf(`id="result" age="%s"`, test.value))
			if err != nil || len(candidates) != 1 || !candidates[0].date.Equal(test.want) {
				t.Errorf("candidates = %#v, error = %v, want date %v", candidates, err, test.want)
			}
		})
	}
}

func TestSelectSearchCandidate(t *testing.T) {
	oldComfort := conf.Comfort
	t.Cleanup(func() { conf.Comfort = oldComfort })
	candidates := []searchCandidate{{id: []string{"1"}, subject: "First"}, {id: []string{"2"}, subject: "Second"}}
	for _, test := range []struct {
		name    string
		prompt  bool
		input   string
		wantID  string
		wantErr bool
	}{
		{name: "automatic first", wantID: "1"},
		{name: "select second", prompt: true, input: "2\n", wantID: "2"},
		{name: "retry invalid", prompt: true, input: "3\n2\n", wantID: "2"},
		{name: "no answer", prompt: true, input: "\n", wantID: "1"},
		{name: "ignore all", prompt: true, input: "x\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			conf.Comfort.AskResult = 0
			if test.prompt {
				conf.Comfort.AskResult = 30
			}
			var output bytes.Buffer
			inputs := strings.Split(test.input, "\n")
			readInput := func() string {
				value := inputs[0]
				inputs = inputs[1:]
				return value
			}
			got, err := selectSearchCandidate(candidates, readInput, &output)
			gotID := strings.Join(got.id, ",")
			if gotID != test.wantID || (err != nil) != test.wantErr {
				t.Errorf("selection = %#v, error = %v", got, err)
			}
			if test.prompt && (!strings.Contains(output.String(), "First") || !strings.Contains(output.String(), "Second")) {
				t.Errorf("missing subjects in output: %q", output.String())
			}
		})
	}
}

func TestSelectSearchCandidateLimit(t *testing.T) {
	oldComfort := conf.Comfort
	t.Cleanup(func() { conf.Comfort = oldComfort })
	conf.Comfort.AskResult = 30
	candidates := make([]searchCandidate, 11)
	for index := range candidates {
		candidates[index].id = []string{fmt.Sprintf("id-%d", index+1)}
		candidates[index].subject = fmt.Sprintf("Subject %d", index+1)
	}
	inputs := []string{"11", "10"}
	var output bytes.Buffer
	selected, err := selectSearchCandidate(candidates, func() string {
		input := inputs[0]
		inputs = inputs[1:]
		return input
	}, &output)
	if err != nil || selected.subject != "Subject 10" || len(inputs) != 0 {
		t.Fatalf("selection = %#v, error = %v, remaining inputs = %v", selected, err, inputs)
	}
	if strings.Contains(output.String(), "Subject 11") || !strings.Contains(output.String(), "Subject 10") {
		t.Fatalf("unexpected selection list: %q", output.String())
	}
}

func TestEasynewsGroups(t *testing.T) {
	groups, err := checkResponse([]byte(`{"data":[{"0":"a","2":".rar","7":"poster one","subject":"First subject","10":"first file","19":"one"},{"0":"b","2":".rar","7":"poster two","subject":"Second subject","10":"second file","19":"two"},{"0":"c","2":".rar","7":"poster one","subject":"Another subject","10":"third file","19":"one"}]}`))
	if err != nil {
		t.Fatal(err)
	}
	if len(groups) != 2 || len(groups[0]) != 2 || len(groups[1]) != 1 || groups[0][1].ID != "c" || groups[1][0].ID != "b" {
		t.Fatalf("groups = %#v", groups)
	}
	candidates := easynewsCandidates(groups)
	if candidates[0].subject != "First subject" || candidates[0].poster != "poster one" || candidates[1].subject != "Second subject" || candidates[1].poster != "poster two" {
		t.Fatalf("candidates = %#v", candidates)
	}
}

func TestEasynewsCandidatesMissingSubjects(t *testing.T) {
	groups := [][]easynewsResult{
		{{SetID: "one", Extension: "rar"}, {FileName: "First available subject"}},
		{{SetID: "two", Extension: "rar"}, {FileName: "archive", Extension: ".rar"}},
		{{SetID: "three", Extension: "rar"}},
	}
	candidates := easynewsCandidates(groups)
	for index, want := range []string{"", "", ""} {
		if candidates[index].subject != want {
			t.Errorf("candidate %d = %q, want %q", index, candidates[index].subject, want)
		}
	}
}

func TestEasynewsSelectedGroupDownload(t *testing.T) {
	oldConf, oldArgs, oldStdin, oldInteractive := conf, args, stdinReader, interactive
	t.Cleanup(func() { conf, args, stdinReader, interactive = oldConf, oldArgs, oldStdin, oldInteractive })
	interactive = func() bool { return true }
	conf.Indexer.UseDate = false
	conf.Comfort.AskResult = 30
	conf.Comfort.MergeSamePosterResults, args.Header = true, "subject"
	var downloaded []string
	server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		if request.URL.Path == "/search" {
			fmt.Fprint(writer, `{"data":[{"0":"a","2":".rar","7":"same poster","subject":"First subject","10":"first","19":"one","sig":"a"},{"0":"b","2":".rar","7":"same poster","subject":"Second subject","10":"second","19":"two","sig":"b"},{"0":"c","2":".rar","7":"same poster","subject":"Another subject","10":"third","19":"one","sig":"c"}]}`)
			return
		}
		if err := request.ParseMultipartForm(1 << 20); err != nil {
			t.Errorf("parse form: %v", err)
			return
		}
		downloaded = append(downloaded, request.FormValue("0&sig=a")+request.FormValue("1&sig=c")+request.FormValue("0&sig=b"))
		fmt.Fprint(writer, "invalid NZB")
	}))
	defer server.Close()
	reader, writer, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	if _, err := writer.WriteString("1\n"); err != nil {
		t.Fatal(err)
	}
	writer.Close()
	stdinReader = bufio.NewReader(reader)
	err = easynewsSearch(SearchEngine{searchURL: server.URL + "/search?", downloadURL: server.URL + "/download"}, "test")
	// each upload is loaded by itself: joined at the server, equal parts would be double
	if err == nil || len(downloaded) != 2 || !strings.HasPrefix(downloaded[0], "a|") || !strings.Contains(downloaded[0], "c|") || !strings.HasPrefix(downloaded[1], "b|") {
		t.Fatalf("downloaded = %v, error = %v", downloaded, err)
	}
}

func TestSearchCandidateDownloads(t *testing.T) {
	oldConf, oldArgs, oldStdin, oldInteractive := conf, args, stdinReader, interactive
	t.Cleanup(func() { conf, args, stdinReader, interactive = oldConf, oldArgs, oldStdin, oldInteractive })
	interactive = func() bool { return true }
	conf.Indexer.UseDate = false
	conf.Comfort.AskResult = 30
	for _, test := range []struct {
		name     string
		response string
		search   func(SearchEngine, string) error
		input    string
		wantPath string
	}{
		{name: "HTML second", response: `<a href="/details/one">First</a><a href="/details/two">Second</a>`, search: htmlSearch, input: "2\n", wantPath: "/download/two"},
		{name: "HTML ignored", response: `<a href="/details/one">First</a><a href="/details/two">Second</a>`, search: htmlSearch, input: "X\n"},
		{name: "JSON second", response: `{"data":{"content":[{"id":"one","name":"First"},{"id":"two","name":"Second"}]}}`, search: jsonSearch, input: "2\n", wantPath: "/download/two"},
		{name: "JSON ignored", response: `{"data":{"content":[{"id":"one","name":"First"},{"id":"two","name":"Second"}]}}`, search: jsonSearch, input: "X\n"},
	} {
		t.Run(test.name, func(t *testing.T) {
			var downloadPath string
			server := httptest.NewServer(http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
				if request.URL.Path == "/search" {
					fmt.Fprint(writer, test.response)
					return
				}
				downloadPath = request.URL.Path
				fmt.Fprint(writer, "invalid NZB")
			}))
			defer server.Close()
			reader, writer, err := os.Pipe()
			if err != nil {
				t.Fatal(err)
			}
			defer reader.Close()
			if _, err := writer.WriteString(test.input); err != nil {
				t.Fatal(err)
			}
			writer.Close()
			stdinReader = bufio.NewReader(reader)
			engine := SearchEngine{searchURL: server.URL + "/search?q=%s", downloadURL: server.URL + "/download/%s", regexString: `href="\/details\/([^"]+)"`, groupNoId: 1, jsonPathResults: "data.content.0", jsonPathId: "id", jsonPathSubject: "name", jsonPathDate: "posted"}
			err = test.search(engine, "test")
			if downloadPath != test.wantPath || (err != nil) != (test.wantPath != "") {
				t.Errorf("download path = %q, error = %v", downloadPath, err)
			}
		})
	}
}
