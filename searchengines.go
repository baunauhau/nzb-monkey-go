package main

import (
	"encoding/json"
	"encoding/xml"
	"fmt"
	stdhtml "html"
	"io"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Tensai75/nzbparser"
	"golang.org/x/net/html"
)

// search engine structure
type SearchEngine struct {
	name            string
	signinPage      string
	signinURL       string
	searchURL       string
	dateQuery       func(date time.Time) string
	maxRetention    int
	downloadURL     string
	regexString     string // Regular expression string for extracting search results
	groupNoId       int    // Group number for the ID in the regex match
	groupNoSubject  int    // Group number for the subject in the regex match
	groupNoPoster   int    // Group number for the poster in the regex match
	regexPoster     string // or: regular expression for the poster (group 1) within a match
	groupNoDate     int    // Group number for the date in the regex match
	jsonPathResults string // JSON path to the search results array in the API response
	jsonPathId      string // JSON path to the ID field in the search result
	jsonPathSubject string // JSON path to the subject field in the search result
	jsonPathPoster  string // JSON path to the poster field in the search result
	jsonPathDate    string // JSON path to the date field in the search result
	dateFormat      string // Date format used by the search engine
	search          func(engine SearchEngine, name string) error
	stringRegx      []RegexPattern
	apikey          string
}

type RegexPattern struct {
	pattern     string
	replacement string
}

type searchCandidate struct {
	id      []string
	date    time.Time
	subject string
	poster  string
}

// search engines map
type SearchEngines map[string]SearchEngine

// global searchEngines map
var searchEngines = SearchEngines{
	"nzbindex": SearchEngine{
		name:      "NZBIndex",
		searchURL: "https://nzbindex.com/api/search?q=%s",
		dateQuery: func(date time.Time) string {
			days := int(time.Since(date).Hours() / 24)
			return fmt.Sprintf("&minage=%d&maxage=%d", days-max(0, conf.Indexer.DateRange), days+max(1, conf.Indexer.DateRange))
		},
		maxRetention:    400,
		downloadURL:     "https://nzbindex.com/api/download/%s.nzb",
		jsonPathResults: "data.content.0",
		jsonPathId:      "id",
		jsonPathSubject: "name",
		jsonPathDate:    "posted",
		jsonPathPoster:  "poster",
		dateFormat:      "unix timestamp",
		search:          jsonSearch,
	},
	"nzbking": SearchEngine{
		name:       "NZBKing",
		signinPage: "https://nzbking.com/signin.html",
		signinURL:  "https://nzbking.com/signin/",
		searchURL:  "https://nzbking.com/?q=%s",
		dateQuery: func(date time.Time) string {
			return fmt.Sprintf("&from=%s&to=%s", date.AddDate(0, 0, -max(0, conf.Indexer.DateRange)).Format("2006-01-02"), date.AddDate(0, 0, max(1, conf.Indexer.DateRange)).Format("2006-01-02"))
		},
		downloadURL:    "https://nzbking.com/nzb:%s/",
		regexString:    `<div class='search-subject'>\s*?(.*?)\s*?<br>[\s\S]*?<a href="\/nzb:(.+?)\/"[\s\S]*?<div class='search-age'>\s*?(\d+)`,
		groupNoId:      2,
		groupNoSubject: 1,
		regexPoster:    `/poster/([^"'/]+)`,
		groupNoDate:    3,
		dateFormat:     "relativeDay",
		search:         nzbkingSearch,
		stringRegx: []RegexPattern{
			{
				pattern:     `((\.| |_)-(\.| |_)|\.|_)+`,
				replacement: " ",
			},
			{
				pattern:     `[~<>]+`,
				replacement: "",
			},
		},
	},
	"binsearch": SearchEngine{
		name:           "Binsearch",
		searchURL:      "https://binsearch.info/search?q=%s",
		maxRetention:   400,
		downloadURL:    "https://binsearch.info/nzb?%s=on",
		regexString:    `href="\/details\/([^"]+)">([^<]*)<[\s\S]*?>(\d+ (?:minute|hour|day|week|month|year)s?)<`,
		groupNoId:      1,
		groupNoSubject: 2,
		regexPoster:    `/search\?poster=([^"]+)`,
		groupNoDate:    3,
		dateFormat:     "relativeDayHour",
		search:         htmlSearch,
	},
	"easynews": SearchEngine{
		name: "Easynews Search",
		// https://members.easynews.com/2.0/search/solr-search/?fly=2&sbj=TEST&pby=1000&pno=1&d1=11.12.2025&d2=12.12.2025
		// the search URL does not contain a placeholder for the search string because it is added later depending on the search type (subject or keyword search)
		searchURL:   "https://members.easynews.com/2.0/search/solr-search/?fly=2&pby=1000&pno=1&sS=0&st=adv&safeO=0&sb=1",
		downloadURL: "https://members.easynews.com/2.0/api/dl-nzb",
		dateQuery: func(date time.Time) string {
			return fmt.Sprintf("&d1=%s&d2=%s", date.AddDate(0, 0, -max(0, conf.Indexer.DateRange)).Format("02.01.2006"), date.AddDate(0, 0, max(1, conf.Indexer.DateRange)).Format("02.01.2006"))
		},
		search: easynewsSearch,
		stringRegx: []RegexPattern{
			{
				pattern:     `~+`,
				replacement: "",
			},
		},
	},
	"directsearch": SearchEngine{
		name:   "NZB direct search",
		search: nzbdirectsearch,
	},
}

