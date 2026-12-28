package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const nzbKingTestNZB = `<?xml version="1.0" encoding="UTF-8"?>
<nzb xmlns="http://www.newzbin.com/DTD/nzb/nzb-1.1.dtd">
<file poster="tester" date="1234567890" subject="test [1/3] file (1/5)">
<groups><group>alt.binaries.test</group></groups>
<segments><segment bytes="100" number="1">seg1@news</segment></segments>
</file>
</nzb>`

const (
	nzbKingTestUser      = "nzbking-user"
	nzbKingTestPassword  = "nzbking-password"
	nzbKingTestCSRFToken = "test-csrf-token"
	nzbKingTestCSRFValue = "test-csrf-cookie"
	nzbKingTestAuthValue = "test-auth-cookie"
)

type nzbKingFakeOptions struct {
	signinPageHTTPStatus int
	signinPageRetryAfter string
	signinHTTPStatus     int
	signinRetryAfter     string
	signinJSONStatus     int
	signinAuthCookie     string
	omitCSRF             bool
	invalidSigninJSON    bool
	omitAuthCookie       bool
	wrongDomainCookie    bool
	allowAnyCredentials  bool
	searchBody           string
	searchHTTPStatus     int
	searchRetryAfter     string
	searchErrorBody      string
	downloadHTTPStatus   int
	downloadRetryAfter   string
	downloadBody         string
	downloadSetCookie    string
	paywallOnce          bool
	alwaysPaywall        bool
}

type nzbKingFake struct {
	server        *httptest.Server
	signinPages   atomic.Int32
	signinPosts   atomic.Int32
	searches      atomic.Int32
	downloads     atomic.Int32
	paywallOnce   atomic.Bool
	alwaysPaywall atomic.Bool
}

