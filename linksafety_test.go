package main

import (
	"errors"
	"strings"
	"testing"
)

// TestUnsafeLinks: a link whose group name holds a line break (or anything else no
// newsgroup has), or whose header holds a control character, is refused; title and
// password lose their control characters.
func TestUnsafeLinks(t *testing.T) {
	for _, raw := range []string{
		"nzblnk:?t=x&h=abc&g=a.b.test%0D%0AQUIT",
		"nzblnk:?t=x&h=abc&g=a.b.test%0AQUIT",
		"nzblnk:?t=x&h=abc&g=a.b.test%0DQUIT",
		"nzblnk:?t=x&h=abc&g=a.b.test%00",
		"nzblnk:?t=x&h=abc&g=a.b.ok&g=a.b.test%0D%0APOST",
		"nzblnk:?t=x&h=abc&g=a.b.test,a.b.x%0D%0AQUIT",
		"nzblnk:?t=x&h=abc&g=a.b.t%C3%A4st",
		"nzblnk:?t=x&h=ab%1B%5B2Jc&g=a.b.test",
		"nzblnk:?t=x&h=ab%0D%0Ac&g=a.b.test",
	} {
		if _, err := parseNzblnk(raw); !errors.Is(err, errUnsafeLink) {
			t.Errorf("parseNzblnk(%q) = %v, want errUnsafeLink", raw, err)
		}
	}
	link, err := parseNzblnk("nzblnk:?t=a%1B%5D0%3Bx%07b&h=abc&p=pa%0D%0Ass&g=a.b.test&g=alt.binaries.a-b_c%2Bd")
	if err != nil {
		t.Fatal(err)
	}
	if link.title != "a]0;xb" || link.password != "pass" {
		t.Errorf("title %q, password %q", link.title, link.password)
	}
	if len(link.groups) != 2 {
		t.Errorf("groups %q", link.groups)
	}
	// surrounding white space is no attack and stays allowed
	if link, err := parseNzblnk("nzblnk:?h=%20abc%0A&g=%20a.b.test%0A"); err != nil || link.header != "abc" || link.groups[0] != "a.b.test" {
		t.Errorf("surrounding white space: %v, %+v", err, link)
	}
}

func TestCheckGroups(t *testing.T) {
	if err := checkGroups([]string{"alt.binaries.test", "alt.binaries.Test", "a.b.x", "de.alt.dateien+misc", "alt.binaries.tv&film"}); err != nil {
		t.Error(err)
	}
	for _, g := range []string{"", ".alt", "alt bin", "alt\r\nQUIT", "alt\x00", "alt/x", strings.Repeat("a", 202)} {
		if err := checkGroups([]string{"alt.binaries.ok", g}); err == nil {
			t.Errorf("%q accepted", g)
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