func htmlSearch(engine SearchEngine, name string) error {
	return engine.htmlSearch(name)
}

func jsonSearch(engine SearchEngine, name string) error {
	return engine.jsonSearch(name)
}

func (s *SearchEngine) cleanSearchString(searchString string) string {
	result := searchString
	for _, regexPattern := range s.stringRegx {
		r, err := regexp.Compile(regexPattern.pattern)
		if err != nil {
			continue
		}
		result = r.ReplaceAllString(result, regexPattern.replacement)
	}
	return result
}

func (s *SearchEngine) getSearchURL(searchString string) string {
	result := fmt.Sprintf(s.searchURL, url.QueryEscape(searchString))
	if conf.Indexer.UseDate && !args.Time.IsZero() && s.dateQuery != nil {
		result += s.dateQuery(args.Time)
	}
	return result
}

func (s *SearchEngine) checkRetention() error {
	if conf.Indexer.UseDate && s.maxRetention > 0 && !args.Time.IsZero() && args.Time.Before(time.Now().AddDate(0, 0, -s.maxRetention)) {
		return fmt.Errorf("search date is beyond the maximum retention period")
	}
	return nil
}

// default search function for html response
func (s *SearchEngine) htmlSearch(name string) error {
	var err error
	var body string
	if err = s.checkRetention(); err != nil {
		return err
	}
	searchString := s.cleanSearchString(args.Header)
	body, _, err = loadURL(s.getSearchURL(searchString))
	if err != nil {
		return fmt.Errorf("error calling search URL: %s", err.Error())
	}
	candidates, err := s.htmlSearchCandidates(body)
	if err != nil {
		return err
	}
	candidates = mergeCandidates(candidates)
	selectedCandidate, err := selectSearchCandidate(candidates, readAnswer, os.Stdout)
	if err != nil || selectedCandidate.id == nil {
		return err
	}
	nzb, err := s.loadNZB(selectedCandidate)
	if err != nil {
		return err
	}
	processResult(nzb, name)
	return nil
}

// search function for indexers implementing the standard Newznab API:
// GET {host}/api?t=search&q={query}&apikey={key} returns an RSS feed whose
// first <item><link> is the NZB download URL; failures return a bare
// <error code=".." description=".."/> element
func newznabSearch(engine SearchEngine, name string) error {
	searchString := engine.cleanSearchString(args.Header)
	body, _, err := loadURL(fmt.Sprintf(engine.searchURL, url.QueryEscape(searchString)))
	if err != nil {
		// the URL contains the apikey - redact it from error messages
		return fmt.Errorf("error calling search URL: %s", redactSecrets(err.Error(), engine.apikey))
	}

	// check for a newznab error response first
	var apiError struct {
		XMLName     xml.Name `xml:"error"`
		Code        string   `xml:"code,attr"`
		Description string   `xml:"description,attr"`
	}
	if err := xml.Unmarshal([]byte(body), &apiError); err == nil && apiError.XMLName.Local == "error" {
		return fmt.Errorf("API error %s: %s", apiError.Code, apiError.Description)
	}

	var rss struct {
		XMLName xml.Name `xml:"rss"`
		Items   []struct {
			Link string `xml:"link"`
		} `xml:"channel>item"`
	}
	if err := xml.Unmarshal([]byte(body), &rss); err != nil {
		Log.Debug("XML parse error: %s", err.Error())
		Log.Debug("Response body: %s", body)
		return fmt.Errorf("not a valid Newznab RSS response")
	}
	if len(rss.Items) == 0 || rss.Items[0].Link == "" {
		return fmt.Errorf("no results found")
	}
	body, _, err = loadURL(rss.Items[0].Link)
	if err != nil {
		// the URL may contain the apikey - redact it from error messages
		return fmt.Errorf("error calling download URL: %s", redactSecrets(err.Error(), engine.apikey))
	}
	nzb, err := nzbparser.ParseString(body)
	if err != nil {
		return fmt.Errorf("error parsing NZB file: %s", err.Error())
	}
	if nzb.Files.Len() == 0 {
		return fmt.Errorf("the returned NZB file is empty")
	}
	processResult(nzb, name)
	return nil
}

