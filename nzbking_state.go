package main

import (
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"golang.org/x/crypto/argon2"
)

const (
	nzbKingStateFormat          = "nzb-monkey-go-nzbking-session"
	nzbKingStateVersion         = 1
	nzbKingMaxStateSize         = 1 << 20
	nzbKingStateDirPerms        = 0700
	nzbKingStatePerm            = 0600
	nzbKingCredentialTime       = 2
	nzbKingCredentialMemory     = 19 * 1024
	nzbKingCredentialThreads    = 1
	nzbKingCredentialKeyLength  = 32
	nzbKingCredentialSaltLength = 32
)

type nzbKingStateFile struct {
	Format                string `json:"format"`
	Version               int    `json:"version"`
	BaseURL               string `json:"base_url"`
	CredentialFingerprint string `json:"credential_fingerprint"`
	CookieValue           string `json:"cookie_value,omitempty"`
	CookieExpiresUnix     int64  `json:"cookie_expires_unix,omitempty"`
	BackoffUntilUnixNano  int64  `json:"backoff_until_unix_nano,omitempty"`
	BackoffReason         string `json:"backoff_reason,omitempty"`
}

// nzbKingSessionStatePath resolves the state path. A custom path can be
// absolute, use ~/, or be relative to the configuration file directory. The
// default is keyed by config path so different configs never share a session.
func nzbKingSessionStatePath() string {
	path := strings.TrimSpace(conf.Nzbking.SessionPath)
	if path != "" {
		if path == "~" {
			path = homePath
		} else if strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) {
			path = filepath.Join(homePath, path[2:])
		}
		if !filepath.IsAbs(path) && confFile != "" {
			configPath := confFile
			if abs, err := filepath.Abs(configPath); err == nil {
				configPath = abs
			}
			path = filepath.Join(filepath.Dir(configPath), path)
		}
		return filepath.Clean(path)
	}

	cacheDir, err := os.UserCacheDir()
	if err != nil {
		return ""
	}
	configPath := confFile
	if configPath == "" {
		configPath = "default"
	} else if abs, err := filepath.Abs(configPath); err == nil {
		configPath = abs
	}
	sum := sha256.Sum256([]byte(configPath))
	return filepath.Join(cacheDir, "nzb-monkey-go", "nzbking", hex.EncodeToString(sum[:])+".json")
}

func newNZBKingCredentialFingerprint(baseURL, username, password string) (string, error) {
	salt := make([]byte, nzbKingCredentialSaltLength)
	if _, err := rand.Read(salt); err != nil {
		return "", err
	}
	credential := make([]byte, 0, len(baseURL)+len(username)+len(password)+2)
	credential = append(credential, baseURL...)
	credential = append(credential, 0)
	credential = append(credential, username...)
	credential = append(credential, 0)
	credential = append(credential, password...)
	key := argon2.IDKey(credential, salt, nzbKingCredentialTime, nzbKingCredentialMemory, nzbKingCredentialThreads, nzbKingCredentialKeyLength)
	return hex.EncodeToString(salt) + ":" + hex.EncodeToString(key), nil
}

func nzbKingCredentialFingerprintMatches(fingerprint, baseURL, username, password string) bool {
	saltHex, keyHex, found := strings.Cut(fingerprint, ":")
	if !found {
		return false
	}
	salt, err := hex.DecodeString(saltHex)
	if err != nil || len(salt) != nzbKingCredentialSaltLength {
		return false
	}
	storedKey, err := hex.DecodeString(keyHex)
	if err != nil || len(storedKey) != nzbKingCredentialKeyLength {
		return false
	}
	credential := make([]byte, 0, len(baseURL)+len(username)+len(password)+2)
	credential = append(credential, baseURL...)
	credential = append(credential, 0)
	credential = append(credential, username...)
	credential = append(credential, 0)
	credential = append(credential, password...)
	key := argon2.IDKey(credential, salt, nzbKingCredentialTime, nzbKingCredentialMemory, nzbKingCredentialThreads, nzbKingCredentialKeyLength)
	return subtle.ConstantTimeCompare(key, storedKey) == 1
}

