package main

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/fatih/color"
)

type Categories []string

func checkCategories(target string, defaultConfig string) string {
	// If a category argument is provided, it takes precedence
	if args.Category != "" {
		return args.Category
	}

	// Determine category based on configuration
	switch conf.General.Categorize {
	case "default":
		return defaultConfig
	case "off":
		return ""
	case "auto":
		fmt.Println()
		Log.Info("Automatic checking for categories ...")
		for _, category := range conf.Categories {
			if categoryRegexp, err := regexp.Compile("(?i)" + category.regex); err == nil {
				if categoryRegexp.Match([]byte(args.Title)) {
					Log.Info("Using category '%s'", category.name)
					return category.name
				}
			} else {
				Log.Warn("Error in the Regexp for '%s'", category.name)
			}
		}
		Log.Warn("No category did match")
		return ""
	case "manual":
		if targets[target].getCategories == nil {
			return ""
		}
		fmt.Println()
		Log.Info("Manual category selection")
		Log.Info("Getting categories from %s ...", targets[target].name)
		if categories, err := targets[target].getCategories(); err == nil {
			if len(categories) > 0 {
				fmt.Printf("   Please select category:\n")
				color.Set(color.FgCyan)
				for i, category := range categories {
					fmt.Printf("             %d - %s\n", i+1, category)
				}
				fmt.Printf("             X - no category\n")
				color.Unset()
				input := 0
				for input == 0 {
					fmt.Print("   Enter the number of the category: ")
					str := inputReader()
					if str == "x" || str == "X" {
						Log.Info("No category was selected")
						return ""
					}
					input, err = strconv.Atoi(str)
					if err != nil {
						Log.Error("Not a number: %s", str)
						continue
					}
					if input > 0 && input <= len(categories) {
						Log.Info("Using category '%s'", categories[input-1])
						return categories[input-1]
					} else {
						input = 0
					}
				}
			} else {
				Log.Warn("%s returned no categories", targets[target].name)
			}
		} else {
			Log.Error("Unable to get categories: %s", err.Error())
		}
	default:
		Log.Warn("Invalid categorization mode '%s'", conf.General.Categorize)
	}
	return ""
}

// shared stdin reader - a new bufio.Reader per call would discard input
// already buffered by the previous reader, losing typed-ahead or piped input
// between the prompts of the manual category selection
var stdinReader = bufio.NewReader(os.Stdin)

type inputLine struct {
	text string
	err  error
}

// pendingInput: a read still waiting after its prompt timed out (nil = none). The next
// prompt takes its line, two readers of stdin would steal each other's input.
var pendingInput chan inputLine

// inputWithin reads a line, waiting at most d (0 = no limit). ok is false when nothing was
// entered in time or the input ended.
func inputWithin(d time.Duration) (text string, ok bool) {
	if pendingInput == nil {
		ch, reader := make(chan inputLine, 1), stdinReader
		pendingInput = ch
		go func() {
			text, err := reader.ReadString('\n')
			ch <- inputLine{text, err}
		}()
	}
	var timeout <-chan time.Time
	if d > 0 {
		timeout = time.After(d)
	}
	select {
	case line := <-pendingInput:
		pendingInput = nil
		return strings.TrimSpace(line.text), line.err == nil
	case <-timeout:
		return "", false
	}
}

func inputReader() string {
	var input string
	var err error
	if pendingInput != nil {
		line := <-pendingInput
		pendingInput = nil
		input, err = line.text, line.err
	} else {
		input, err = stdinReader.ReadString('\n')
	}
	if err != nil {
		if errors.Is(err, io.EOF) { // prefered way by GoLang doc
			os.Exit(0)
		}
		Log.Warn("An error occurred while reading input. Please try again: %s", err)
		return ""
	}
	return strings.TrimSpace(input)
}