// default search function for json response
func (s *SearchEngine) jsonSearch(name string) error {
	var err error
	var body string
	var result interface{}
	if err = s.checkRetention(); err != nil {
		return err
	}
	searchString := s.cleanSearchString(args.Header)
	body, _, err = loadURL(s.getSearchURL(searchString))
	if err != nil {
		return fmt.Errorf("error calling search URL: %s", err.Error())
	}
	err = json.Unmarshal([]byte(body), &result)
	if err != nil {
		Log.Debug("JSON parse error: %s", err.Error())
		Log.Debug("Response body: %s", body)
		return fmt.Errorf("not a valid JSON response")
	}
	candidates := s.jsonSearchCandidates(result)
	candidates = mergeCandidates(candidates)
	selectedCandidate, err := selectSearchCandidate(candidates, readAnswer, os.Stdout)
	if err != nil || selectedCandidate.id == nil {
		return err
	}
	nzb, err := s.loadNZB(selectedCandidate)
	if err != nil {
		return err
	}
	processResult(nzb, name)
	return nil
}

func (s *SearchEngine) htmlSearchCandidates(body string) ([]searchCandidate, error) {
	expression, err := regexp.Compile(s.regexString)
	if err != nil {
		return nil, fmt.Errorf("error compiling regex: %w", err)
	}
	if s.groupNoId < 0 || s.groupNoId > expression.NumSubexp() || s.groupNoSubject < 0 || s.groupNoSubject > expression.NumSubexp() || s.groupNoDate < 0 || s.groupNoDate > expression.NumSubexp() {
		return nil, fmt.Errorf("invalid regex group number")
	}
	var poster *regexp.Regexp
	if s.regexPoster != "" {
		if poster, err = regexp.Compile(s.regexPoster); err != nil {
			return nil, fmt.Errorf("error compiling regex: %w", err)
		}
	}
	if s.groupNoSubject > 0 || s.groupNoDate > 0 {
		var candidates []searchCandidate
		now := time.Now()
		for _, match := range expression.FindAllStringSubmatch(body, -1) {
			candidate := searchCandidate{id: []string{stdhtml.UnescapeString(match[s.groupNoId])}}
			if len(candidate.id) == 0 || candidate.id[0] == "" {
				continue
			}
			if s.groupNoSubject > 0 {
				candidate.subject = strings.TrimSpace(stdhtml.UnescapeString(match[s.groupNoSubject]))
			}
			if candidate.subject == "" {
				candidate.subject = candidate.id[0]
			}
			if s.groupNoPoster > 0 {
				candidate.poster = strings.TrimSpace(stdhtml.UnescapeString(match[s.groupNoPoster]))
			}
			if poster != nil {
				if m := poster.FindStringSubmatch(match[0]); m != nil {
					candidate.poster = strings.TrimSpace(stdhtml.UnescapeString(m[1]))
				}
			}
			if s.groupNoDate > 0 {
				value := strings.TrimSpace(stdhtml.UnescapeString(match[s.groupNoDate]))
				switch s.dateFormat {
				case "relativeDay":
					if days, err := strconv.Atoi(value); err == nil && days >= 0 {
						candidate.date = now.AddDate(0, 0, -days)
					}
				case "relativeDayHour":
					fields := strings.Fields(value)
					if len(fields) == 2 {
						if amount, err := strconv.Atoi(fields[0]); err == nil && amount >= 0 {
							switch strings.TrimSuffix(fields[1], "s") {
							case "year":
								candidate.date = now.AddDate(-amount, 0, 0)
							case "month":
								candidate.date = now.AddDate(0, -amount, 0)
							case "week":
								candidate.date = now.AddDate(0, 0, -7*amount)
							case "day":
								candidate.date = now.AddDate(0, 0, -amount)
							case "minute":
								candidate.date = now.Add(-time.Duration(amount) * time.Minute)
							case "hour":
								if duration, err := time.ParseDuration(fields[0] + "h"); err == nil {
									candidate.date = now.Add(-duration)
								}
							}
						}
					}
				case "unix timestamp":
					if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
						candidate.date = time.Unix(seconds, 0)
					}
				case "":
					if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
						candidate.date = time.Unix(seconds, 0)
					} else if date, err := time.Parse(time.RFC3339, value); err == nil {
						candidate.date = date
					} else if date, err := time.Parse(time.DateOnly, value); err == nil {
						candidate.date = date
					}
				default:
					if date, err := time.Parse(s.dateFormat, value); err == nil {
						candidate.date = date
					}
				}
			}
			candidates = append(candidates, candidate)
		}
		return candidates, nil
	}
	tokenizer := html.NewTokenizer(strings.NewReader(body))
	var candidates []searchCandidate
	var candidate *searchCandidate
	var subject strings.Builder
	var resultSubject strings.Builder
	subjectDepth := 0
	collectSubject := false
	for {
		switch tokenizer.Next() {
		case html.ErrorToken:
			if err := tokenizer.Err(); err != io.EOF {
				return nil, err
			}
			return candidates, nil
		case html.StartTagToken:
			token := tokenizer.Token()
			if token.Data == "div" {
				if subjectDepth > 0 {
					subjectDepth++
				} else {
					for _, attribute := range token.Attr {
						if attribute.Key == "class" && strings.Contains(" "+attribute.Val+" ", " search-subject ") {
							subjectDepth = 1
							collectSubject = true
							resultSubject.Reset()
						}
					}
				}
			} else if token.Data == "br" && subjectDepth > 0 {
				collectSubject = false
			}
			if token.Data == "a" {
				match := expression.FindStringSubmatch(token.String())
				if match != nil {
					candidate = &searchCandidate{id: []string{match[s.groupNoId]}}
					if s.groupNoSubject > 0 && subjectDepth > 0 {
						candidate.subject = strings.Join(strings.Fields(resultSubject.String()), " ")
					}
					subject.Reset()
				}
			}
		case html.TextToken:
			text := tokenizer.Text()
			if collectSubject {
				resultSubject.Write(text)
			}
			if candidate != nil {
				subject.Write(text)
			}
		case html.EndTagToken:
			token := tokenizer.Token()
			if token.Data == "div" && subjectDepth > 0 {
				subjectDepth--
				if subjectDepth == 0 {
					collectSubject = false
				}
			}
			if token.Data == "a" && candidate != nil {
				if candidate.subject == "" {
					candidate.subject = strings.TrimSpace(subject.String())
				}
				if candidate.subject == "" {
					candidate.subject = candidate.id[0]
				}
				candidates = append(candidates, *candidate)
				candidate = nil
			}
		}
	}
}

