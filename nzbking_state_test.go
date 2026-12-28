package main

import (
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func mustNZBKingCredentialFingerprint(t *testing.T, baseURL, username, password string) string {
	t.Helper()
	fingerprint, err := newNZBKingCredentialFingerprint(baseURL, username, password)
	if err != nil {
		t.Fatal(err)
	}
	return fingerprint
}

func TestNZBKingCredentialFingerprintUsesSaltedKDF(t *testing.T) {
	baseURL := "https://nzbking.test"
	first := mustNZBKingCredentialFingerprint(t, baseURL, nzbKingTestUser, nzbKingTestPassword)
	second := mustNZBKingCredentialFingerprint(t, baseURL, nzbKingTestUser, nzbKingTestPassword)
	if first == second {
		t.Fatal("credential fingerprints did not use a random salt")
	}
	for _, fingerprint := range []string{first, second} {
		if !nzbKingCredentialFingerprintMatches(fingerprint, baseURL, nzbKingTestUser, nzbKingTestPassword) {
			t.Fatal("credential fingerprint did not match the original credentials")
		}
		if strings.Contains(fingerprint, nzbKingTestPassword) {
			t.Fatal("credential fingerprint contains the raw password")
		}
	}
	for _, tc := range []struct {
		name        string
		fingerprint string
		baseURL     string
		username    string
		password    string
	}{
		{"malformed", "fingerprint", baseURL, nzbKingTestUser, nzbKingTestPassword},
		{"base URL", first, "https://other.test", nzbKingTestUser, nzbKingTestPassword},
		{"username", first, baseURL, "other-user", nzbKingTestPassword},
		{"password", first, baseURL, nzbKingTestUser, "other-password"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if nzbKingCredentialFingerprintMatches(tc.fingerprint, tc.baseURL, tc.username, tc.password) {
				t.Fatal("credential fingerprint unexpectedly matched")
			}
		})
	}
}

func TestNZBKingStateReusesSessionAcrossProcesses(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	searchURL := fake.server.URL + "/?q=test"

	for i := range 2 {
		session := &nzbKingSession{}
		if _, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
			t.Fatalf("request %d failed: %v", i+1, err)
		}
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1 reused persisted session", got)
	}
	if got := fake.searches.Load(); got != 2 {
		t.Fatalf("searches = %d, want 2", got)
	}

	statePath := conf.Nzbking.SessionPath
	info, err := os.Stat(statePath)
	if err != nil {
		t.Fatalf("state file was not written: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0600 {
		t.Errorf("state file mode = %o, want 0600", info.Mode().Perm())
	}
	data, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), nzbKingTestAuthValue) {
		t.Error("state file does not contain the auth cookie")
	}
	for _, secret := range []string{nzbKingTestUser, nzbKingTestPassword} {
		if strings.Contains(string(data), secret) {
			t.Errorf("state file contains raw credential %q", secret)
		}
	}
}

func TestNZBKingStateDefaultCachePathIsWritten(t *testing.T) {
	originalConfFile := confFile
	t.Cleanup(func() { confFile = originalConfFile })
	cacheBase := t.TempDir()
	switch runtime.GOOS {
	case "windows":
		t.Setenv("LocalAppData", cacheBase)
	case "darwin", "ios":
		t.Setenv("HOME", cacheBase)
	case "plan9":
		t.Setenv("home", cacheBase)
	default:
		t.Setenv("XDG_CACHE_HOME", cacheBase)
	}
	setupNZBKingTest(t)
	conf.Nzbking.SessionPath = ""
	confFile = filepath.Join(t.TempDir(), "config.txt")
	statePath := nzbKingSessionStatePath()
	cacheDir, err := os.UserCacheDir()
	if err != nil || statePath == "" || !strings.HasPrefix(statePath, cacheDir+string(os.PathSeparator)) {
		t.Fatalf("default state path %q is not inside user cache dir %q (err=%v)", statePath, cacheDir, err)
	}

	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, fake.server.URL+"/?q=test", nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	state, err := readNZBKingState(statePath)
	if err != nil {
		t.Fatalf("default state file was not written: %v", err)
	}
	if state.CookieValue != nzbKingTestAuthValue {
		t.Errorf("persisted cookie = %q, want %q", state.CookieValue, nzbKingTestAuthValue)
	}
}

