package main

import (
	"encoding/base64"
	"fmt"
	"net/url"
	"strings"
	"testing"
)

func TestMaskLogTitle(t *testing.T) {
	saved := args
	defer func() { args = saved }()

	// a title of its own: hidden everywhere, like the password; header and groups stay
	args.Header, args.Title, args.Password = "Some Post Header", "Own Name: Part 1", "LinkPass77"
	for _, line := range []string{
		"NZBLNK:   nzblnk:?t=Own%20Name%3A%20Part%201&h=Some%20Post%20Header&p=LinkPass77&g=a.b.test",
		"Title:    Own Name: Part 1",
		"Password: LinkPass77",
		"saved: /tmp/nzb/Own Name Part 1{{LinkPass77}}.nzb",
		"http://127.0.0.1:8080/api?mode=addfile&nzbname=Own+Name%3A+Part+1.nzb",
	} {
		got := maskLog(line)
		for _, secret := range []string{"Own", "Part%201", "Part+1", "LinkPass77"} {
			if strings.Contains(got, secret) {
				t.Errorf("%q in %q", secret, got)
			}
		}
	}
	if got := maskLog("Header:   Some Post Header"); got != "Header:   Some Post Header" {
		t.Errorf("header masked: %q", got)
	}

	// a title within the header names nothing new and stays (the header is what a report needs)
	args.Header, args.Title, args.Password = "Some Post Header", "Some Post", ""
	if got := maskLog("Title:    Some Post"); got != "Title:    Some Post" {
		t.Errorf("title within the header masked: %q", got)
	}
}

// TestMaskLogCredentials: every credential of the configuration (user names,
// passwords, the SABnzbd API key, Basic auth), the Synology session id and credentials in
// URLs are masked in the log. Host names and ordinary text stay.
func TestMaskLogCredentials(t *testing.T) {
	oldArgs, oldConf := args, conf
	defer func() { args, conf = oldArgs, oldConf }()
	args.Header, args.Title, args.Password = "Some Post Header", "Some Post", ""
	conf.Sabnzbd.Nzbkey = "0123abcdkey"
	conf.Sabnzbd.BasicauthUsername, conf.Sabnzbd.BasicauthPassword = "sabuser", "sab pass&1"
	conf.Nzbget.BasicauthUsername, conf.Nzbget.BasicauthPassword = "getuser", "getpass"
	conf.Synologyds.Username, conf.Synologyds.Password = "dsuser", "dspass"
	conf.Easynews.Username, conf.Easynews.Password = "enuser", "enpass"
	conf.Directsearch.Username, conf.Directsearch.Password = "usenetuser", "usenetpass"

	in := strings.Join([]string{
		"POST http://sab.local:8080/api?apikey=0123abcdkey&mode=addfile&nzbname=x",
		`Post "https://sab.local/api?mode=addurl&apikey=0123abcdkey": dial tcp: refused`,
		"Authorization: Basic " + base64.StdEncoding.EncodeToString([]byte("sabuser:sab pass&1")),
		"Basic " + base64.StdEncoding.EncodeToString([]byte("enuser:enpass")),
		"basic auth sabuser / " + url.QueryEscape("sab pass&1"),
		"GET http://ds.local:5000/webapi/auth.cgi?account=dsuser&passwd=dspass&format=sid",
		"GET http://ds.local:5000/webapi/task.cgi?_sid=SessionIdNotInConfig42&method=create",
		"http://getuser:getpass@nzbget.local:6789/jsonrpc",
		"http://someone:secret99@other.host/x",
		"login usenetuser with usenetpass at news.example.com",
	}, "\n")
	out := maskLog(in)
	for _, secret := range []string{"0123abcdkey", "sabuser", "sab pass&1", "sab+pass%261", "getuser", "getpass",
		"dsuser", "dspass", "SessionIdNotInConfig42", "enuser", "enpass", "usenetuser", "usenetpass", "someone", "secret99",
		base64.StdEncoding.EncodeToString([]byte("sabuser:sab pass&1")), base64.StdEncoding.EncodeToString([]byte("enuser:enpass"))} {
		if strings.Contains(out, secret) {
			t.Errorf("%q not masked:\n%s", secret, out)
		}
	}
	for _, keep := range []string{"sab.local:8080", "mode=addfile", "nzbname=x", "dial tcp: refused", "ds.local:5000",
		"method=create", "nzbget.local:6789/jsonrpc", "other.host/x", "news.example.com", "Authorization: Basic"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q lost:\n%s", keep, out)
		}
	}
}

