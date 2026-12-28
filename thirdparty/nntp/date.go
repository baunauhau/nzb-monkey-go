// Copyright 2011 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// RFC5322 date parsing. Copied from net/mail Go standard
// library package.
package nntp

import (
	"errors"
	"strings"
	"time"
)

// Layouts suitable for passing to time.Parse.
// These are tried in order.
var dateLayouts []string

func init() {
	// Generate layouts based on RFC 5322, section 3.3.

	dows := [...]string{"", "Mon, "}   // day-of-week
	days := [...]string{"2", "02"}     // day = 1*2DIGIT
	years := [...]string{"2006", "06"} // year = 4*DIGIT / 2*DIGIT
	seconds := [...]string{":05", ""}  // second
	// "-0700 (MST)" is not in RFC 5322, but is common.
	zones := [...]string{"-0700", "MST", "-0700 (MST)"} // zone = (("+" / "-") 4DIGIT) / "GMT" / ...

	for _, dow := range dows {
		for _, day := range days {
			for _, year := range years {
				for _, second := range seconds {
					for _, zone := range zones {
						s := dow + day + " Jan " + year + " 15:04" + second + " " + zone
						dateLayouts = append(dateLayouts, s)
					}
				}
			}
		}
	}
}

func parseDate(date string) (time.Time, error) {
	// "-0800 (UTC)": a trailing comment would make time.Parse prefer the zone name over
	// the numeric offset; the offset is authoritative, so drop the comment
	if i := strings.LastIndex(date, " ("); i > 0 && strings.HasSuffix(date, ")") {
		date = date[:i]
	}
	if t, ok := fastDate(date); ok {
		return t, nil
	}
	for _, layout := range dateLayouts {
		t, err := time.Parse(layout, date)
		if err == nil {
			return t, nil
		}
	}
	return time.Time{}, errors.New("date cannot be parsed")
}

func month(s string) time.Month {
	switch s {
	case "Jan":
		return 1
	case "Feb":
		return 2
	case "Mar":
		return 3
	case "Apr":
		return 4
	case "May":
		return 5
	case "Jun":
		return 6
	case "Jul":
		return 7
	case "Aug":
		return 8
	case "Sep":
		return 9
	case "Oct":
		return 10
	case "Nov":
		return 11
	case "Dec":
		return 12
	}
	return 0
}

func weekday(s string) bool {
	switch s {
	case "Mon", "Tue", "Wed", "Thu", "Fri", "Sat", "Sun":
		return true
	}
	return false
}

// daysIn: the days of a month.
func daysIn(m time.Month, year int) int {
	switch m {
	case 2:
		if year%4 == 0 && (year%100 != 0 || year%400 == 0) {
			return 29
		}
		return 28
	case 4, 6, 9, 11:
		return 30
	}
	return 31
}

// fastDate reads the usual form "[Mon, ]2 Jan 2006 15:04[:05] -0700" (or GMT,
// UTC, a two-digit year) by hand; ok false for anything else, which then goes
// to the layouts as before. A failed time.Parse builds an error value - for
// millions of overview lines the layout loop was most of the CPU of a scan.
// Ported from nzblnk-turbo internal/nzb/overview.go.
func fastDate(s string) (t time.Time, ok bool) {
	if len(s) > 5 && s[3] == ',' && s[4] == ' ' {
		if !weekday(s[:3]) {
			return t, false
		}
		s = s[5:]
	}
	num := func(n int) (int, bool) { // exactly n digits
		if len(s) < n {
			return 0, false
		}
		v := 0
		for i := 0; i < n; i++ {
			c := s[i]
			if c < '0' || c > '9' {
				return 0, false
			}
			v = v*10 + int(c-'0')
		}
		s = s[n:]
		return v, true
	}
	lit := func(c byte) bool {
		if len(s) == 0 || s[0] != c {
			return false
		}
		s = s[1:]
		return true
	}
	var day int
	if len(s) > 1 && s[1] == ' ' {
		day, ok = num(1)
	} else {
		day, ok = num(2)
	}
	if !ok || !lit(' ') || len(s) < 4 {
		return t, false
	}
	mon := month(s[:3])
	if mon == 0 || s[3] != ' ' {
		return t, false
	}
	s = s[4:]
	year, ok := num(4)
	if !ok {
		// two digits, as time.Parse reads "06": 69-99 the 1900s, else the 2000s
		if year, ok = num(2); !ok {
			return t, false
		}
		if year >= 69 {
			year += 1900
		} else {
			year += 2000
		}
	}
	if !lit(' ') {
		return t, false
	}
	h, ok := num(2)
	if !ok || !lit(':') {
		return t, false
	}
	mi, ok := num(2)
	if !ok {
		return t, false
	}
	sec := 0
	if len(s) > 0 && s[0] == ':' {
		s = s[1:]
		if sec, ok = num(2); !ok {
			return t, false
		}
	}
	if !lit(' ') {
		return t, false
	}
	off := 0
	zname := ""
	switch {
	case s == "GMT" || s == "UTC":
		zname = s
	case len(s) == 5 && (s[0] == '+' || s[0] == '-'):
		sign := 1
		if s[0] == '-' {
			sign = -1
		}
		s = s[1:]
		zh, ok1 := num(2)
		zm, ok2 := num(2)
		if !ok1 || !ok2 || zm > 59 {
			return t, false
		}
		off = sign * (zh*3600 + zm*60)
	default:
		return t, false
	}
	if day < 1 || day > daysIn(mon, year) || h > 23 || mi > 59 || sec > 59 {
		return t, false
	}
	// as time.Parse: the time keeps its zone, GMT/UTC as named zones, a
	// numeric offset as a nameless fixed zone
	return time.Date(year, mon, day, h, mi, sec, 0, time.FixedZone(zname, off)), true
}
