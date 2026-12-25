package main

import (
	"strings"
	"testing"
)

func TestMaskSecretsTitle(t *testing.T) {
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
		got := maskSecrets(line)
		for _, secret := range []string{"Own", "Part%201", "Part+1", "LinkPass77"} {
			if strings.Contains(got, secret) {
				t.Errorf("%q in %q", secret, got)
			}
		}
	}
	if got := maskSecrets("Header:   Some Post Header"); got != "Header:   Some Post Header" {
		t.Errorf("header masked: %q", got)
	}

	// a title within the header names nothing new and stays (the header is what a report needs)
	args.Header, args.Title, args.Password = "Some Post Header", "Some Post", ""
	if got := maskSecrets("Title:    Some Post"); got != "Title:    Some Post" {
		t.Errorf("title within the header masked: %q", got)
	}
}