// TestMaskLogQuoted: a secret written with %q (quotes and backslashes escaped) is
// masked too.
func TestMaskLogQuoted(t *testing.T) {
	oldArgs, oldConf := args, conf
	defer func() { args, conf = oldArgs, oldConf }()
	args.Header, args.Title, args.Password = "Some Post Header", `Mein "Titel" – Teil 1`, `pa"ss\wörd`
	conf.Directsearch.Password = `srv"pa\ss`
	out := maskLog(fmt.Sprintf("link %q name %q login %q", args.Password, args.Title, conf.Directsearch.Password))
	for _, secret := range []string{"pa", "Titel", "Teil", "srv"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q not masked: %s", secret, out)
		}
	}
}

// TestNoTerminalControl: messages keep the program's own colours, line breaks and tabs,
// and lose every other control character.
func TestNoTerminalControl(t *testing.T) {
	for in, want := range map[string]string{
		"plain text, äöü":                      "plain text, äöü",
		"line\nnext\ttab":                      "line\nnext\ttab",
		"\x1b[34mblue\x1b[0m":                  "\x1b[34mblue\x1b[0m",
		"a\x1b[2Jb":                            "a[2Jb",
		"title\x1b]0;fake\x07":                 "title]0;fake",
		"x\rFAKE":                              "xFAKE",
		"del\x7f c1\u009b6n bidi\u202egnp.exe": "del c16n bidignp.exe",
		"lone c1 byte \x9b2J and \xff kept":    "lone c1 byte 2J and \xff kept",
		"\x1b[1;31mred\x1b[0m\x1b[?25l hidden": "\x1b[1;31mred\x1b[0m[?25l hidden",
	} {
		if got := printable(in); got != want {
			t.Errorf("printable(%q) = %q, want %q", in, got, want)
		}
	}
}

// The terminal hides passwords, keys and tokens, keeps title, user name and its colours,
// and shows everything on demand.
func TestMaskConsole(t *testing.T) {
	oldArgs, oldConf, oldEngines := args, conf, newznabEngines
	defer func() { args, conf, newznabEngines = oldArgs, oldConf, oldEngines }()
	args.Header, args.Title, args.Password = "Some Post Header", "Own Name", "LinkPass77"
	conf.General.ShowSecrets = false
	conf.Directsearch.Username, conf.Directsearch.Password = "usenetuser", "usenetpass"
	conf.Directsearch.Servers = []UsenetServer{{Username: "backupuser", Password: "backuppass"}}
	conf.Directsearch.CacheS3SecretKey, conf.Serve.Token = "s3secretkey", "servetoken"
	newznabEngines = SearchEngines{"x": {apikey: "newznabkey"}}
	in := "NZBLNK: \x1b[36mnzblnk:?h=Some&t=Own%20Name&p=LinkPass77\x1b[0m Own Name usenetuser " +
		"usenetpass backuppass s3secretkey servetoken newznabkey http://h/api?apikey=other1 /nzb/Old{{older}}.nzb"
	out := maskConsole(in)
	for _, secret := range []string{"LinkPass77", "usenetpass", "backuppass", "s3secretkey", "servetoken", "newznabkey", "other1", "older"} {
		if strings.Contains(out, secret) {
			t.Errorf("%q not hidden: %q", secret, out)
		}
	}
	for _, keep := range []string{"t=Own%20Name", "p=***\x1b[0m", " Own Name ", "usenetuser", "Old{{***}}.nzb"} {
		if !strings.Contains(out, keep) {
			t.Errorf("%q lost: %q", keep, out)
		}
	}
	for _, s := range []string{"backupuser", "usenetuser"} {
		if strings.Contains(maskLog(s), s) {
			t.Errorf("%q in the log", s)
		}
	}
	conf.General.ShowSecrets = true
	if maskConsole(in) != in || maskLog(in) != in {
		t.Error("hidden although show_secrets is set")
	}
	conf.General.ShowSecrets, args.ShowSecrets = false, true
	if maskConsole(in) != in {
		t.Error("hidden although --show-secrets is set")
	}
}
