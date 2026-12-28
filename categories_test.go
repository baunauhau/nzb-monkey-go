package main

import (
	"bufio"
	"fmt"
	"strings"
	"testing"
)

func TestCheckCategoriesArgumentPrecedence(t *testing.T) {
	oldArgs, oldMode, oldCategories := args, conf.General.Categorize, conf.Categories
	t.Cleanup(func() {
		args, conf.General.Categorize, conf.Categories = oldArgs, oldMode, oldCategories
		delete(targets, "TEST_CATEGORY")
	})

	targets["TEST_CATEGORY"] = Target{
		getCategories: func() (Categories, error) {
			t.Error("category lookup should not run when an argument is provided")
			return nil, nil
		},
	}
	args.Category = "requested"
	args.Title = "matching title"
	conf.Categories = []CategorySettings{{name: "automatic", regex: "matching"}}
	for _, mode := range []string{"off", "default", "auto", "manual", "invalid"} {
		t.Run(mode, func(t *testing.T) {
			conf.General.Categorize = mode
			if got := checkCategories("TEST_CATEGORY", ""); got != "requested" {
				t.Errorf("category = %q, want %q", got, "requested")
			}
		})
	}
}

func TestCheckCategoriesModes(t *testing.T) {
	oldArgs, oldMode, oldCategories, oldWarn := args, conf.General.Categorize, conf.Categories, Log.Warn
	t.Cleanup(func() {
		args, conf.General.Categorize, conf.Categories, Log.Warn = oldArgs, oldMode, oldCategories, oldWarn
	})
	args.Category = ""
	args.Title = "matching title"
	conf.Categories = []CategorySettings{{name: "automatic", regex: "matching"}}
	for _, test := range []struct {
		mode, defaultCategory, want, warning string
	}{
		{mode: "off", defaultCategory: "fallback"},
		{mode: "default", defaultCategory: "fallback", want: "fallback"},
		{mode: "default"},
		{mode: "auto", defaultCategory: "fallback", want: "automatic"},
		{mode: "manual", defaultCategory: "fallback"},
		{mode: "invalid", defaultCategory: "fallback", warning: "invalid"},
	} {
		t.Run(test.mode+"/"+test.defaultCategory, func(t *testing.T) {
			var warnings []string
			Log.Warn = func(format string, values ...interface{}) {
				warnings = append(warnings, fmt.Sprintf(format, values...))
			}
			conf.General.Categorize = test.mode
			if got := checkCategories("EXECUTE", test.defaultCategory); got != test.want {
				t.Errorf("category = %q, want %q", got, test.want)
			}
			if test.warning == "" && len(warnings) != 0 {
				t.Errorf("unexpected warnings: %v", warnings)
			} else if test.warning != "" && (len(warnings) != 1 || !strings.Contains(warnings[0], test.warning)) {
				t.Errorf("warnings = %v, want warning containing %q", warnings, test.warning)
			}
		})
	}
}

// consecutive manual selections for different targets must consume successive
// stdin lines independently - category names may differ per target
func TestCheckCategoriesManualPerTarget(t *testing.T) {
	oldTargets, oldArgs, oldMode, oldStdin := targets, args, conf.General.Categorize, stdinReader
	t.Cleanup(func() { targets, args, conf.General.Categorize, stdinReader = oldTargets, oldArgs, oldMode, oldStdin })

	targets["FAKEA"] = Target{name: "FakeA", getCategories: func() (Categories, error) { return Categories{"a-one", "a-two"}, nil }}
	targets["FAKEB"] = Target{name: "FakeB", getCategories: func() (Categories, error) { return Categories{"b-one", "b-two"}, nil }}
	defer delete(targets, "FAKEA")
	defer delete(targets, "FAKEB")
	args.Category = ""
	conf.General.Categorize = "manual"
	stdinReader = bufio.NewReader(strings.NewReader("1\n2\n"))

	if got := checkCategories("FAKEA", ""); got != "a-one" {
		t.Errorf("FAKEA category = %q, want %q", got, "a-one")
	}
	if got := checkCategories("FAKEB", ""); got != "b-two" {
		t.Errorf("FAKEB category = %q, want %q", got, "b-two")
	}
}

// selecting X leaves the target without a category
func TestCheckCategoriesManualNoCategory(t *testing.T) {
	oldTargets, oldArgs, oldMode, oldStdin := targets, args, conf.General.Categorize, stdinReader
	t.Cleanup(func() { targets, args, conf.General.Categorize, stdinReader = oldTargets, oldArgs, oldMode, oldStdin })

	targets["FAKEA"] = Target{name: "FakeA", getCategories: func() (Categories, error) { return Categories{"a-one"}, nil }}
	defer delete(targets, "FAKEA")
	args.Category = ""
	conf.General.Categorize = "manual"
	stdinReader = bufio.NewReader(strings.NewReader("x\n"))

	if got := checkCategories("FAKEA", ""); got != "" {
		t.Errorf("checkCategories() = %q, want empty", got)
	}
}

// an invalid regex must be skipped, not abort the whole check
func TestCheckCategoriesInvalidRegex(t *testing.T) {
	oldArgs, oldMode, oldCategories := args, conf.General.Categorize, conf.Categories
	t.Cleanup(func() { args, conf.General.Categorize, conf.Categories = oldArgs, oldMode, oldCategories })
	args.Category = ""
	args.Title = "Some.Movie.x264"
	conf.General.Categorize = "auto"
	conf.Categories = []CategorySettings{
		{name: "broken", regex: "([unclosed"},
		{name: "movies", regex: "x264"},
	}

	if got := checkCategories("SABNZBD", ""); got != "movies" {
		t.Errorf("checkCategories() = %q, want movies", got)
	}
}

// consecutive reads must not lose input already buffered by a previous
// call (regression test: a fresh bufio.Reader per call discarded buffered
// input, e.g. when pasting multiple lines at once)
func TestInputReaderBufferedInput(t *testing.T) {
	old := stdinReader
	defer func() { stdinReader = old }()
	stdinReader = bufio.NewReader(strings.NewReader("1\nx\n"))

	if got := inputReader(); got != "1" {
		t.Errorf("inputReader() = %q, want %q", got, "1")
	}
	if got := inputReader(); got != "x" {
		t.Errorf("second inputReader() = %q, want %q", got, "x")
	}
}

func TestInputReaderTrimsSpace(t *testing.T) {
	old := stdinReader
	defer func() { stdinReader = old }()
	stdinReader = bufio.NewReader(strings.NewReader("  2  \r\n"))

	if got := inputReader(); got != "2" {
		t.Errorf("inputReader() = %q, want %q", got, "2")
	}
}