func newNZBKingFake(t *testing.T, options nzbKingFakeOptions) *nzbKingFake {
	t.Helper()
	if options.signinHTTPStatus == 0 {
		options.signinHTTPStatus = http.StatusOK
	}
	if options.searchBody == "" {
		options.searchBody = `<div class="search-result"><a href="/details:abc123/">Details</a></div>`
	}
	if options.downloadBody == "" {
		options.downloadBody = nzbKingTestNZB
	}
	fake := &nzbKingFake{}
	fake.paywallOnce.Store(options.paywallOnce)
	fake.alwaysPaywall.Store(options.alwaysPaywall)

	fake.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/signin.html":
			fake.signinPages.Add(1)
			w.Header().Add("Set-Cookie", "__Host-nzbking-csrf="+nzbKingTestCSRFValue+"; Path=/")
			if options.signinPageHTTPStatus != 0 && options.signinPageHTTPStatus != http.StatusOK {
				retryAfter := options.signinPageRetryAfter
				if retryAfter == "" {
					retryAfter = "1"
				}
				w.Header().Set("Retry-After", retryAfter)
				w.WriteHeader(options.signinPageHTTPStatus)
				return
			}
			if options.omitCSRF {
				fmt.Fprint(w, `<html><form method="post" action="/signin/"></form></html>`)
				return
			}
			fmt.Fprintf(w, `<html><form method="post" action="/signin/"><input type="hidden" name="csrfmiddlewaretoken" value="%s"></form></html>`, nzbKingTestCSRFToken)
		case "/signin/":
			fake.signinPosts.Add(1)
			if r.Method != http.MethodPost {
				t.Errorf("sign-in method = %s, want POST", r.Method)
			}
			if got := r.Header.Get("X-Requested-With"); got != "XMLHttpRequest" {
				t.Errorf("X-Requested-With = %q, want XMLHttpRequest", got)
			}
			if got, want := r.Header.Get("Referer"), "http://"+r.Host+"/signin.html"; got != want {
				t.Errorf("Referer = %q, want %q", got, want)
			}
			if got, want := r.Header.Get("Origin"), "http://"+r.Host; got != want {
				t.Errorf("Origin = %q, want %q", got, want)
			}
			if _, err := r.Cookie("__Host-nzbking-csrf"); err != nil {
				t.Errorf("sign-in request did not include the CSRF cookie")
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Errorf("sign-in form is not valid multipart data: %v", err)
				http.Error(w, "bad form", http.StatusBadRequest)
				return
			}
			if !options.allowAnyCredentials {
				for field, want := range map[string]string{
					"csrfmiddlewaretoken": nzbKingTestCSRFToken,
					"currenturl":          "",
					"user":                nzbKingTestUser,
					"current-password":    nzbKingTestPassword,
				} {
					if got := r.PostFormValue(field); got != want {
						t.Errorf("sign-in field %s = %q, want %q", field, got, want)
					}
				}
			}
			if options.signinHTTPStatus != http.StatusOK {
				retryAfter := options.signinRetryAfter
				if retryAfter == "" {
					retryAfter = "1"
				}
				w.Header().Set("Retry-After", retryAfter)
				w.WriteHeader(options.signinHTTPStatus)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if options.invalidSigninJSON {
				fmt.Fprint(w, `not-json`)
				return
			}
			status := options.signinJSONStatus
			if status == 0 || status == 1 {
				if !options.omitAuthCookie {
					cookie := options.signinAuthCookie
					if cookie == "" {
						cookie = nzbKingAuthCookie + "=" + nzbKingTestAuthValue + "; Path=/"
						if options.wrongDomainCookie {
							cookie += "; Domain=example.com"
						}
					}
					w.Header().Add("Set-Cookie", cookie)
				}
			}
			fmt.Fprintf(w, `{"status":%d}`, status)
		case "/":
			if r.URL.Query().Get("q") == "" {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			fake.searches.Add(1)
			_, authErr := r.Cookie(nzbKingAuthCookie)
			paywall := authErr != nil || fake.alwaysPaywall.Load() || fake.paywallOnce.CompareAndSwap(true, false)
			if paywall {
				fmt.Fprint(w, `<div class="search-result"><span class="button button-disabled">NZB</span><span class="paywall-muted">A free account and sign-in are required. <a href="/signin.html">Sign in</a></span></div>`)
				return
			}
			if options.searchHTTPStatus != 0 && options.searchHTTPStatus != http.StatusOK {
				retryAfter := options.searchRetryAfter
				if retryAfter == "" && options.searchHTTPStatus == http.StatusTooManyRequests {
					retryAfter = "60"
				}
				if retryAfter != "" {
					w.Header().Set("Retry-After", retryAfter)
				}
				if options.searchErrorBody != "" {
					w.Header().Set("Content-Type", "text/html")
				}
				w.WriteHeader(options.searchHTTPStatus)
				fmt.Fprint(w, options.searchErrorBody)
				return
			}
			fmt.Fprint(w, options.searchBody)
		case "/nzb:abc123/":
			fake.downloads.Add(1)
			if _, err := r.Cookie(nzbKingAuthCookie); err != nil {
				w.WriteHeader(http.StatusForbidden)
				return
			}
			if options.downloadHTTPStatus != 0 && options.downloadHTTPStatus != http.StatusOK {
				retryAfter := options.downloadRetryAfter
				if retryAfter == "" && options.downloadHTTPStatus == http.StatusTooManyRequests {
					retryAfter = "60"
				}
				if retryAfter != "" {
					w.Header().Set("Retry-After", retryAfter)
				}
				w.WriteHeader(options.downloadHTTPStatus)
				return
			}
			if options.downloadSetCookie != "" {
				w.Header().Add("Set-Cookie", options.downloadSetCookie)
			}
			w.Header().Set("Content-Type", "application/x-nzb")
			fmt.Fprint(w, options.downloadBody)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	return fake
}

func (fake *nzbKingFake) close() {
	fake.server.Close()
}

func (fake *nzbKingFake) engine() SearchEngine {
	engine := searchEngines["nzbking"]
	engine.searchURL = fake.server.URL + "/?q=%s"
	engine.downloadURL = fake.server.URL + "/nzb:%s/"
	return engine
}

func setupNZBKingTest(t *testing.T) {
	t.Helper()
	originalArgs, originalConf, originalResults := args, conf, results
	t.Cleanup(func() {
		args, conf, results = originalArgs, originalConf, originalResults
		resetNZBKingSession()
	})
	args = struct{ Args }{Args: Args{Header: "test", Title: "test"}}
	conf = Configuration{}
	conf.Nzbcheck = NZBcheck{BestNZB: true, MaxMissingFiles: 99, MaxMissingSegmentsPercent: 100}
	conf.General.Targets = nil
	conf.Nzbking = NZBKing{
		Username:       nzbKingTestUser,
		Password:       nzbKingTestPassword,
		PersistSession: true,
		SessionPath:    filepath.Join(t.TempDir(), "nzbking-state.json"),
	}
	results = nil
	resetNZBKingSession()
}

func TestNZBKingSearchRequiresCredentials(t *testing.T) {
	setupNZBKingTest(t)
	conf.Nzbking = NZBKing{}
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()

	err := nzbkingSearch(fake.engine(), "NZBKing")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "requires a free account") || !strings.Contains(err.Error(), "[NZBKING]") {
		t.Errorf("error = %q, want an actionable credential error", err.Error())
	}
	if fake.signinPages.Load() != 0 || fake.searches.Load() != 0 {
		t.Error("NZBKing was called despite missing credentials")
	}
}

func TestNZBKingSearchSignsInAndReusesSession(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	engine := fake.engine()

	for i := range 2 {
		if err := nzbkingSearch(engine, "NZBKing"); err != nil {
			t.Fatalf("search %d returned an error: %v", i+1, err)
		}
	}

	if got := fake.signinPosts.Load(); got != 1 {
		t.Errorf("sign-in posts = %d, want 1 reused session", got)
	}
	if got := fake.searches.Load(); got != 2 {
		t.Errorf("searches = %d, want 2", got)
	}
	if got := fake.downloads.Load(); got != 2 {
		t.Errorf("downloads = %d, want 2", got)
	}
	if len(results) != 2 {
		t.Fatalf("results = %d, want 2", len(results))
	}
}

func TestNZBKingSearchReauthenticatesRejectedSession(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{paywallOnce: true})
	defer fake.close()

	if err := nzbkingSearch(fake.engine(), "NZBKing"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 2 {
		t.Errorf("sign-in posts = %d, want 2 after the rejected session", got)
	}
	if got := fake.searches.Load(); got != 2 {
		t.Errorf("searches = %d, want initial attempt plus retry", got)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
}

func TestNZBKingSearchPersistentPaywallFails(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{alwaysPaywall: true})
	defer fake.close()

	err := nzbkingSearch(fake.engine(), "NZBKing")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "authentication expired or was not accepted") {
		t.Errorf("error = %q, want authentication failure", err.Error())
	}
	if got := fake.signinPosts.Load(); got != 2 {
		t.Errorf("sign-in posts = %d, want 2", got)
	}
}

