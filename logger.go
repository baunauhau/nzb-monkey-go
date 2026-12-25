package main

import (
	"fmt"
	"html"
	"log"
	"net/url"
	"os"
	"regexp"
	"sort"
	"strings"

	"github.com/acarl005/stripansi"
	"github.com/fatih/color"
	"github.com/nilsocket/svach"
)

type Logger struct {
	Error func(string, ...interface{})
	Warn  func(string, ...interface{})
	Info  func(string, ...interface{})
	Succ  func(string, ...interface{})
	Debug func(string, ...interface{})
}

// global error logger variables
var (
	logFile *os.File
	logger  *log.Logger
	Log     = Logger{
		Error: logError,
		Warn:  logWarn,
		Info:  logInfo,
		Succ:  logSuccess,
		Debug: logDebug,
	}
)

// error logger function
func logError(logText string, vars ...interface{}) {
	logEntry("error", logText, vars...)
}

func logWarn(logText string, vars ...interface{}) {
	logEntry("warn", logText, vars...)
}

func logInfo(logText string, vars ...interface{}) {
	logEntry("info", logText, vars...)
}

func logSuccess(logText string, vars ...interface{}) {
	logEntry("success", logText, vars...)
}

func logDebug(logText string, vars ...interface{}) {
	logEntry("debug", logText, vars...)
}

func logEntry(logType string, logText string, vars ...interface{}) {

	// init logger if nil
	if args.Debug && logFile == nil {
		// NZB_MONKEY_LOG overrides the log file (e.g. one file per run for analysis)
		if p := os.Getenv("NZB_MONKEY_LOG"); p != "" {
			logFilePath = p
		}
		initLogger(logFilePath)
	}

	// log error
	if logType == "error" {
		if args.Debug {
			logger.Printf("ERROR: %s\n", maskSecrets(stripansi.Strip(strings.Trim(fmt.Sprintf(logText, vars...), "\n"))))
		}
		color.Set(color.FgRed)
		fmt.Printf("   ERROR:    %s\n", fmt.Sprintf(logText, vars...))
		color.Unset()
	}

	// log warn
	if logType == "warn" {
		if args.Debug {
			logger.Printf("WARNING: %s\n", maskSecrets(stripansi.Strip(strings.Trim(fmt.Sprintf(logText, vars...), "\n"))))
		}
		color.Set(color.FgYellow)
		fmt.Printf("   WARNING:  %s\n", fmt.Sprintf(logText, vars...))
		color.Unset()
	}

	// log info
	if logType == "info" {
		if args.Debug {
			logger.Printf("INFO: %s\n", maskSecrets(stripansi.Strip(strings.Trim(fmt.Sprintf(logText, vars...), "\n"))))
		}
		fmt.Printf("   %s\n", fmt.Sprintf(logText, vars...))
	}

	// log success
	if logType == "success" {
		if args.Debug {
			logger.Printf("SUCCESS: %s\n", maskSecrets(stripansi.Strip(strings.Trim(fmt.Sprintf(logText, vars...), "\n"))))
		}
		color.Set(color.FgGreen)
		fmt.Printf("   SUCCESS:  %s\n", fmt.Sprintf(logText, vars...))
		color.Unset()
	}

	// log debug
	if logType == "debug" && args.Debug {
		logger.Printf("DEBUG: %s\n", maskSecrets(stripansi.Strip(strings.Trim(fmt.Sprintf(logText, vars...), "\n"))))
	}

}

// maskSecrets hides the extraction password and a title of its own (plain and encoded,
// e.g. inside the NZBLNK URI or the NZB file name) in the log file: header, groups and
// date are all a report needs. A title within the header adds nothing and stays. The
// console still shows both.
func maskSecrets(text string) string {
	// p= and t= of any NZBLNK URI, however they are encoded
	text = nzblnkSecret.ReplaceAllString(text, "${1}***")
	for _, s := range secretValues() {
		text = strings.ReplaceAll(text, s, "***")
	}
	return text
}

// secretValues: the password and a private title, in all forms a log line may carry them.
func secretValues() []string {
	var out []string
	sanitize, _ := svach.WithOpts("", 255) // as the NZB file name is built
	add := func(v string) {
		if len(v) < 3 {
			return // shorter values would mask ordinary text
		}
		for _, f := range []string{v, url.QueryEscape(v), url.PathEscape(v), strings.ReplaceAll(url.QueryEscape(v), "+", "%20"),
			html.EscapeString(v), sanitize.Name(v)} {
			if len(f) >= 3 {
				out = append(out, f)
			}
		}
	}
	add(args.Password)
	if args.Title != "" && !strings.Contains(args.Header, args.Title) {
		add(args.Title)
	}
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) }) // longest first
	return out
}

var nzblnkSecret = regexp.MustCompile(`(nzblnk:[^\s]*?[?&][pt]=)[^&\s]*`)

func initLogger(file string) {
	var err error
	if logFile, err = os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600); err == nil {
		logger = log.New(logFile, "", log.Ldate|log.Ltime)
		logger.Printf("INFO: %s %s started", appName, appVersion)
	} else {
		color.Set(color.FgRed)
		fmt.Printf("   ERROR: Fatal error while opening log file '%s': %s\n", file, err.Error())
		color.Unset()
		exit(1)
	}
}

func logClose() {
	// clean up
	if logFile != nil {
		logFile.Close()
	}
}