func TestNZBKingStatePersistsBackoffAcrossProcesses(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{
		signinHTTPStatus: http.StatusTooManyRequests,
		signinRetryAfter: "60",
	})
	defer fake.close()
	searchURL := fake.server.URL + "/?q=test"

	for i := range 2 {
		session := &nzbKingSession{}
		_, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword)
		if err == nil {
			t.Fatalf("attempt %d succeeded, want rate-limit error", i+1)
		}
		if !strings.Contains(err.Error(), "too many sign-in attempts") {
			t.Errorf("attempt %d error = %q, want sign-in rate-limit message", i+1, err.Error())
		}
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1 because persisted backoff suppresses the retry", got)
	}
	state, err := readNZBKingState(conf.Nzbking.SessionPath)
	if err != nil {
		t.Fatalf("state file was not written: %v", err)
	}
	if state.BackoffUntilUnixNano <= time.Now().UnixNano() || !strings.Contains(state.BackoffReason, "too many sign-in attempts") {
		t.Errorf("unexpected persisted backoff: %+v", state)
	}
}

func TestNZBKingStatePersistsRequestBackoffAcrossProcesses(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{
		searchHTTPStatus: http.StatusTooManyRequests,
		searchRetryAfter: "60",
	})
	defer fake.close()
	searchURL := fake.server.URL + "/?q=test"

	for i := range 2 {
		session := &nzbKingSession{}
		_, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword)
		if err == nil {
			t.Fatalf("attempt %d succeeded, want rate-limit error", i+1)
		}
		if !strings.Contains(err.Error(), "rate limited") {
			t.Errorf("attempt %d error = %q, want request rate-limit message", i+1, err.Error())
		}
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1", got)
	}
	if got := fake.searches.Load(); got != 1 {
		t.Fatalf("searches = %d, want 1 because persisted backoff suppresses the retry", got)
	}
	state, err := readNZBKingState(conf.Nzbking.SessionPath)
	if err != nil {
		t.Fatalf("state file was not written: %v", err)
	}
	if state.CookieValue != nzbKingTestAuthValue || state.BackoffUntilUnixNano <= time.Now().UnixNano() {
		t.Errorf("unexpected persisted request state: %+v", state)
	}
}

func TestNZBKingStateBackoffIsClampedOnLoad(t *testing.T) {
	setupNZBKingTest(t)
	baseURL := "https://nzbking.test"
	state := nzbKingStateFile{
		BaseURL:               baseURL,
		CredentialFingerprint: mustNZBKingCredentialFingerprint(t, baseURL, nzbKingTestUser, nzbKingTestPassword),
		BackoffUntilUnixNano:  time.Now().Add(24 * time.Hour).UnixNano(),
		BackoffReason:         "rate limited",
	}
	if err := writeNZBKingState(conf.Nzbking.SessionPath, state); err != nil {
		t.Fatal(err)
	}
	session := &nzbKingSession{}
	if err := session.ensureAuthenticated(baseURL, nzbKingTestUser, nzbKingTestPassword); err == nil {
		t.Fatal("expected persisted backoff error")
	}
	remaining := time.Until(session.backoffUntil)
	if remaining > nzbKingMaxAuthBackoff || remaining <= 0 {
		t.Fatalf("loaded backoff = %v, want within (0, %v]", remaining, nzbKingMaxAuthBackoff)
	}
}

func TestNZBKingStateCredentialChangeInvalidatesSession(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{allowAnyCredentials: true})
	defer fake.close()
	searchURL := fake.server.URL + "/?q=test"

	first := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(first, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("first request failed: %v", err)
	}
	second := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(second, fake.server.URL, searchURL, nzbKingTestUser, "changed-password"); err != nil {
		t.Fatalf("second request failed: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 2 {
		t.Fatalf("sign-in posts = %d, want 2 after credential fingerprint changed", got)
	}
}

func TestNZBKingStateCorruptFileIsIgnored(t *testing.T) {
	setupNZBKingTest(t)
	statePath := conf.Nzbking.SessionPath
	if err := os.WriteFile(statePath, []byte("not-json"), 0600); err != nil {
		t.Fatal(err)
	}
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	searchURL := fake.server.URL + "/?q=test"
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed with corrupt state: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1", got)
	}
	if _, err := readNZBKingState(statePath); err != nil {
		t.Fatalf("state file was not repaired after successful sign-in: %v", err)
	}
}