func TestNZBKingSearchReportsInvalidCredentialsWithoutSecrets(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{signinJSONStatus: 2})
	defer fake.close()

	err := nzbkingSearch(fake.engine(), "NZBKing")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "check username and password") {
		t.Errorf("error = %q, want invalid-credentials message", err.Error())
	}
	for _, secret := range []string{nzbKingTestUser, nzbKingTestPassword, nzbKingTestCSRFToken, nzbKingTestCSRFValue, nzbKingTestAuthValue} {
		if strings.Contains(err.Error(), secret) {
			t.Errorf("secret %q leaked into error: %s", secret, err.Error())
		}
	}
	if got := fake.searches.Load(); got != 0 {
		t.Errorf("searches = %d, want 0 after failed sign-in", got)
	}

	// Invalid credentials are backed off as well so repeated service requests do
	// not hammer the sign-in endpoint.
	if err := nzbkingSearch(fake.engine(), "NZBKing"); err == nil {
		t.Fatal("second attempt succeeded, want invalid-credentials error")
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Errorf("sign-in posts = %d, want 1 because invalid credentials use backoff", got)
	}
}

func TestNZBKingSigninFailureResponses(t *testing.T) {
	cases := []struct {
		name    string
		options nzbKingFakeOptions
		want    string
	}{
		{"missing csrf token", nzbKingFakeOptions{omitCSRF: true}, "CSRF token"},
		{"invalid json", nzbKingFakeOptions{invalidSigninJSON: true}, "invalid response"},
		{"json service unavailable", nzbKingFakeOptions{signinJSONStatus: 3}, "service unavailable"},
		{"sign-in page service unavailable", nzbKingFakeOptions{signinPageHTTPStatus: http.StatusServiceUnavailable}, "service unavailable"},
		{"http service unavailable", nzbKingFakeOptions{signinHTTPStatus: http.StatusServiceUnavailable}, "service unavailable"},
		{"missing auth cookie", nzbKingFakeOptions{omitAuthCookie: true}, "authentication cookie not set"},
		{"rejected auth cookie", nzbKingFakeOptions{wrongDomainCookie: true}, "authentication cookie not set"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupNZBKingTest(t)
			fake := newNZBKingFake(t, tc.options)
			defer fake.close()

			err := nzbkingSearch(fake.engine(), "NZBKing")
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.want) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.want)
			}
		})
	}
}

