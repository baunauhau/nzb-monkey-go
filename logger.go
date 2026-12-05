package main

import (
	"fmt"
	"log"
	"net/url"
	"os"
	"regexp"
	"strings"

	"github.com/acarl005/stripansi"
	"github.com/fatih/color"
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

// maskSecrets hides the extraction password (plain and URL-encoded, e.g. inside the
// NZBLNK URI or the NZB file name) in the log file. The console still shows it.
func maskSecrets(text string) string {
	// p= of any NZBLNK URI, however it is encoded
	text = nzblnkPassword.ReplaceAllString(text, "${1}***")
	pw := args.Password
	if len(pw) < 3 {
		return text
	}
	for _, v := range []string{pw, url.QueryEscape(pw), url.PathEscape(pw), strings.ReplaceAll(url.QueryEscape(pw), "+", "%20")} {
		text = strings.ReplaceAll(text, v, "***")
	}
	return text
}

var nzblnkPassword = regexp.MustCompile(`(nzblnk:[^\s]*?[?&]p=)[^&\s]*`)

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
