package main

// Asking for an approximate posting date when the NZBLNK link has none.
// The original skips the direct search in that case; here the user gets a few seconds to
// enter a day, otherwise the search goes backwards from now (no_date_hours).

import (
	"bufio"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"golang.org/x/term"
)

const datePromptTimeout = 5 * time.Second

// dateHint is the result of the prompt.
type dateHint struct {
	set    bool      // false: no input -> search backwards from now
	center time.Time // where the outward scan starts
	isDay  bool      // a whole day was given (window = day +- hours)
}

// askForDate prompts on the terminal; without a terminal it returns immediately.
func askForDate() dateHint {
	if !term.IsTerminal(int(os.Stdin.Fd())) {
		Log.Debug("No terminal: not asking for a date")
		return dateHint{}
	}
	fmt.Printf("   No date in the link. Approximate posting date? (YYYY-MM-DD, DD.MM.YYYY, today, yesterday, 3d, 12h)\n")
	fmt.Printf("   [Enter or %d s without input = search backwards from now, last %d h]: ", int(datePromptTimeout.Seconds()), conf.Directsearch.NoDateHours)
	input := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		input <- strings.TrimSpace(line)
	}()
	for {
		select {
		case text := <-input:
			if text == "" {
				Log.Info("No date entered: searching backwards from now")
				return dateHint{}
			}
			if h, err := parseDateHint(text, time.Now()); err == nil {
				if h.isDay {
					Log.Info("Searching around %s (whole day, outward from midday)", h.center.Format("02.01.2006"))
				} else {
					Log.Info("Searching around %s", h.center.Format("02.01.2006 15:04"))
				}
				return h
			} else {
				fmt.Printf("   %v - try again (Enter = backwards from now): ", err)
				continue // no timeout once the user started typing
			}
		case <-time.After(datePromptTimeout):
			fmt.Println()
			Log.Info("No input within %d s: searching backwards from now", int(datePromptTimeout.Seconds()))
			return dateHint{}
		}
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

const widenPromptTimeout = 10 * time.Second

// autoWidenings: how often the window is doubled without asking when nothing was found.
const autoWidenings = 2

// widenWindow: nothing found. The window is doubled twice without asking (a link's date can
// be a day or two off; the parts already read are not read again), then the user is asked
// whether to widen it four times more (10 s, default no). It returns false to stop.
func widenWindow() bool {
	describe := func() string {
		if noDateWindow {
			return fmt.Sprintf("the last %d h", conf.Directsearch.NoDateHours*widenFactor)
		}
		h, fwd := conf.Directsearch.Hours*widenFactor, conf.Directsearch.ForwardHours*widenFactor
		if !args.IsTimestamp {
			fwd = min(fwd, int(dayAfter/time.Hour)*widenFactor)
			return fmt.Sprintf("-%d h before the day / +%d h after it", h, fwd)
		}
		return fmt.Sprintf("-%d h / +%d h", h, fwd)
	}
	current := describe()
	if widenFactor < 1<<autoWidenings {
		widenFactor *= 2
		Log.Info("Not found in %s: widening the search window to %s", current, describe())
		return true
	}
	if widenFactor > 1<<autoWidenings || !term.IsTerminal(int(os.Stdin.Fd())) {
		return false // asked once already, or nobody to ask
	}
	fmt.Printf("\n   Not found in %s. Widen the search window four times and search again?\n", current)
	fmt.Printf("   [y = yes, Enter or %d s = no, quit]: ", int(widenPromptTimeout.Seconds()))
	input := make(chan string, 1)
	go func() {
		line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
		input <- strings.ToLower(strings.TrimSpace(line))
	}()
	select {
	case text := <-input:
		if text != "y" && text != "yes" && text != "j" && text != "ja" {
			Log.Info("Not widening the search window")
			return false
		}
	case <-time.After(widenPromptTimeout):
		fmt.Println()
		Log.Info("No input within %d s: not widening the search window", int(widenPromptTimeout.Seconds()))
		return false
	}
	widenFactor *= 4
	Log.Info("Search window widened from %s to %s", current, describe())
	return true
}