func TestNZBKingSigninRateLimitBackoff(t *testing.T) {
	cases := []struct {
		name         string
		options      nzbKingFakeOptions
		wantPageHits int32
		wantPosts    int32
	}{
		{"sign-in page", nzbKingFakeOptions{signinPageHTTPStatus: http.StatusTooManyRequests}, 1, 0},
		{"sign-in post", nzbKingFakeOptions{signinHTTPStatus: http.StatusTooManyRequests}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupNZBKingTest(t)
			fake := newNZBKingFake(t, tc.options)
			defer fake.close()
			engine := fake.engine()

			for i := range 2 {
				err := nzbkingSearch(engine, "NZBKing")
				if err == nil {
					t.Fatalf("attempt %d succeeded, want rate-limit error", i+1)
				}
				if !strings.Contains(err.Error(), "too many sign-in attempts") {
					t.Errorf("attempt %d error = %q, want rate-limit message", i+1, err.Error())
				}
			}
			if got := fake.signinPages.Load(); got != tc.wantPageHits {
				t.Errorf("sign-in page hits = %d, want %d because the second attempt uses backoff", got, tc.wantPageHits)
			}
			if got := fake.signinPosts.Load(); got != tc.wantPosts {
				t.Errorf("sign-in posts = %d, want %d because the second attempt uses backoff", got, tc.wantPosts)
			}
		})
	}
}

func TestNZBKingRequestRateLimitBackoff(t *testing.T) {
	cases := []struct {
		name          string
		options       nzbKingFakeOptions
		wantSearches  int32
		wantDownloads int32
	}{
		{"search", nzbKingFakeOptions{searchHTTPStatus: http.StatusTooManyRequests}, 1, 0},
		{"search html with auth marker", nzbKingFakeOptions{
			searchHTTPStatus: http.StatusTooManyRequests,
			searchErrorBody:  `<html><body><span class="paywall-muted">A free account and sign-in are required.</span></body></html>`,
		}, 1, 0},
		{"download", nzbKingFakeOptions{downloadHTTPStatus: http.StatusTooManyRequests}, 1, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupNZBKingTest(t)
			fake := newNZBKingFake(t, tc.options)
			defer fake.close()
			engine := fake.engine()

			for i := range 2 {
				err := nzbkingSearch(engine, "NZBKing")
				if err == nil {
					t.Fatalf("attempt %d succeeded, want rate-limit error", i+1)
				}
				if !strings.Contains(err.Error(), "rate limited") {
					t.Errorf("attempt %d error = %q, want rate-limit message", i+1, err.Error())
				}
			}
			if got := fake.signinPosts.Load(); got != 1 {
				t.Errorf("sign-in posts = %d, want 1", got)
			}
			if got := fake.searches.Load(); got != tc.wantSearches {
				t.Errorf("searches = %d, want %d", got, tc.wantSearches)
			}
			if got := fake.downloads.Load(); got != tc.wantDownloads {
				t.Errorf("downloads = %d, want %d", got, tc.wantDownloads)
			}
		})
	}
}