func TestNZBKingStateRotatedCookieValidation(t *testing.T) {
	cases := []struct {
		name       string
		setCookie  string
		wantCookie string
		wantState  bool
	}{
		{"valid rotation", nzbKingAuthCookie + "=rotated-auth; Path=/", "rotated-auth", true},
		{"rejected rotation", nzbKingAuthCookie + "=rejected-auth; Path=/; Domain=example.com", nzbKingTestAuthValue, true},
		{"deletion", nzbKingAuthCookie + "=; Path=/; Max-Age=-1", "", false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			setupNZBKingTest(t)
			fake := newNZBKingFake(t, nzbKingFakeOptions{downloadSetCookie: tc.setCookie})
			defer fake.close()
			if err := nzbkingSearch(fake.engine(), "NZBKing"); err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			statePath := conf.Nzbking.SessionPath
			if !tc.wantState {
				if _, err := os.Stat(statePath); !os.IsNotExist(err) {
					t.Fatalf("state file still exists after auth cookie deletion")
				}
				return
			}
			state, err := readNZBKingState(statePath)
			if err != nil {
				t.Fatalf("state file missing: %v", err)
			}
			if state.CookieValue != tc.wantCookie {
				t.Errorf("persisted cookie = %q, want %q", state.CookieValue, tc.wantCookie)
			}
		})
	}
}

func TestNZBKingStateExpiredCookieIsNotReused(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	state := nzbKingStateFile{
		BaseURL:               fake.server.URL,
		CredentialFingerprint: mustNZBKingCredentialFingerprint(t, fake.server.URL, nzbKingTestUser, nzbKingTestPassword),
		CookieValue:           "expired-cookie",
		CookieExpiresUnix:     time.Now().Add(-time.Hour).Unix(),
	}
	if err := writeNZBKingState(conf.Nzbking.SessionPath, state); err != nil {
		t.Fatal(err)
	}
	searchURL := fake.server.URL + "/?q=test"
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1 for expired cookie", got)
	}
}

func TestNZBKingStatePersistsSigninCookieExpiry(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{
		signinAuthCookie: nzbKingAuthCookie + "=" + nzbKingTestAuthValue + "; Path=/; Max-Age=3600",
	})
	defer fake.close()
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, fake.server.URL+"/?q=test", nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	state, err := readNZBKingState(conf.Nzbking.SessionPath)
	if err != nil {
		t.Fatalf("state file was not written: %v", err)
	}
	expires := time.Unix(state.CookieExpiresUnix, 0)
	remaining := time.Until(expires)
	if remaining <= 55*time.Minute || remaining > time.Hour {
		t.Errorf("persisted cookie expires in %v, want about one hour", remaining)
	}
}

func TestNZBKingStateFarFutureCookieIsReused(t *testing.T) {
	setupNZBKingTest(t)
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	state := nzbKingStateFile{
		BaseURL:               fake.server.URL,
		CredentialFingerprint: mustNZBKingCredentialFingerprint(t, fake.server.URL, nzbKingTestUser, nzbKingTestPassword),
		CookieValue:           nzbKingTestAuthValue,
		CookieExpiresUnix:     time.Date(9999, 1, 1, 0, 0, 0, 0, time.UTC).Unix(),
	}
	if err := writeNZBKingState(conf.Nzbking.SessionPath, state); err != nil {
		t.Fatal(err)
	}
	searchURL := fake.server.URL + "/?q=test"
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 0 {
		t.Fatalf("sign-in posts = %d, want 0 for a valid far-future cookie", got)
	}
}

func TestNZBKingStateDisabledIgnoresAndDoesNotWrite(t *testing.T) {
	setupNZBKingTest(t)
	conf.Nzbking.PersistSession = false
	fake := newNZBKingFake(t, nzbKingFakeOptions{})
	defer fake.close()
	state := nzbKingStateFile{
		BaseURL:               fake.server.URL,
		CredentialFingerprint: mustNZBKingCredentialFingerprint(t, fake.server.URL, nzbKingTestUser, nzbKingTestPassword),
		CookieValue:           "stale-cookie",
	}
	statePath := conf.Nzbking.SessionPath
	if err := writeNZBKingState(statePath, state); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	searchURL := fake.server.URL + "/?q=test"
	session := &nzbKingSession{}
	if _, err := getNZBKingAuthenticated(session, fake.server.URL, searchURL, nzbKingTestUser, nzbKingTestPassword); err != nil {
		t.Fatalf("request failed: %v", err)
	}
	if got := fake.signinPosts.Load(); got != 1 {
		t.Fatalf("sign-in posts = %d, want 1 because persisted state is disabled", got)
	}
	after, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatal(err)
	}
	if string(after) != string(before) {
		t.Fatal("state file changed while persistence is disabled")
	}
}

