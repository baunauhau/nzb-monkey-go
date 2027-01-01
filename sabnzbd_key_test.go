package main

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"gopkg.in/ini.v1"
)

const (
	testAPIKey = "0123456789abcdef0123456789abcdef"
	testNZBKey = "fedcba9876543210fedcba9876543210"
)

// oldSabConfig is the default configuration as versions with one key setting wrote it.
func oldSabConfig(t *testing.T, key string) string {
	t.Helper()
	text := defaultConfig()
	from := strings.Index(text, "# SABnzbd's two keys")
	to := strings.Index(text, `nzbkey = ""`) + len(`nzbkey = ""`)
	if from < 0 || to < from {
		t.Fatal("key settings not found in the default configuration")
	}
	return text[:from] + "# NZB Key. If GENERAL -> categorize is set to \"manual\", this must be the API key.\nnzbkey = \"" + key + `"` + text[to:]
}

func TestMigrateSabnzbdKey(t *testing.T) {
	for _, c := range []struct {
		name, key, inFile, auth string
		crlf, noNzbKey          bool
		api, nzb                string // afterwards
		changed                 bool
	}{
		{name: "API Key", key: testAPIKey, api: testAPIKey, nzb: testNZBKey, changed: true},
		{name: "API Key, CRLF", key: testAPIKey, crlf: true, api: testAPIKey, nzb: testNZBKey, changed: true},
		{name: "API Key, NZB Key not told", key: testAPIKey, noNzbKey: true, api: testAPIKey, changed: true},
		{name: "NZB Key", key: testNZBKey, nzb: testNZBKey},
		{name: "wrong key", key: "nonsense", nzb: "nonsense"},
		{name: "no answer", key: testAPIKey, auth: "down", nzb: testAPIKey},
	} {
		t.Run(c.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				q := r.URL.Query()
				switch {
				case c.auth == "down":
					http.Error(w, "down", http.StatusBadGateway)
				case q.Get("mode") == "auth":
					kind := map[string]string{testAPIKey: "apikey", testNZBKey: "nzbkey"}[q.Get("key")]
					if kind == "" {
						kind = "badkey"
					}
					fmt.Fprintf(w, `{"auth":%q}`, kind)
				case q.Get("mode") == "get_config" && !c.noNzbKey && q.Get("apikey") == testAPIKey:
					fmt.Fprintf(w, `{"config":{"misc":{"nzb_key":%q}}}`, testNZBKey)
				default:
					fmt.Fprint(w, `{"status":false,"error":"API Key Incorrect"}`)
				}
			}))
			defer srv.Close()
			oldConf, oldFile := conf, confFile
			defer func() { conf, confFile = oldConf, oldFile }()
			sabnzbdTestConf(t, srv)
			conf.Sabnzbd.Nzbkey = c.key
			conf.General.Targets = []string{"SABNZBD"}

			before := oldSabConfig(t, c.key)
			if c.crlf {
				before = strings.ReplaceAll(before, "\n", "\r\n")
			}
			dir := t.TempDir()
			confFile = filepath.Join(dir, "config.txt")
			if err := os.WriteFile(confFile, []byte(before), 0600); err != nil {
				t.Fatal(err)
			}
			out, _ := captureLogs(t, func() { migrateSabnzbdKey(); migrateSabnzbdKey() })
			if strings.Contains(out, testAPIKey) || strings.Contains(out, testNZBKey) {
				t.Errorf("a key is shown: %s", out)
			}
			if conf.Sabnzbd.Apikey != c.api || conf.Sabnzbd.Nzbkey != c.nzb {
				t.Errorf("in use: apikey %q nzbkey %q, want %q %q", conf.Sabnzbd.Apikey, conf.Sabnzbd.Nzbkey, c.api, c.nzb)
			}

			after, err := os.ReadFile(confFile)
			if err != nil {
				t.Fatal(err)
			}
			files, _ := os.ReadDir(dir)
			if !c.changed {
				if string(after) != before || len(files) != 1 {
					t.Errorf("file changed, or %d files", len(files))
				}
				return
			}
			// exactly the default configuration of this version, with the keys filled in
			want := strings.Replace(defaultConfig(), `apikey = ""`, `apikey = "`+c.api+`"`, 1)
			want = strings.Replace(want, `nzbkey = ""`, `nzbkey = "`+c.nzb+`"`, 1)
			if c.crlf {
				want = strings.ReplaceAll(want, "\n", "\r\n")
			}
			if string(after) != want {
				t.Errorf("new file differs from the default configuration:\n%s", after)
			}
			kept, err := os.ReadFile(confFile + ".old")
			if err != nil || string(kept) != before || len(files) != 2 {
				t.Errorf("old file not kept as it was: %v, %d files", err, len(files))
			}
			if runtime.GOOS != "windows" {
				for _, f := range files {
					if info, _ := f.Info(); info.Mode().Perm() != 0600 {
						t.Errorf("%s has mode %v", f.Name(), info.Mode())
					}
				}
			}
		})
	}
}