func TestParseNZBKingRetryAfter(t *testing.T) {
	cases := []struct {
		name  string
		value string
		want  time.Duration
	}{
		{"empty", "", 0},
		{"whitespace", "   ", 0},
		{"zero", "0", 0},
		{"negative", "-5", 0},
		{"seconds", "15", 15 * time.Second},
		{"above cap", "1200", nzbKingMaxAuthBackoff},
		{"duration overflow", "9223372036854775807", nzbKingMaxAuthBackoff},
		{"integer overflow", strings.Repeat("9", 100), nzbKingMaxAuthBackoff},
		{"negative overflow", "-" + strings.Repeat("9", 100), 0},
		{"malformed", "not-a-date", 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := parseNZBKingRetryAfter(tc.value); got != tc.want {
				t.Errorf("parseNZBKingRetryAfter(%q) = %v, want %v", tc.value, got, tc.want)
			}
		})
	}

	future := time.Now().Add(20 * time.Minute).UTC().Format(http.TimeFormat)
	if got := parseNZBKingRetryAfter(future); got != nzbKingMaxAuthBackoff {
		t.Errorf("future HTTP date parsed to %v, want cap %v", got, nzbKingMaxAuthBackoff)
	}
	past := time.Now().Add(-time.Minute).UTC().Format(http.TimeFormat)
	if got := parseNZBKingRetryAfter(past); got != 0 {
		t.Errorf("past HTTP date parsed to %v, want 0", got)
	}
}

func TestNZBKingNZBMarkerDoesNotTriggerReauth(t *testing.T) {
	setupNZBKingTest(t)
	markerNZB := strings.Replace(nzbKingTestNZB,
		`subject="test [1/3] file (1/5)"`,
		`subject="a free account and sign-in are required [1/3] file (1/5)"`,
		1)
	fake := newNZBKingFake(t, nzbKingFakeOptions{downloadBody: markerNZB})
	defer fake.close()

	if err := nzbkingSearch(fake.engine(), "NZBKing"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Errorf("sign-in posts = %d, want 1 without marker-triggered reauth", got)
	}
	if got := fake.downloads.Load(); got != 1 {
		t.Errorf("downloads = %d, want 1", got)
	}
	if len(results) != 1 {
		t.Fatalf("results = %d, want 1", len(results))
	}
}