func (s *SearchEngine) jsonSearchCandidates(result any) []searchCandidate {
	var candidates []searchCandidate
	fieldValue := func(node any, path string) any {
		if path == "" {
			return nil
		}
		for _, key := range strings.Split(path, ".") {
			switch value := node.(type) {
			case map[string]any:
				node = value[key]
			case []any:
				index, err := strconv.Atoi(key)
				if err != nil || index < 0 || index >= len(value) {
					return nil
				}
				node = value[index]
			default:
				return nil
			}
		}
		return node
	}
	var visit func(any, []string)
	visit = func(node any, keys []string) {
		if len(keys) == 0 {
			if items, ok := node.([]any); ok {
				for _, item := range items {
					visit(item, nil)
				}
				return
			}
			var id string
			switch value := fieldValue(node, s.jsonPathId).(type) {
			case string:
				id = value
			case float64:
				id = strconv.FormatInt(int64(value), 10)
			}
			if id == "" {
				return
			}
			subject, _ := fieldValue(node, s.jsonPathSubject).(string)
			if subject == "" {
				subject = id
			}
			poster, _ := fieldValue(node, s.jsonPathPoster).(string)
			var date time.Time
			switch value := fieldValue(node, s.jsonPathDate).(type) {
			case float64:
				date = time.Unix(int64(value), 0)
			case string:
				if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
					date = time.Unix(seconds, 0)
				} else if parsed, err := time.Parse(time.RFC3339, value); err == nil {
					date = parsed
				}
			}
			candidates = append(candidates, searchCandidate{id: []string{id}, subject: subject, poster: poster, date: date})
			return
		}
		switch value := node.(type) {
		case map[string]any:
			visit(value[keys[0]], keys[1:])
		case []any:
			if _, err := strconv.Atoi(keys[0]); err == nil {
				for _, item := range value {
					visit(item, keys[1:])
				}
			}
		}
	}
	if s.jsonPathResults != "" {
		visit(result, strings.Split(s.jsonPathResults, "."))
	}
	return candidates
}