func TestLoadConfigRemovesDisabledNZBKingState(t *testing.T) {
	originalConf, originalConfFile, originalArgs := conf, confFile, args
	t.Cleanup(func() {
		conf, confFile, args = originalConf, originalConfFile, originalArgs
		resetNZBKingSession()
	})
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.txt")
	statePath := filepath.Join(dir, "nzbking-state.json")
	state := nzbKingStateFile{
		BaseURL:     "https://nzbking.com",
		CookieValue: "old-cookie",
	}
	if err := writeNZBKingState(statePath, state); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
nzbking = 1

[NZBKING]
username = "user"
password = "pass"
persist_session = false
session_path = "%s"
`, statePath)
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args = struct{ Args }{}
	confFile = configPath
	loadConfig()
	if conf.Nzbking.PersistSession {
		t.Fatal("persist_session was not disabled")
	}
	if conf.Nzbking.SessionPath != statePath {
		t.Fatalf("session_path = %q, want %q", conf.Nzbking.SessionPath, statePath)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("disabled NZBKing state was not removed, stat error = %v", err)
	}
}

func TestLoadConfigDoesNotRemoveUnrecognizedNZBKingState(t *testing.T) {
	originalConf, originalConfFile, originalArgs := conf, confFile, args
	t.Cleanup(func() {
		conf, confFile, args = originalConf, originalConfFile, originalArgs
		resetNZBKingSession()
	})
	dir := t.TempDir()
	configPath := filepath.Join(dir, "config.txt")
	statePath := filepath.Join(dir, "not-nzbking-state.json")
	content := []byte(`{"some":"other-json"}`)
	if err := os.WriteFile(statePath, content, 0600); err != nil {
		t.Fatal(err)
	}
	config := fmt.Sprintf(`
[GENERAL]
target = "EXECUTE"

[SEARCHENGINES]
nzbking = 1

[NZBKING]
username = "user"
password = "pass"
persist_session = false
session_path = "%s"
`, statePath)
	if err := os.WriteFile(configPath, []byte(config), 0600); err != nil {
		t.Fatal(err)
	}
	args = struct{ Args }{}
	confFile = configPath
	loadConfig()
	got, err := os.ReadFile(statePath)
	if err != nil {
		t.Fatalf("unrecognized custom state file was removed: %v", err)
	}
	if string(got) != string(content) {
		t.Fatal("unrecognized custom state file was modified")
	}
}

func TestNZBKingSessionStatePath(t *testing.T) {
	originalConf, originalConfFile := conf, confFile
	t.Cleanup(func() { conf, confFile = originalConf, originalConfFile })

	conf = Configuration{Nzbking: NZBKing{PersistSession: true}}
	confFile = filepath.Join(t.TempDir(), "config-one")
	firstPath := nzbKingSessionStatePath()
	confFile = filepath.Join(t.TempDir(), "config-two")
	secondPath := nzbKingSessionStatePath()
	if firstPath == "" || secondPath == "" {
		t.Fatal("default NZBKing session path is unavailable")
	}
	if firstPath == secondPath {
		t.Fatalf("different configs share one session path: %q", firstPath)
	}
	if !strings.Contains(firstPath, filepath.Join("nzb-monkey-go", "nzbking")) {
		t.Errorf("default session path %q is not in the nzbking cache directory", firstPath)
	}

	configDir := t.TempDir()
	confFile = filepath.Join(configDir, "config.txt")
	conf.Nzbking.SessionPath = "state/nzbking.json"
	if got, want := nzbKingSessionStatePath(), filepath.Join(configDir, "state", "nzbking.json"); got != want {
		t.Errorf("relative session_path = %q, want %q", got, want)
	}
	conf.Nzbking.SessionPath = "~/nzbking-state.json"
	if got, want := nzbKingSessionStatePath(), filepath.Join(homePath, "nzbking-state.json"); got != want {
		t.Errorf("~/ session_path = %q, want %q", got, want)
	}
}

func TestNZBKingCookieExpiry(t *testing.T) {
	now := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	past := now.Add(-time.Hour)
	cases := []struct {
		name   string
		cookie *http.Cookie
		want   time.Time
	}{
		{"nil", nil, time.Time{}},
		{"session cookie", &http.Cookie{}, time.Time{}},
		{"expires", &http.Cookie{Expires: past}, past},
		{"max age takes precedence", &http.Cookie{Expires: past, MaxAge: 60}, now.Add(time.Minute)},
		{"negative max age expires", &http.Cookie{Expires: now.Add(time.Hour), MaxAge: -1}, now},
		{"huge max age is capped", &http.Cookie{MaxAge: int(^uint(0) >> 1)}, now.Add(10 * 365 * 24 * time.Hour)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := nzbKingCookieExpiry(tc.cookie, now); !got.Equal(tc.want) {
				t.Errorf("expiry = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNZBKingStateJSONShape(t *testing.T) {
	state := nzbKingStateFile{
		BaseURL:               "https://nzbking.com",
		CredentialFingerprint: "fingerprint",
		CookieValue:           "cookie",
		BackoffReason:         "reason",
	}
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "username") || strings.Contains(string(data), "password") {
		t.Fatalf("state JSON includes credential field names: %s", data)
	}
}