func TestWithSabnzbdKeys(t *testing.T) {
	// own comments, spacing and the same names in other sections stay
	text := "[NEWZNAB]\napikey = other\n[SABNZBD]\n# mine\n  nzbkey=x\nhost = \"h\"\r\n[EXTRA]\nnzbkey = keep"
	got, err := withSabnzbdKeys(text, "A1", "")
	if err != nil {
		t.Fatal(err)
	}
	f, err := ini.Load([]byte(got))
	if err != nil {
		t.Fatal(err)
	}
	if f.Section("SABNZBD").Key("apikey").String() != "A1" || f.Section("SABNZBD").Key("nzbkey").String() != "" ||
		!strings.HasPrefix(got, "[NEWZNAB]\napikey = other\n[SABNZBD]\n# mine\n") || !strings.HasSuffix(got, "nzbkey = \"\"\nhost = \"h\"\r\n[EXTRA]\nnzbkey = keep") {
		t.Errorf("got:\n%s", got)
	}
	// an empty apikey is filled, not added again
	got, err = withSabnzbdKeys("[SABNZBD]\napikey = \"\"\nnzbkey = \"A1\"\n", "A1", "N1")
	if want := "[SABNZBD]\napikey = \"A1\"\nnzbkey = \"N1\"\n"; err != nil || got != want {
		t.Errorf("got %q, %v", got, err)
	}
	for name, c := range map[string][3]string{
		"no nzbkey":     {"[SABNZBD]\nhost = h\n", "A1", ""},
		"set twice":     {"[SABNZBD]\nnzbkey = a\nnzbkey = b\n", "A1", ""},
		"not a key":     {"[SABNZBD]\nnzbkey = a\n", "A\"1", ""},
		"not a NZB key": {"[SABNZBD]\nnzbkey = a\n", "A1", "x\n[GENERAL]"},
	} {
		if out, err := withSabnzbdKeys(c[0], c[1], c[2]); err == nil {
			t.Errorf("%s: no error, %q", name, out)
		}
	}
}

func TestRewriteConfigKeepsOtherSettings(t *testing.T) {
	path := filepath.Join(t.TempDir(), "c.conf")
	const old = "[GENERAL]\na = 1\n[SABNZBD]\nnzbkey = k\n"
	if err := os.WriteFile(path, []byte(old), 0600); err != nil {
		t.Fatal(err)
	}
	if _, err := rewriteConfig(path, func(s string) (string, error) { return strings.Replace(s, "a = 1", "a = 2", 1), nil }); err == nil {
		t.Error("another setting was changed")
	}
	if data, _ := os.ReadFile(path); string(data) != old {
		t.Errorf("file is now %q", data)
	}
	// an earlier copy is never overwritten
	os.WriteFile(path+".old", []byte("earlier"), 0600)
	backup, err := rewriteConfig(path, func(s string) (string, error) { return strings.Replace(s, "= k", "= n", 1), nil })
	if err != nil || backup != path+".old2" {
		t.Errorf("backup %q, %v", backup, err)
	}
	if data, _ := os.ReadFile(path + ".old"); string(data) != "earlier" {
		t.Error("the earlier copy was overwritten")
	}
}
