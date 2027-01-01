package main

// The search window of the direct search: from the date in the link, or, without one, from
// a date typed at a prompt or backwards from now. When nothing is found the window is
// widened.

import (
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

const (
	datePromptTimeout  = 5 * time.Second
	widenPromptTimeout = 10 * time.Second
)

var (
	noDateWindow bool // no date known: the window is the last no_date_hours
	dateGuessed  bool // the date was typed at the prompt, not given by the link
	// foundInside: the post was found incomplete and lies well inside the window, so
	// nothing of it can be missing for being outside
	foundInside bool
	widenFactor = 1 // how often the configured window has been multiplied
	// scanned: per server and group the articles searched in full in an earlier round,
	// not read again after widening
	scanned = map[string][2]uint{}
)

// scannedKey names a group on a server (each server numbers its articles itself).
func scannedKey(server *UsenetServer, group string) string {
	return fmt.Sprintf("%s:%d|%s", strings.ToLower(server.Host), server.Port, group)
}

// markScanned remembers first..last as searched in full.
func markScanned(key string, first, last uint) {
	if old, ok := scanned[key]; ok && old[0] <= last && first <= old[1] {
		first, last = min(first, old[0]), max(last, old[1])
	}
	scanned[key] = [2]uint{first, last}
}

// exactTime: the link names the second the post was made, so the scan starts there at
// once. A time on the full hour is a placeholder (seen: 12:00, the post was made 6.8 h
// earlier), one typed at the prompt a guess: there the probes go first. After widening the
// place itself has been searched already.
func exactTime() bool {
	return args.IsTimestamp && !noDateWindow && !dateGuessed && widenFactor == 1 && args.UnixDate%3600 != 0
}

// setSearchWindow derives start and end of the search from the date, the configured hours
// and the widening.
func setSearchWindow() {
	const hour = 60 * 60
	f := int64(widenFactor)
	if noDateWindow {
		startDate, endDate = args.UnixDate-int64(conf.Directsearch.NoDateHours)*hour*f, args.UnixDate
		return
	}
	startDate = args.UnixDate - int64(conf.Directsearch.Hours)*hour*f
	endDate = args.UnixDate + int64(conf.Directsearch.ForwardHours)*hour*f
	if !args.IsTimestamp {
		endDate += 24 * hour
	}
}

// interactive: somebody can answer a prompt.
func interactive() bool {
	return !args.NoWait && term.IsTerminal(int(os.Stdin.Fd()))
}

// chooseDate: the link has no date. The user gets a few seconds to enter one, otherwise
// the search goes backwards from now.
func chooseDate() {
	hint := dateHint{}
	if interactive() {
		hint = askForDate()
	}
	switch {
	case hint.isDay: // the same as d=DD.MM.YYYY: the day from 00:00
		day := hint.center
		args.UnixDate = time.Date(day.Year(), day.Month(), day.Day(), 0, 0, 0, 0, time.Local).Unix()
		args.IsTimestamp = false
	case hint.set:
		args.UnixDate, args.IsTimestamp, dateGuessed = hint.center.Unix(), true, true
	default:
		args.UnixDate, args.IsTimestamp, noDateWindow = time.Now().Unix(), true, true
		Log.Warn("No date provided: searching backwards from now (%d hours, setting no_date_hours)", conf.Directsearch.NoDateHours)
	}
}

// dateHint is the answer to the date prompt.
type dateHint struct {
	set    bool      // false: nothing entered
	center time.Time // where the search starts
	isDay  bool      // a whole day was given
}

func askForDate() dateHint {
	fmt.Printf("   No date in the link. Approximate posting date? (YYYY-MM-DD, DD.MM.YYYY, today, yesterday, 3d, 12h)\n")
	fmt.Printf("   [Enter or %d s without input = search backwards from now, last %d h]: ", int(datePromptTimeout.Seconds()), conf.Directsearch.NoDateHours)
	wait := datePromptTimeout
	for {
		text, ok := inputWithin(wait)
		if !ok {
			fmt.Println()
		}
		if !ok || text == "" {
			return dateHint{}
		}
		hint, err := parseDateHint(text, time.Now())
		if err == nil {
			return hint
		}
		fmt.Printf("   %v - try again (Enter = backwards from now): ", err)
		wait = 0 // no hurry once the user has started typing
	}
}

var (
	reISODay    = regexp.MustCompile(`^(\d{4})-(\d{1,2})-(\d{1,2})$`)
	reGermanDay = regexp.MustCompile(`^(\d{1,2})\.(\d{1,2})\.(\d{4})$`)
	reRelative  = regexp.MustCompile(`^(\d+(?:\.\d+)?)\s*([dhm])$`)
)

// parseDateHint understands days (YYYY-MM-DD, DD.MM.YYYY, today, yesterday; also German
// heute/gestern) and relative times (3d, 12h, 90m ago).
func parseDateHint(text string, now time.Time) (dateHint, error) {
	t := strings.ToLower(strings.TrimSpace(text))
	day := func(y, m, d int) (dateHint, error) {
		midday := time.Date(y, time.Month(m), d, 12, 0, 0, 0, time.Local)
		if midday.Month() != time.Month(m) || midday.Day() != d {
			return dateHint{}, fmt.Errorf("invalid date '%s'", text)
		}
		if midday.Add(-12 * time.Hour).After(now) {
			return dateHint{}, fmt.Errorf("date '%s' is in the future", text)
		}
		return dateHint{set: true, center: midday, isDay: true}, nil
	}
	switch t {
	case "today", "heute":
		return day(now.Year(), int(now.Month()), now.Day())
	case "yesterday", "gestern":
		y := now.AddDate(0, 0, -1)
		return day(y.Year(), int(y.Month()), y.Day())
	}
	if m := reISODay.FindStringSubmatch(t); m != nil {
		y, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		d, _ := strconv.Atoi(m[3])
		return day(y, mo, d)
	}
	if m := reGermanDay.FindStringSubmatch(t); m != nil {
		d, _ := strconv.Atoi(m[1])
		mo, _ := strconv.Atoi(m[2])
		y, _ := strconv.Atoi(m[3])
		return day(y, mo, d)
	}
	if m := reRelative.FindStringSubmatch(t); m != nil {
		v, _ := strconv.ParseFloat(m[1], 64)
		unit := map[string]time.Duration{"d": 24 * time.Hour, "h": time.Hour, "m": time.Minute}[m[2]]
		return dateHint{set: true, center: now.Add(-time.Duration(v * float64(unit)))}, nil
	}
	return dateHint{}, fmt.Errorf("cannot read '%s'", text)
}

// widenWindow: nothing was found. The window is doubled widen_window times without asking
// (a link's date can be a day or two off; what was searched is not read again), then the
// user is asked once whether to search one four times as wide. It returns false to stop.
func widenWindow() bool {
	describe := func() string {
		if noDateWindow {
			return fmt.Sprintf("the last %d h", conf.Directsearch.NoDateHours*widenFactor)
		}
		return fmt.Sprintf("-%d h / +%d h", conf.Directsearch.Hours*widenFactor, conf.Directsearch.ForwardHours*widenFactor)
	}
	current, auto := describe(), 1<<min(max(conf.Directsearch.WidenWindow, 0), 8)
	if auto == 1 {
		return false
	}
	if widenFactor < auto {
		widenFactor *= 2
		Log.Info("Not found in %s: widening the search window to %s", current, describe())
		return true
	}
	if widenFactor > auto || !interactive() {
		return false // asked once already, or nobody to ask
	}
	fmt.Printf("\n   Not found in %s. Search a window four times as wide?\n", current)
	fmt.Printf("   [y = yes, Enter or %d s without input = no]: ", int(widenPromptTimeout.Seconds()))
	text, ok := inputWithin(widenPromptTimeout)
	if !ok {
		fmt.Println()
	}
	switch strings.ToLower(text) {
	case "y", "yes", "j", "ja":
		widenFactor *= 4
		Log.Info("Search window widened to %s", describe())
		return true
	}
	return false
}