func readNZBKingState(path string) (*nzbKingStateFile, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("NZBKing state path %q is not a regular file", path)
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	openedInfo, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !openedInfo.Mode().IsRegular() || !os.SameFile(info, openedInfo) {
		return nil, fmt.Errorf("NZBKing state path %q changed while opening", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, nzbKingMaxStateSize+1))
	if err != nil {
		return nil, err
	}
	if len(data) > nzbKingMaxStateSize {
		return nil, fmt.Errorf("NZBKing state file larger than %d bytes", nzbKingMaxStateSize)
	}
	var state nzbKingStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, err
	}
	if state.Format != nzbKingStateFormat || state.Version != nzbKingStateVersion {
		return nil, errors.New("unrecognized NZBKing state format")
	}
	return &state, nil
}

func writeNZBKingState(path string, state nzbKingStateFile) error {
	state.Format = nzbKingStateFormat
	state.Version = nzbKingStateVersion
	data, err := json.Marshal(state)
	if err != nil {
		return err
	}
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, nzbKingStateDirPerms); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, "."+filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			os.Remove(tmpPath)
		}
	}()
	if err := tmp.Chmod(nzbKingStatePerm); err != nil {
		tmp.Close()
		return err
	}
	if _, err := tmp.Write(data); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		if runtime.GOOS != "windows" {
			return err
		}
		// os.Rename does not replace an existing destination on Windows. The
		// state is a cache, so a non-atomic remove+rename fallback is fine.
		if removeErr := os.Remove(path); removeErr != nil && !errors.Is(removeErr, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(tmpPath, path); err != nil {
			return err
		}
	}
	cleanup = false
	return nil
}

func removeNZBKingState(path string) error {
	if _, err := readNZBKingState(path); err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		// Never remove an unrecognized file at a user-supplied state path.
		return nil
	}
	return os.Remove(path)
}

func cleanupNZBKingSessionState() {
	if conf.Nzbking.PersistSession {
		return
	}
	path := nzbKingSessionStatePath()
	if path == "" {
		return
	}
	if err := removeNZBKingState(path); err != nil {
		Log.Warn("Unable to remove NZBKing session state: %v", err)
	}
}

func nzbKingResponseAuthCookie(resp *http.Response) *http.Cookie {
	if resp == nil {
		return nil
	}
	var authCookie *http.Cookie
	for _, cookie := range resp.Cookies() {
		if cookie.Name == nzbKingAuthCookie {
			authCookie = cookie
		}
	}
	return authCookie
}

func nzbKingCookieExpiry(cookie *http.Cookie, now time.Time) time.Time {
	if cookie == nil {
		return time.Time{}
	}
	// Max-Age takes precedence over Expires. Cap it before converting to a
	// duration so a maliciously large value cannot overflow.
	if cookie.MaxAge < 0 {
		return now
	}
	if cookie.MaxAge > 0 {
		const maxCookieAge = 10 * 365 * 24 * time.Hour
		maxSeconds := int64(maxCookieAge / time.Second)
		if int64(cookie.MaxAge) > maxSeconds {
			return now.Add(maxCookieAge)
		}
		return now.Add(time.Duration(cookie.MaxAge) * time.Second)
	}
	if !cookie.Expires.IsZero() {
		return cookie.Expires
	}
	return time.Time{}
}

// loadStateLocked restores session and backoff state once per process. The
// caller must hold s.mu and must already have created s.client.
func (s *nzbKingSession) loadStateLocked(baseURL, username, password string) {
	if s.stateLoaded {
		return
	}
	s.stateLoaded = true
	if !conf.Nzbking.PersistSession {
		return
	}
	path := nzbKingSessionStatePath()
	if path == "" {
		Log.Debug("NZBKing session state path is unavailable")
		return
	}
	state, err := readNZBKingState(path)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			Log.Debug("Ignoring NZBKing session state: %v", err)
		}
		return
	}
	if state.BaseURL != baseURL || !nzbKingCredentialFingerprintMatches(state.CredentialFingerprint, baseURL, username, password) {
		return
	}

	now := time.Now()
	if state.BackoffUntilUnixNano > 0 {
		backoffUntil := time.Unix(0, state.BackoffUntilUnixNano)
		if maxBackoffUntil := now.Add(nzbKingMaxAuthBackoff); backoffUntil.After(maxBackoffUntil) {
			backoffUntil = maxBackoffUntil
		}
		if backoffUntil.After(now) {
			s.backoffUntil = backoffUntil
			s.backoffReason = state.BackoffReason
		}
	}
	if state.CookieValue == "" {
		return
	}
	cookieExpires := time.Time{}
	if state.CookieExpiresUnix != 0 {
		cookieExpires = time.Unix(state.CookieExpiresUnix, 0)
		if !cookieExpires.After(now) {
			return
		}
	}
	parsedURL, err := url.Parse(baseURL + "/")
	if err != nil || parsedURL.Scheme == "" || parsedURL.Host == "" {
		return
	}
	cookie := &http.Cookie{
		Name:    nzbKingAuthCookie,
		Value:   state.CookieValue,
		Path:    "/",
		Secure:  parsedURL.Scheme == "https",
		Expires: cookieExpires,
	}
	s.client.Jar.SetCookies(parsedURL, []*http.Cookie{cookie})
	s.authCookieValue = state.CookieValue
	s.authCookieExpires = cookieExpires
}