// loadNZB loads the uploads of a result and joins them.
func (engine *SearchEngine) loadNZB(candidate searchCandidate) (*nzbparser.Nzb, error) {
	return loadAndMerge(candidate, func(id string) (*nzbparser.Nzb, error) {
		body, _, err := loadURL(fmt.Sprintf(engine.downloadURL, id))
		if err != nil {
			return nil, fmt.Errorf("error calling download URL: %s", err.Error())
		}
		return parseNZB(body)
	})
}

func parseNZB(body string) (*nzbparser.Nzb, error) {
	nzb, err := nzbparser.ParseString(body)
	if err != nil {
		return nil, fmt.Errorf("error parsing NZB file: %s", err.Error())
	}
	if nzb.Files.Len() == 0 {
		return nil, fmt.Errorf("the returned NZB file is empty")
	}
	return nzb, nil
}

func loadAndMerge(candidate searchCandidate, load func(id string) (*nzbparser.Nzb, error)) (*nzbparser.Nzb, error) {
	// Validate that the candidate has at least one ID associated with it
	if len(candidate.id) == 0 {
		return nil, fmt.Errorf("no result IDs found")
	}

	// one that cannot be loaded does not spoil the others
	var nzbs []*nzbparser.Nzb
	var failed error
	for _, id := range candidate.id {
		nzb, err := load(id)
		if err != nil {
			failed = err
			if len(candidate.id) > 1 {
				Log.Warn("One of the %d uploads of this post could not be loaded: %s", len(candidate.id), err.Error())
			}
			continue
		}
		nzbs = append(nzbs, nzb)
	}
	if len(nzbs) == 0 {
		return nil, failed
	}
	if len(nzbs) > 1 {
		Log.Info("Joining %d uploads of this post by the same poster (setting merge_same_poster_results)", len(nzbs))
	}
	return mergeNZBs(nzbs), nil
}

func selectSearchCandidate(candidates []searchCandidate, readInput func() string, output io.Writer) (searchCandidate, error) {
	if len(candidates) == 0 {
		return searchCandidate{}, fmt.Errorf("no results found")
	}
	if len(candidates) > 10 {
		candidates = candidates[:10]
	}
	if conf.Comfort.AskResult == 0 || args.NoWait || len(candidates) == 1 {
		return candidates[0], nil
	}
	fmt.Println()
	Log.Warn("Multiple search results found")
	fmt.Println()
	space := " "
	for index, candidate := range candidates {
		if index == 9 {
			space = ""
		}
		uploads := ""
		if len(candidate.id) > 1 {
			uploads = fmt.Sprintf("  (%d uploads, joined)", len(candidate.id))
		}
		fmt.Fprintf(output, green("   %d. %s [%s]  %s%s\n"), index+1, space, candidate.date.Format("2006-01-02"), dropControl(candidate.subject), uploads)
	}
	fmt.Println()
	for {
		fmt.Fprint(output, yellow(fmt.Sprintf("   Select a result number, or X to ignore all [%s = 1]: ", noAnswer(conf.Comfort.AskResult))))
		choice := readInput()
		if choice == "" {
			fmt.Fprintln(output)
			return candidates[0], nil
		}
		if strings.EqualFold(choice, "x") {
			return searchCandidate{}, nil
		}
		number, err := strconv.Atoi(choice)
		if err == nil && number > 0 && number <= len(candidates) {
			return candidates[number-1], nil
		}
		fmt.Fprintln(output, red("   Invalid selection"))
	}
}
