package main

import (
	"bytes"
	"encoding/json"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"mime"
	"mime/multipart"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"os"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Tensai75/nzbparser"
	"golang.org/x/net/html"
	"golang.org/x/net/html/charset"
)

const (
	nzbKingAuthCookie       = "__Host-nzbking"
	nzbKingAuthRequiredText = "a free account and sign-in are required"
	nzbKingMaxResponseSize  = 256 << 20
	nzbKingMaxSigninSize    = 1 << 20
	nzbKingHTTPTimeout      = 60 * time.Second
	nzbKingAuthBackoff      = time.Minute
	nzbKingMaxAuthBackoff   = 10 * time.Minute
)

var (
	errNZBKingServiceUnavailable = errors.New("sign-in service unavailable, try again later")
	errNZBKingInvalidCredentials = errors.New("sign-in failed, check username and password")
	errNZBKingMissingAuthCookie  = errors.New("sign-in failed, authentication cookie not set")

	nzbKingResultPatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)href=["']/details:([^"'/]+)/?["']`),
		regexp.MustCompile(`(?i)href=["']/nzb:([^"'/]+)/?["']`),
	}
	nzbKingResultIDPattern = regexp.MustCompile(`^[A-Za-z0-9._-]+$`)
)

type nzbKingSession struct {
	mu                sync.Mutex
	client            *http.Client
	backoffUntil      time.Time
	backoffReason     string
	stateLoaded       bool
	authCookieValue   string
	authCookieExpires time.Time
}

var sharedNZBKingSession nzbKingSession

type nzbKingRateLimitError struct {
	retryAfter time.Duration
}

func (e *nzbKingRateLimitError) Error() string {
	return "too many sign-in attempts, try again later"
}

func newNZBKingClient() (*http.Client, error) {
	jar, err := cookiejar.New(nil)
	if err != nil {
		return nil, err
	}
	return &http.Client{
		Jar:       jar,
		Timeout:   nzbKingHTTPTimeout,
		Transport: http.DefaultTransport.(*http.Transport).Clone(),
	}, nil
}

func resetNZBKingSession() {
	sharedNZBKingSession.mu.Lock()
	defer sharedNZBKingSession.mu.Unlock()
	if sharedNZBKingSession.client != nil {
		sharedNZBKingSession.client.CloseIdleConnections()
	}
	sharedNZBKingSession.client = nil
	sharedNZBKingSession.backoffUntil = time.Time{}
	sharedNZBKingSession.backoffReason = ""
	sharedNZBKingSession.stateLoaded = false
	sharedNZBKingSession.authCookieValue = ""
	sharedNZBKingSession.authCookieExpires = time.Time{}
}

func (s *nzbKingSession) invalidate(baseURL, username, password string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.client != nil {
		s.client.CloseIdleConnections()
	}
	s.client = nil
	s.backoffUntil = time.Time{}
	s.backoffReason = ""
	s.authCookieValue = ""
	s.authCookieExpires = time.Time{}
	s.saveStateLocked(baseURL, username, password)
}

func (s *nzbKingSession) clientLocked() (*http.Client, error) {
	if s.client != nil {
		return s.client, nil
	}
	client, err := newNZBKingClient()
	if err != nil {
		return nil, err
	}
	s.client = client
	return client, nil
}

func (s *nzbKingSession) getClient() (*http.Client, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.clientLocked()
}

func (s *nzbKingSession) ensureAuthenticated(baseURL, username, password string) error {
	s.mu.Lock()
	defer s.mu.Unlock()

	client, err := s.clientLocked()
	if err != nil {
		return fmt.Errorf("error creating HTTP client: %w", err)
	}
	s.loadStateLocked(baseURL, username, password)
	if time.Now().Before(s.backoffUntil) {
		if s.backoffReason != "" {
			return fmt.Errorf("NZBKing requests temporarily suspended after previous failure: %s", s.backoffReason)
		}
		return errors.New("NZBKing requests temporarily suspended after a previous failure")
	}
	if hasNZBKingAuthCookie(client, baseURL) {
		return nil
	}

	authCookie, err := signInNZBKing(client, baseURL, username, password)
	if err != nil {
		var rateLimit *nzbKingRateLimitError
		if errors.As(err, &rateLimit) {
			s.setBackoffLocked(baseURL, username, password, rateLimit.retryAfter, err.Error())
		} else if errors.Is(err, errNZBKingInvalidCredentials) || errors.Is(err, errNZBKingServiceUnavailable) || errors.Is(err, errNZBKingMissingAuthCookie) {
			s.setBackoffLocked(baseURL, username, password, 0, err.Error())
		}
		return err
	}
	s.backoffUntil = time.Time{}
	s.backoffReason = ""
	if authCookie != nil {
		s.authCookieValue = authCookie.Value
		s.authCookieExpires = nzbKingCookieExpiry(authCookie, time.Now())
	}
	s.saveStateLocked(baseURL, username, password)
	return nil
}

func nzbKingBackoffDuration(retryAfter time.Duration) time.Duration {
	if retryAfter <= 0 {
		return nzbKingAuthBackoff
	}
	return min(retryAfter, nzbKingMaxAuthBackoff)
}

func signInNZBKing(client *http.Client, baseURL, username, password string) (*http.Cookie, error) {
	signinPageURL := baseURL + "/signin.html"
	signinAPIURL := baseURL + "/signin/"

	body, resp, err := nzbKingRequest(client, http.MethodGet, signinPageURL, nil, "", nil, nzbKingMaxSigninSize)
	if err != nil {
		return nil, fmt.Errorf("error loading sign-in page: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &nzbKingRateLimitError{retryAfter: parseNZBKingRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return nil, errNZBKingServiceUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("failed to load sign-in page (HTTP %d)", resp.StatusCode)
	}

	csrfToken, err := extractNZBKingCSRFToken(string(body))
	if err != nil {
		return nil, err
	}
	formData, contentType, err := makeNZBKingSigninForm(csrfToken, username, password)
	if err != nil {
		return nil, fmt.Errorf("error creating sign-in form: %w", err)
	}
	headers := map[string]string{
		"Origin":           baseURL,
		"Referer":          signinPageURL,
		"X-Requested-With": "XMLHttpRequest",
	}
	body, resp, err = nzbKingRequest(client, http.MethodPost, signinAPIURL, formData, contentType, headers, nzbKingMaxSigninSize)
	if err != nil {
		return nil, fmt.Errorf("sign-in request failed: %w", err)
	}
	if resp.StatusCode == http.StatusTooManyRequests {
		return nil, &nzbKingRateLimitError{retryAfter: parseNZBKingRetryAfter(resp.Header.Get("Retry-After"))}
	}
	if resp.StatusCode == http.StatusServiceUnavailable {
		return nil, errNZBKingServiceUnavailable
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("sign-in request failed (HTTP %d)", resp.StatusCode)
	}

	var result struct {
		Status int `json:"status"`
	}
	if err := json.Unmarshal(body, &result); err != nil {
		return nil, errors.New("sign-in returned an invalid response")
	}
	switch result.Status {
	case 0, 1:
		// successful sign-in or already signed in
	case 3:
		return nil, errNZBKingServiceUnavailable
	default:
		return nil, errNZBKingInvalidCredentials
	}
	jarCookie := nzbKingJarAuthCookie(client, baseURL)
	if jarCookie == nil {
		return nil, errNZBKingMissingAuthCookie
	}
	authCookie := nzbKingResponseAuthCookie(resp)
	if authCookie == nil || authCookie.Value == "" || authCookie.Value != jarCookie.Value {
		authCookie = &http.Cookie{Name: nzbKingAuthCookie, Value: jarCookie.Value}
	}
	return authCookie, nil
}

func makeNZBKingSigninForm(csrfToken, username, password string) (*bytes.Buffer, string, error) {
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)
	fields := [][2]string{
		{"csrfmiddlewaretoken", csrfToken},
		{"currenturl", ""},
		{"user", username},
		{"current-password", password},
	}
	for _, field := range fields {
		if err := writer.WriteField(field[0], field[1]); err != nil {
			writer.Close()
			return nil, "", err
		}
	}
	contentType := writer.FormDataContentType()
	if err := writer.Close(); err != nil {
		return nil, "", err
	}
	return body, contentType, nil
}

func extractNZBKingCSRFToken(body string) (string, error) {
	document, err := html.Parse(strings.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("error parsing sign-in page: %w", err)
	}
	var token string
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if token != "" {
			return
		}
		if node.Type == html.ElementNode && node.Data == "input" {
			var name, value string
			for _, attr := range node.Attr {
				switch attr.Key {
				case "name":
					name = attr.Val
				case "value":
					value = attr.Val
				}
			}
			if name == "csrfmiddlewaretoken" && value != "" {
				token = value
				return
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	if token == "" {
		return "", errors.New("could not find CSRF token in the sign-in page")
	}
	return token, nil
}

func nzbKingJarAuthCookie(client *http.Client, baseURL string) *http.Cookie {
	if client == nil || client.Jar == nil {
		return nil
	}
	parsedURL, err := url.Parse(baseURL + "/")
	if err != nil {
		return nil
	}
	for _, cookie := range client.Jar.Cookies(parsedURL) {
		if cookie.Name == nzbKingAuthCookie && cookie.Value != "" {
			return cookie
		}
	}
	return nil
}

func hasNZBKingAuthCookie(client *http.Client, baseURL string) bool {
	return nzbKingJarAuthCookie(client, baseURL) != nil
}

func parseNZBKingRetryAfter(value string) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseInt(value, 10, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		const maxSeconds = int64(nzbKingMaxAuthBackoff / time.Second)
		if seconds > maxSeconds {
			return nzbKingMaxAuthBackoff
		}
		return time.Duration(seconds) * time.Second
	} else {
		var numErr *strconv.NumError
		if errors.As(err, &numErr) && errors.Is(numErr.Err, strconv.ErrRange) {
			if strings.HasPrefix(value, "-") {
				return 0
			}
			return nzbKingMaxAuthBackoff
		}
	}
	if retryTime, err := http.ParseTime(value); err == nil {
		return min(max(time.Until(retryTime), 0), nzbKingMaxAuthBackoff)
	}
	return 0
}

func nzbKingBaseURL(searchURL string) (string, error) {
	parsedURL, err := url.Parse(strings.Replace(searchURL, "%s", "", 1))
	if err != nil {
		return "", fmt.Errorf("invalid NZBKing search URL: %w", err)
	}
	if parsedURL.Scheme == "" || parsedURL.Host == "" {
		return "", errors.New("invalid NZBKing search URL")
	}
	return parsedURL.Scheme + "://" + parsedURL.Host, nil
}

func nzbKingRequest(client *http.Client, method, rawURL string, body io.Reader, contentType string, headers map[string]string, maxSize int64) ([]byte, *http.Response, error) {
	req, err := http.NewRequest(method, rawURL, body)
	if err != nil {
		return nil, nil, err
	}
	for key, value := range headers {
		req.Header.Set(key, value)
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}

	resp, err := client.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()

	responseBody, err := readNZBKingResponse(resp.Body, maxSize)
	if err != nil {
		return nil, resp, err
	}
	return responseBody, resp, nil
}

func readNZBKingResponse(body io.Reader, maxSize int64) ([]byte, error) {
	responseBody, err := io.ReadAll(io.LimitReader(body, maxSize+1))
	if err != nil {
		return nil, err
	}
	if int64(len(responseBody)) > maxSize {
		return nil, fmt.Errorf("response larger than %d bytes", maxSize)
	}
	return responseBody, nil
}

func isNZBKingSigninResponse(resp *http.Response) bool {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return false
	}
	path := resp.Request.URL.Path
	return path == "/signin.html" || path == "/signin/"
}

func isNZBKingSearchResponse(resp *http.Response) bool {
	if resp == nil || resp.Request == nil || resp.Request.URL == nil {
		return false
	}
	path := resp.Request.URL.Path
	return (path == "/" || path == "/search/") && resp.Request.URL.Query().Get("q") != ""
}

func looksLikeNZBKingNZB(body []byte) bool {
	probe := bytes.TrimSpace(body)
	probe = bytes.TrimPrefix(probe, []byte{0xEF, 0xBB, 0xBF})
	if len(probe) == 0 {
		return false
	}
	if len(probe) > 64<<10 {
		probe = probe[:64<<10]
	}
	decoder := xml.NewDecoder(bytes.NewReader(probe))
	decoder.CharsetReader = charset.NewReaderLabel
	for {
		token, err := decoder.Token()
		if err != nil {
			return false
		}
		if start, ok := token.(xml.StartElement); ok {
			return start.Name.Local == "nzb"
		}
	}
}

func isNZBKingHTMLResponse(resp *http.Response, body []byte) bool {
	contentType := ""
	if resp != nil {
		contentType = strings.TrimSpace(resp.Header.Get("Content-Type"))
	}
	sniff := func() string {
		return http.DetectContentType(bytes.TrimPrefix(body, []byte{0xEF, 0xBB, 0xBF}))
	}
	if contentType == "" {
		contentType = sniff()
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil && resp != nil && strings.TrimSpace(resp.Header.Get("Content-Type")) != "" {
		mediaType, _, err = mime.ParseMediaType(sniff())
	}
	return err == nil && (mediaType == "text/html" || mediaType == "application/xhtml+xml")
}

func appendNZBKingText(node *html.Node, text *strings.Builder) {
	if node.Type == html.TextNode {
		text.WriteString(node.Data)
	}
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		appendNZBKingText(child, text)
	}
}

func hasNZBKingAuthRequiredMarker(body []byte) bool {
	probe := body
	if len(probe) > 256<<10 {
		probe = probe[:256<<10]
	}
	if !bytes.Contains(bytes.ToLower(probe), []byte(nzbKingAuthRequiredText)) {
		return false
	}
	document, err := html.Parse(bytes.NewReader(probe))
	if err != nil {
		return false
	}
	var found bool
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if found {
			return
		}
		if node.Type == html.ElementNode {
			paywallMarker := false
			for _, attr := range node.Attr {
				if attr.Key != "class" {
					continue
				}
				for _, className := range strings.Fields(attr.Val) {
					if className == "paywall-muted" {
						paywallMarker = true
						break
					}
				}
			}
			if paywallMarker {
				var text strings.Builder
				appendNZBKingText(node, &text)
				if strings.Contains(strings.ToLower(text.String()), nzbKingAuthRequiredText) {
					found = true
					return
				}
			}
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(document)
	return found
}

func isNZBKingAuthRequired(resp *http.Response, body []byte) bool {
	if isNZBKingSigninResponse(resp) {
		return true
	}
	if looksLikeNZBKingNZB(body) || (!isNZBKingHTMLResponse(resp, body) && !isNZBKingSearchResponse(resp)) {
		return false
	}
	return hasNZBKingAuthRequiredMarker(body)
}

func getNZBKingAuthenticated(session *nzbKingSession, baseURL, rawURL, username, password string) ([]byte, error) {
	for range 2 {
		if err := session.ensureAuthenticated(baseURL, username, password); err != nil {
			return nil, err
		}
		client, err := session.getClient()
		if err != nil {
			return nil, fmt.Errorf("error creating HTTP client: %w", err)
		}
		body, resp, err := nzbKingRequest(client, http.MethodGet, rawURL, nil, "", nil, nzbKingMaxResponseSize)
		if err != nil {
			return nil, err
		}
		session.updateAuthCookieFromResponse(baseURL, username, password, resp)
		if resp.StatusCode == http.StatusTooManyRequests {
			reason := "NZBKing rate limited the request, try again later"
			session.setBackoff(baseURL, username, password, parseNZBKingRetryAfter(resp.Header.Get("Retry-After")), reason)
			return nil, errors.New(reason)
		}
		if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden || isNZBKingAuthRequired(resp, body) {
			session.invalidate(baseURL, username, password)
			continue
		}
		if resp.StatusCode != http.StatusOK {
			return nil, fmt.Errorf("NZBKing returned %s", resp.Status)
		}
		return body, nil
	}
	return nil, errors.New("NZBKing authentication expired or was not accepted")
}

func extractNZBKingResultID(body string) (string, error) {
	for _, pattern := range nzbKingResultPatterns {
		match := pattern.FindStringSubmatch(body)
		if match == nil {
			continue
		}
		id := match[1]
		if !nzbKingResultIDPattern.MatchString(id) {
			return "", errors.New("invalid characters in NZBKing result ID")
		}
		return id, nil
	}
	return "", errors.New("no results found")
}

// nzbkingSearch signs in with the configured free NZBKing account, reuses the
// authenticated session and downloads the first result.
func nzbkingSearch(engine SearchEngine, name string) error {
	username := strings.TrimSpace(conf.Nzbking.Username)
	password := conf.Nzbking.Password
	if username == "" || password == "" {
		return errors.New("NZBKing requires a free account, set username and password in [NZBKING]")
	}
	baseURL, err := nzbKingBaseURL(engine.searchURL)
	if err != nil {
		return err
	}

	searchString := engine.cleanSearchString(args.Header)
	searchURL := fmt.Sprintf(engine.searchURL, url.QueryEscape(searchString))
	body, err := getNZBKingAuthenticated(&sharedNZBKingSession, baseURL, searchURL, username, password)
	if err != nil {
		return fmt.Errorf("error calling search URL: %s", err.Error())
	}

	candidates, err := engine.htmlSearchCandidates(string(body))
	if err != nil || len(candidates) == 0 {
		// the result list looks different: take the first result
		resultID, err := extractNZBKingResultID(string(body))
		if err != nil {
			return err
		}
		candidates = []searchCandidate{{id: []string{resultID}}}
	}
	for _, c := range candidates {
		if !nzbKingResultIDPattern.MatchString(c.id[0]) {
			return errors.New("invalid characters in NZBKing result ID")
		}
	}
	selected, err := selectSearchCandidate(mergeCandidates(candidates), readAnswer, os.Stdout)
	if err != nil || len(selected.id) == 0 {
		return err
	}
	nzb, err := loadAndMerge(selected, func(id string) (*nzbparser.Nzb, error) {
		body, err := getNZBKingAuthenticated(&sharedNZBKingSession, baseURL, fmt.Sprintf(engine.downloadURL, url.PathEscape(id)), username, password)
		if err != nil {
			return nil, fmt.Errorf("error calling download URL: %s", err.Error())
		}
		return parseNZB(string(body))
	})
	if err != nil {
		return err
	}
	processResult(nzb, name)
	return nil
}