// saveStateLocked persists the current session snapshot. The caller must hold
// s.mu. State failures are deliberately non-fatal: the in-memory session still
// behaves exactly as before persistent state existed.
func (s *nzbKingSession) saveStateLocked(baseURL, username, password string) {
	if !conf.Nzbking.PersistSession {
		return
	}
	path := nzbKingSessionStatePath()
	if path == "" {
		Log.Debug("NZBKing session state path is unavailable")
		return
	}
	now := time.Now()
	if !s.authCookieExpires.IsZero() && !s.authCookieExpires.After(now) {
		s.authCookieValue = ""
		s.authCookieExpires = time.Time{}
	}
	if !s.backoffUntil.IsZero() && !s.backoffUntil.After(now) {
		s.backoffUntil = time.Time{}
		s.backoffReason = ""
	}
	if s.authCookieValue == "" && s.backoffUntil.IsZero() {
		if err := removeNZBKingState(path); err != nil {
			Log.Warn("Unable to remove NZBKing session state: %v", err)
		}
		return
	}
	fingerprint, err := newNZBKingCredentialFingerprint(baseURL, username, password)
	if err != nil {
		Log.Warn("Unable to fingerprint NZBKing credentials: %v", err)
		return
	}
	state := nzbKingStateFile{
		BaseURL:               baseURL,
		CredentialFingerprint: fingerprint,
		CookieValue:           s.authCookieValue,
		BackoffReason:         s.backoffReason,
	}
	if !s.authCookieExpires.IsZero() {
		state.CookieExpiresUnix = s.authCookieExpires.Unix()
	}
	if !s.backoffUntil.IsZero() {
		state.BackoffUntilUnixNano = s.backoffUntil.UnixNano()
	}
	if err := writeNZBKingState(path, state); err != nil {
		Log.Warn("Unable to save NZBKing session state: %v", err)
	}
}

func (s *nzbKingSession) setBackoffLocked(baseURL, username, password string, retryAfter time.Duration, reason string) {
	s.backoffUntil = time.Now().Add(nzbKingBackoffDuration(retryAfter))
	s.backoffReason = reason
	s.saveStateLocked(baseURL, username, password)
}

func (s *nzbKingSession) setBackoff(baseURL, username, password string, retryAfter time.Duration, reason string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setBackoffLocked(baseURL, username, password, retryAfter, reason)
}

// updateAuthCookieFromResponse stores rotated auth cookies sent by ordinary
// authenticated responses, not just the sign-in response.
func (s *nzbKingSession) updateAuthCookieFromResponse(baseURL, username, password string, resp *http.Response) {
	if !conf.Nzbking.PersistSession {
		return
	}
	cookie := nzbKingResponseAuthCookie(resp)
	if cookie == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	jarCookie := nzbKingJarAuthCookie(s.client, baseURL)
	if jarCookie == nil {
		s.authCookieValue = ""
		s.authCookieExpires = time.Time{}
		s.saveStateLocked(baseURL, username, password)
		return
	}
	if jarCookie.Value != cookie.Value {
		// The cookie jar rejected the replacement (for example because its
		// domain does not match), so the effective session did not change.
		return
	}
	s.authCookieValue = cookie.Value
	s.authCookieExpires = nzbKingCookieExpiry(cookie, time.Now())
	s.saveStateLocked(baseURL, username, password)
}