func TestIsNZBKingAuthRequiredResponseTypes(t *testing.T) {
	markerBody := []byte(`<html><body><span class="paywall-muted">A free account and sign-in are required. <a href="/signin.html">Sign in</a></span></body></html>`)
	subjectMarkerBody := []byte(`<html><body><div class="search-subject">A free account and sign-in are required. [1/3]</div><a href="/details:abc123/">Details</a></body></html>`)
	xmlMarkerBody := []byte(strings.Replace(nzbKingTestNZB,
		`subject="test [1/3] file (1/5)"`,
		`subject="a free account and sign-in are required [1/3] file (1/5)"`,
		1))
	commentXMLMarkerBody := []byte("<!-- comment -->\n" + strings.TrimPrefix(string(xmlMarkerBody), "<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n"))
	isoXMLMarkerBody := []byte(strings.Replace(string(xmlMarkerBody), `encoding="UTF-8"`, `encoding="ISO-8859-1"`, 1))
	cases := []struct {
		name        string
		rawURL      string
		contentType string
		body        []byte
		want        bool
	}{
		{"sign-in page", "https://nzbking.com/signin.html", "text/html", nil, true},
		{"html search marker", "https://nzbking.com/?q=test", "text/html; charset=utf-8", markerBody, true},
		{"search without content type", "https://nzbking.com/?q=test", "", markerBody, true},
		{"slash-search without content type", "https://nzbking.com/search/?q=test", "", markerBody, true},
		{"download NZB marker", "https://nzbking.com/nzb:abc123/", "application/x-nzb", xmlMarkerBody, false},
		{"mislabeled NZB marker", "https://nzbking.com/nzb:abc123/", "text/html", xmlMarkerBody, false},
		{"comment-leading NZB marker", "https://nzbking.com/nzb:abc123/", "text/html", commentXMLMarkerBody, false},
		{"iso-encoded NZB marker", "https://nzbking.com/nzb:abc123/", "text/html", isoXMLMarkerBody, false},
		{"binary marker", "https://nzbking.com/nzb:abc123/", "application/octet-stream", append([]byte{0, 1, 2}, markerBody...), false},
		{"download html marker", "https://nzbking.com/nzb:abc123/", "text/html", markerBody, true},
		{"download BOM html marker", "https://nzbking.com/nzb:abc123/", "", append([]byte{0xEF, 0xBB, 0xBF}, markerBody...), true},
		{"download malformed content type html marker", "https://nzbking.com/nzb:abc123/", "not a media type", markerBody, true},
		{"search subject marker outside paywall", "https://nzbking.com/?q=test", "text/html", subjectMarkerBody, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequest(http.MethodGet, tc.rawURL, nil)
			resp := &http.Response{Request: req, Header: make(http.Header)}
			if tc.contentType != "" {
				resp.Header.Set("Content-Type", tc.contentType)
			}
			if got := isNZBKingAuthRequired(resp, tc.body); got != tc.want {
				t.Errorf("isNZBKingAuthRequired() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNZBKingNoResults(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{searchBody: `<html><div class="search-results"></div></html>`})
	defer fake.close()

	err := nzbkingSearch(fake.engine(), "NZBKing")
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "no results found") {
		t.Errorf("error = %q, want no results found", err.Error())
	}
}

func TestExtractNZBKingResultID(t *testing.T) {
	cases := []struct {
		name    string
		body    string
		wantID  string
		wantErr string
	}{
		{"details link", `<a href="/details:abc-123._DEF/">Details</a>`, "abc-123._DEF", ""},
		{"single quotes", `<a href='/details:abc123/'>Details</a>`, "abc123", ""},
		{"uppercase href", `<a HREF="/details:abc123/">Details</a>`, "abc123", ""},
		{"legacy nzb link", `<a href="/nzb:legacy123/">NZB</a>`, "legacy123", ""},
		{"invalid characters", `<a href="/details:abc%2Fdef/">Details</a>`, "", "invalid characters"},
		{"no link", `<html>no results</html>`, "", "no results found"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			id, err := extractNZBKingResultID(tc.body)
			if tc.wantErr == "" {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if id != tc.wantID {
					t.Errorf("id = %q, want %q", id, tc.wantID)
				}
				return
			}
			if err == nil {
				t.Fatal("expected error, got nil")
			}
			if !strings.Contains(err.Error(), tc.wantErr) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantErr)
			}
		})
	}
}

func TestLoadConfigNZBKingCredentials(t *testing.T) {
	originalConf, originalConfFile, originalArgs := conf, confFile, args
	t.Cleanup(func() {
		conf, confFile, args = originalConf, originalConfFile, originalArgs
		resetNZBKingSession()
	})
	args = struct{ Args }{}
	configPath := filepath.Join(t.TempDir(), "config.txt")
	config := `
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
nzbking = 1

[NZBKING]
username = "user"
password = "pass"
session_path = "state.json"
`
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	confFile = configPath
	loadConfig()

	if conf.Nzbking.Username != "user" || conf.Nzbking.Password != "pass" {
		t.Errorf("Nzbking = %+v, want configured credentials", conf.Nzbking)
	}
	if !conf.Nzbking.PersistSession || conf.Nzbking.SessionPath != "state.json" {
		t.Errorf("unexpected NZBKing session settings: %+v", conf.Nzbking)
	}
}

func TestDefaultConfigIncludesNZBKing(t *testing.T) {
	config := defaultConfig()
	if got := strings.Count(config, "[NZBKING]"); got != 1 {
		t.Errorf("default config contains %d [NZBKING] sections, want 1", got)
	}
	for _, want := range []string{"free account", "persist_session = true", `session_path = ""`} {
		if !strings.Contains(config, want) {
			t.Errorf("default config does not contain %q", want)
		}
	}
}
