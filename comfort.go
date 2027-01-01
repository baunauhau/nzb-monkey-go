package main

// Settings that make life easier for the user: what the program asks, how long it waits
// for an answer, and when it helps itself with faulty or split uploads.

import (
	"fmt"
	"time"

	"gopkg.in/ini.v1"
)

// Comfort. The ask_ settings are seconds: how long a question waits for an answer. 0 = it
// is not asked, negative = it waits until somebody answers.
type Comfort struct {
	MergeSamePosterResults bool    `ini:"merge_same_poster_results"`
	EnoughMissingPercent   float64 `ini:"enough_missing_segments_percent"`
	AskDate                int     `ini:"ask_date"`
	AskWiden               int     `ini:"ask_widen"`
	AskSearchOn            int     `ini:"ask_search_on"`
	AskResult              int     `ini:"ask_result"`
}

var defaultComfort = Comfort{
	MergeSamePosterResults: true,
	EnoughMissingPercent:   0.5,
	AskDate:                5,
	AskWiden:               10,
	AskSearchOn:            10,
	AskResult:              30,
}

// comfortFromOldSections takes over settings from where other versions have them. A
// setting in [COMFORT] goes first.
func comfortFromOldSections(cfg *ini.File, c *Comfort) {
	old := func(section, name, now string) *ini.Key {
		if cfg.Section("COMFORT").HasKey(now) || !cfg.Section(section).HasKey(name) {
			return nil
		}
		return cfg.Section(section).Key(name)
	}
	if k := old("INDEXER", "merge_same_poster_results", "merge_same_poster_results"); k != nil {
		c.MergeSamePosterResults = k.MustBool(c.MergeSamePosterResults)
	}
	if k := old("NZBCheck", "enough_missing_segments_percent", "enough_missing_segments_percent"); k != nil {
		c.EnoughMissingPercent = k.MustFloat64(c.EnoughMissingPercent)
	}
	if k := old("INDEXER", "prompt_for_multiple_results", "ask_result"); k != nil && !k.MustBool(true) {
		c.AskResult = 0
	}
}

// asks: the question with this setting is asked at all.
func asks(seconds int) bool {
	return seconds != 0 && interactive()
}

// askWait is the time a question waits, as inputWithin takes it (0 = without end).
func askWait(seconds int) time.Duration {
	return time.Duration(max(seconds, 0)) * time.Second
}

// readAnswer is the answer to the choice of a result, "" without one.
func readAnswer() string {
	if !asks(conf.Comfort.AskResult) {
		return ""
	}
	text, _ := inputWithin(askWait(conf.Comfort.AskResult))
	return text
}

// noAnswer names what stands for no answer in a question.
func noAnswer(seconds int) string {
	if seconds < 0 {
		return "Enter"
	}
	return fmt.Sprintf("Enter or %d s without input", seconds)
}
