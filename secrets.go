package main

// What the program writes to the terminal and to the debug log: without passwords and
// other credentials (unless show_secrets or --show-secrets is set), and without control
// characters from outside.

import (
	"encoding/base64"
	"html"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/nilsocket/svach"
)

const secretMask = "***"

// hideSecrets: the default.
func hideSecrets() bool { return !args.ShowSecrets && !conf.General.ShowSecrets }

// The values end at white space, at the next parameter or at a colour sequence.
var (
	nzblnkPassword = regexp.MustCompile(`(nzblnk:[^\s\x1b]*?[?&]p=)[^&\s\x1b]*`)
	nzblnkTitle    = regexp.MustCompile(`(nzblnk:[^\s\x1b]*?[?&]t=)[^&\s\x1b]*`)
	urlSecret      = regexp.MustCompile(`(?i)([?&](?:apikey|nzbkey|_sid|sid|passwd|password|pass|token)=)[^&\s"'\x1b]*`)
	urlUser        = regexp.MustCompile(`(?i)([?&](?:account|user|username)=)[^&\s"'\x1b]*`)
	urlUserinfo    = regexp.MustCompile(`(://)[^/\s:@]+:[^/\s@]+@`)
	filePassword   = regexp.MustCompile(`\{\{[^{}]+\}\}`) // name{{password}}.nzb, also of older files
)

// maskConsole hides passwords, keys and tokens on the terminal. The title and user names
// stay: the user needs the one to see what is searched, the other to find a wrong login.
func maskConsole(text string) string {
	if !hideSecrets() {
		return text
	}
	text = nzblnkPassword.ReplaceAllString(text, "${1}"+secretMask)
	text = urlSecret.ReplaceAllString(text, "${1}"+secretMask)
	text = urlUserinfo.ReplaceAllString(text, "${1}"+secretMask+"@")
	text = filePassword.ReplaceAllString(text, "{{"+secretMask+"}}")
	return maskValues(text, passwordValues())
}

// maskLog hides the same in the debug log, which gets shared in reports, and also user
// names and a title of its own. Header, groups and date are all a report needs; a title
// within the header adds nothing to it and stays.
func maskLog(text string) string {
	if !hideSecrets() {
		return text
	}
	text = nzblnkTitle.ReplaceAllString(maskConsole(text), "${1}"+secretMask)
	text = urlUser.ReplaceAllString(text, "${1}"+secretMask)
	return maskValues(text, privateValues())
}

// maskValues replaces every value in all forms a message may carry it.
func maskValues(text string, values []string) string {
	sanitize, _ := svach.WithOpts("", 255) // as the NZB file name is built
	var forms []string
	for _, v := range values {
		if len(v) < 3 {
			continue // shorter ones would mask ordinary text
		}
		q := strconv.Quote(v) // as %q writes it
		for _, f := range []string{v, url.QueryEscape(v), url.PathEscape(v), strings.ReplaceAll(url.QueryEscape(v), "+", "%20"),
			html.EscapeString(v), q[1 : len(q)-1], sanitize.Name(v)} {
			if len(f) >= 3 {
				forms = append(forms, f)
			}
		}
	}
	sort.SliceStable(forms, func(i, j int) bool { return len(forms[i]) > len(forms[j]) }) // longest first
	for _, f := range forms {
		text = strings.ReplaceAll(text, f, secretMask)
	}
	return text
}

// logins: every user name and password of the configuration.
func logins() [][2]string {
	list := [][2]string{
		{conf.Sabnzbd.BasicauthUsername, conf.Sabnzbd.BasicauthPassword},
		{conf.Nzbget.BasicauthUsername, conf.Nzbget.BasicauthPassword},
		{conf.Synologyds.Username, conf.Synologyds.Password},
		{conf.Easynews.Username, conf.Easynews.Password},
		{conf.Nzbking.Username, conf.Nzbking.Password},
		{conf.Directsearch.Username, conf.Directsearch.Password},
	}
	for _, s := range conf.Directsearch.Servers {
		list = append(list, [2]string{s.Username, s.Password})
	}
	return list
}

func passwordValues() []string {
	out := []string{args.Password, conf.Sabnzbd.Apikey, conf.Sabnzbd.Nzbkey, conf.Serve.Token, conf.Directsearch.CacheS3SecretKey}
	for _, e := range newznabEngines {
		out = append(out, e.apikey)
	}
	for _, l := range logins() {
		out = append(out, l[1])
		if l[0] != "" && l[1] != "" { // as http.go and easynews.go send it
			out = append(out, base64.StdEncoding.EncodeToString([]byte(l[0]+":"+l[1])))
		}
	}
	return out
}

func privateValues() []string {
	out := []string{conf.Directsearch.CacheS3AccessKey}
	for _, l := range logins() {
		out = append(out, l[0])
	}
	if !strings.Contains(args.Header, args.Title) {
		out = append(out, args.Title)
	}
	return out
}

// reSGR: a colour sequence as the program writes it itself (fatih/color).
var reSGR = regexp.MustCompile(`^\x1b\[[0-9;]*m`)

// printable prepares a message for the terminal or the log file: it keeps line breaks,
// tabs and colour sequences (ESC [ … m), and drops every other control character, so an
// escape sequence from a link or a server cannot clear the screen, set the window title
// or move the cursor. What follows a dropped ESC stays visible as plain text.
func printable(s string) string {
	bad := func(r rune) bool { return control(r) && r != '\n' && r != '\t' }
	if strings.IndexFunc(s, bad) < 0 && utf8.ValidString(s) {
		return s
	}
	var b strings.Builder
	for i := 0; i < len(s); {
		if s[i] == 0x1b {
			if m := reSGR.FindString(s[i:]); m != "" {
				b.WriteString(m)
				i += len(m)
				continue
			}
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		if r == utf8.RuneError && size == 1 && s[i] >= 0x80 && s[i] <= 0x9f {
			r = rune(s[i]) // a lone C1 byte, which an 8-bit terminal reads as a control
		}
		if !bad(r) {
			b.WriteString(s[i : i+size])
		}
		i += size
	}
	return b.String()
}
