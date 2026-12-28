package main

import (
	"encoding/base64"
	"fmt"
	"html"
	"io"
	"log"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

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
	loggerFile *os.File
	// a discard logger until the log file is open, so writes before initialization or
	// after close (e.g. from the signal handler during shutdown) never panic
	logger = log.New(io.Discard, "", 0)
	// loggerMu makes the lazy initialization and close atomic: two first writers could
	// both open the file, and a close during the first write raced with it
	loggerMu  sync.Mutex
	logClosed bool
	Log       = Logger{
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
	// without control characters from outside (titles, subjects, server answers): only
	// the program's own colours, line breaks and tabs reach the terminal and the log file
	message := printable(fmt.Sprintf(logText, vars...))

	// open the log file on first use
	if args.Debug {
		ensureLogger()
	}

	// log error
	if logType == "error" {
		if args.Debug {
			logger.Printf("ERROR: %s\n", maskSecrets(stripansi.Strip(strings.Trim(message, "\n"))))
		}
		color.Set(color.FgRed)
		fmt.Printf("   ERROR:    %s\n", message)
		color.Unset()
	}

	// log warn
	if logType == "warn" {
		if args.Debug {
			logger.Printf("WARNING: %s\n", maskSecrets(stripansi.Strip(strings.Trim(message, "\n"))))
		}
		color.Set(color.FgYellow)
		fmt.Printf("   WARNING:  %s\n", message)
		color.Unset()
	}

	// log info
	if logType == "info" {
		if args.Debug {
			logger.Printf("INFO: %s\n", maskSecrets(stripansi.Strip(strings.Trim(message, "\n"))))
		}
		fmt.Printf("   %s\n", message)
	}

	// log success
	if logType == "success" {
		if args.Debug {
			logger.Printf("SUCCESS: %s\n", maskSecrets(stripansi.Strip(strings.Trim(message, "\n"))))
		}
		color.Set(color.FgGreen)
		fmt.Printf("   SUCCESS:  %s\n", message)
		color.Unset()
	}

	// log debug
	if logType == "debug" && args.Debug {
		logger.Printf("DEBUG: %s\n", maskSecrets(stripansi.Strip(strings.Trim(message, "\n"))))
	}

}

// maskSecrets hides in the log file everything secret: the extraction password and a
// title of its own (plain and encoded, e.g. inside the NZBLNK URI or the NZB file name),
// and all credentials of the configuration (user names, passwords, the SABnzbd API key,
// also as a Basic auth header), the Synology session id and credentials in URLs. Header,
// groups and date are all a report needs. A title within the header adds nothing and
// stays. The console still shows the password and the title.
func maskSecrets(text string) string {
	// p= and t= of any NZBLNK URI, however they are encoded
	text = nzblnkSecret.ReplaceAllString(text, "${1}***")
	// credentials as URL parameters (also ones not in the configuration, e.g. _sid) and
	// user:password@ in URLs
	text = urlSecret.ReplaceAllString(text, "${1}***")
	text = urlUserinfo.ReplaceAllString(text, "${1}***@")
	for _, s := range secretValues() {
		text = strings.ReplaceAll(text, s, "***")
	}
	return text
}

// secretValues: the password, a private title and the credentials of the configuration,
// in all forms a log line may carry them.
func secretValues() []string {
	var out []string
	sanitize, _ := svach.WithOpts("", 255) // as the NZB file name is built
	add := func(v string) {
		if len(v) < 3 {
			return // shorter values would mask ordinary text
		}
		q := strconv.Quote(v) // as %q writes it (quotes, backslashes, control characters)
		for _, f := range []string{v, url.QueryEscape(v), url.PathEscape(v), strings.ReplaceAll(url.QueryEscape(v), "+", "%20"),
			html.EscapeString(v), q[1 : len(q)-1], sanitize.Name(v)} {
			if len(f) >= 3 {
				out = append(out, f)
			}
		}
	}
	add(args.Password)
	if args.Title != "" && !strings.Contains(args.Header, args.Title) {
		add(args.Title)
	}
	basic := func(user, pass string) { // as http.go and easynews.go send it
		if user != "" && pass != "" {
			add(base64.StdEncoding.EncodeToString([]byte(user + ":" + pass)))
		}
	}
	for _, v := range []string{
		conf.Sabnzbd.Nzbkey, conf.Sabnzbd.BasicauthUsername, conf.Sabnzbd.BasicauthPassword,
		conf.Nzbget.BasicauthUsername, conf.Nzbget.BasicauthPassword,
		conf.Synologyds.Username, conf.Synologyds.Password,
		conf.Easynews.Username, conf.Easynews.Password,
		conf.Nzbking.Username, conf.Nzbking.Password,
		conf.Directsearch.Username, conf.Directsearch.Password,
	} {
		add(v)
	}
	basic(conf.Sabnzbd.BasicauthUsername, conf.Sabnzbd.BasicauthPassword)
	basic(conf.Nzbget.BasicauthUsername, conf.Nzbget.BasicauthPassword)
	basic(conf.Easynews.Username, conf.Easynews.Password)
	sort.Slice(out, func(i, j int) bool { return len(out[i]) > len(out[j]) }) // longest first
	return out
}

var (
	nzblnkSecret = regexp.MustCompile(`(nzblnk:[^\s]*?[?&][pt]=)[^&\s]*`)
	urlSecret    = regexp.MustCompile(`(?i)([?&](?:apikey|nzbkey|_sid|sid|passwd|password|pass|account|user|username|token)=)[^&\s"']*`)
	urlUserinfo  = regexp.MustCompile(`(://)[^/\s:@]+:[^/\s@]+@`)
)

// initLogger opens the log file. It does not exit on an error: ensureLogger holds
// loggerMu, and exit calls logClose, which takes it too.
func initLogger(file string) error {
	// Make sure path to log file exists
	if err := os.MkdirAll(filepath.Dir(file), 0700); err != nil {
		return fmt.Errorf("Fatal error while creating log file directory '%s': %s", filepath.Dir(file), err.Error())
	}
	f, err := os.OpenFile(file, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0600)
	if err != nil {
		return fmt.Errorf("Fatal error while opening log file '%s': %s", file, err.Error())
	}
	loggerFile = f
	logger = log.New(loggerFile, "", log.Ldate|log.Ltime)
	logger.Printf("INFO: %s %s started", appName, appVersion)
	return nil
}

// ensureLogger opens the log file once (not again after logClose).
func ensureLogger() {
	var err error
	loggerMu.Lock()
	if loggerFile == nil && !logClosed {
		// NZB_MONKEY_LOG overrides the log file (e.g. one file per run for analysis)
		if p := os.Getenv("NZB_MONKEY_LOG"); p != "" {
			logFile = p
		}
		err = initLogger(logFile)
	}
	loggerMu.Unlock()
	if err != nil { // after the unlock: exit closes the log
		color.Set(color.FgRed)
		fmt.Printf("   ERROR: %s\n", err)
		color.Unset()
		exit(1)
	}
}

func logClose() {
	loggerMu.Lock()
	defer loggerMu.Unlock()
	logClosed = true
	if loggerFile != nil {
		loggerFile.Close()
	}
}
