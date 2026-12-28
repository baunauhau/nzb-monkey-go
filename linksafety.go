package main

import (
	"fmt"
	"regexp"
	"strings"
	"unicode/utf8"
)

// Text from outside (an NZBLNK link, a news server, a search engine) must not steer the
// news server or the terminal:
//
//   - a group name is sent inside "GROUP <name>": a line break in it would make the rest
//     of the line a command of its own, sent with the user's account
//     (nzblnk:?h=x&g=a.b.test%0D%0AQUIT). Only names a newsgroup can have are accepted.
//   - a header, title or password with control characters could clear the screen, set
//     the window title or fake output when printed, and a line break in a title could add
//     a part header to the multipart upload to a downloader.

// reGroup: the characters of a newsgroup name (RFC 5536: letters, digits, + - _ and the
// dot between the parts; & as some old groups have it).
var reGroup = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._+&-]{0,200}$`)

// checkGroups returns an error for the first name no newsgroup can have.
func checkGroups(groups []string) error {
	for _, g := range groups {
		if !reGroup.MatchString(g) {
			return fmt.Errorf("%q is not a valid group name", g)
		}
	}
	return nil
}

// isControl: characters no header, title or password needs and which can change what a
// terminal shows: C0 and C1 controls, DEL, line and paragraph separators, and the marks
// that turn the direction of text.
func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f || r == 0x2028 || r == 0x2029 ||
		r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r == 0x200e || r == 0x200f
}

// hasControl reports whether s holds a control character.
func hasControl(s string) bool { return strings.IndexFunc(s, isControl) >= 0 }

// dropControl removes the control characters from s.
func dropControl(s string) string {
	if !hasControl(s) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if isControl(r) {
			return -1
		}
		return r
	}, s)
}

// reSGR: a colour sequence as the program writes it itself (fatih/color).
var reSGR = regexp.MustCompile(`^\x1b\[[0-9;]*m`)

// printable prepares a message for the terminal or the log file: it keeps line breaks,
// tabs and colour sequences (ESC [ … m), and drops every other control character, so an
// escape sequence from a link or a server cannot clear the screen, set the window title
// or move the cursor. What follows a dropped ESC stays visible as plain text.
func printable(s string) string {
	bad := func(r rune) bool { return isControl(r) && r != '\n' && r != '\t' }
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
