package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"html"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	parser "github.com/alexflint/go-arg"
)

// arguments structure
type Args struct {
	Nzblnk      string    `arg:"positional" help:"a qualified NZBLNK URI (nzblnk://?h=...)"`
	Header      string    `arg:"-s,--subject" help:"the header/subject to search for"`
	Title       string    `arg:"-t,--title" help:"the title/tag for the NZB file"`
	Password    string    `arg:"-p,--password" help:"the password to extract the download"`
	Groups      []string  `arg:"-g,--group" help:"the group(s) to search in (several groups seperated with space)"`
	Date        string    `arg:"-d,--date" help:"the date the upload was posted to Usenet (either in the format DD.MM.YYYY or as a Unix timestamp)"`
	Category    string    `arg:"-c,--category" help:"the category to use for the target (if supportet by the target)"`
	UnixDate    int64     `arg:"-"` // will hold the parsed Unix timestamp
	Time        time.Time `arg:"-"` // the same as time.Time
	IsTimestamp bool      `arg:"-"` // will indicate if exact timestamp was passed as date
	Config      string    `arg:"--config" help:"path to the config file"`
	Debug       bool      `arg:"--debug" help:"logs output to log file"`
	ShowSecrets bool      `arg:"--show-secrets" help:"shows passwords, keys and user names in the output and the log file"`
	Register    bool      `arg:"--register" help:"register the NZBLNK protocol"`
	Serve       bool      `arg:"--serve" help:"run as web service accepting NZBLNK URIs via a web page and API"`
	NoWait      bool      `arg:"--no-wait" help:"exit immediately without the countdown pause (for non-interactive use)"`
}

// version information
func (Args) Version() string {
	return " "
}

// additional description
func (Args) Epilogue() string {
	return "   Parameters that are passed as arguments have precedence over the parameters of the NZBLNK.\n\n   For more information visit github.com/Tensai75/nzb-monkey-go\n"
}

// global arguments variable
var args struct {
	Args
}

// parser variable
var argParser *parser.Parser

func parseArguments() {

	parserConfig := parser.Config{
		IgnoreEnv: true,
	}

	// parse flags
	argParser, _ = parser.NewParser(parserConfig, &args)
	if err := parser.Parse(&args); err != nil {
		if err.Error() == "help requested by user" {
			writeHelp(argParser)
			fmt.Println(args.Epilogue())
			exit(0)
		} else if err.Error() == "version requested by user" {
			fmt.Println(args.Version())
			exit(0)
		}
		writeUsage(argParser)
		Log.Error(err.Error())
		exit(1)
	}

}

func checkArguments() {

	if args.Register {
		fmt.Println()
		Log.Info("Registering the 'nzblnk' URL protocol ...")
		registerProtocol()
		exit(0)
	}

	if args.Header == "" && args.Nzblnk == "" {
		writeUsage(argParser)
		Log.Error("You must provide either --subject or a NZBLNK URI")
		exit(1)
	}

	// parse nzblink if provided
	isNzblnk := false
	if args.Nzblnk != "" {
		if link, err := parseNzblnk(args.Nzblnk); err == nil {
			if link.header == "" {
				writeUsage(argParser)
				Log.Error("Invalid NZBLNK URI: missing 'h' parameter")
				exit(1)
			}
			if args.Header == "" {
				args.Header = link.header
			}
			if link.title != "" && args.Title == "" {
				args.Title = link.title
			}
			if link.password != "" && args.Password == "" {
				args.Password = link.password
			}
			if args.Groups == nil {
				args.Groups = link.groups
			}
			if link.date != "" && args.Date == "" {
				isNzblnk = true
				args.Date = link.date
			}
		}
	}

	// make sure a header/subject was provided
	// (covers NZBLNK URIs that could not be parsed at all)
	if args.Header == "" {
		writeUsage(argParser)
		Log.Error("You must provide either --subject or a valid NZBLNK URI")
		exit(1)
	}

	// date argument needs to be parsed because it can have two formats
	if args.Date != "" {
		dateRegexDate := regexp.MustCompile(`^[0-3]\d\.[0-1]\d\.(?:19|20)\d\d$`)
		dateRegexTimestamp := regexp.MustCompile(`^[1-9]\d{9}$`)
		var parseError error
		if match := dateRegexDate.FindStringIndex(args.Date); match != nil {
			var date time.Time
			if date, parseError = time.ParseInLocation("02.01.2006", args.Date, time.Local); parseError == nil {
				// the local day, not UTC: links with a day name the forum's (German) day
				args.Time = date
			}
		} else if match := dateRegexTimestamp.FindStringIndex(args.Date); match != nil {
			var timestamp int64
			timestamp, parseError = strconv.ParseInt(args.Date, 10, 64)
			if parseError == nil {
				args.Time = time.Unix(timestamp, 0)
				args.IsTimestamp = true
			}
		} else {
			parseError = fmt.Errorf("ERROR")
		}
		if parseError == nil {
			args.UnixDate = args.Time.Unix()
		}
		if parseError != nil || args.UnixDate == 0 {
			args.Time = time.Time{}
			if isNzblnk {
				Log.Warn("Invalid NZBLNK URI: invalid input for parameter 'd'")
			} else {
				writeUsage(argParser)
				Log.Error("Invalid input for --date")
				exit(1)
			}
		}
	}

	// set title to header if empty
	if args.Title == "" {
		args.Title = args.Header
	}

	// replace a.b. prefix in groups, also when a link maker wrote a prefix
	// twice ("a.b.alt.binaries.x", "a.b.a.b.x", "alt.binaries.alt.binaries.x"):
	// no such group exists, they all read as alt.binaries.x
	for i, group := range args.Groups {
		if !reNzblnkGroup.MatchString(group) {
			writeUsage(argParser)
			Log.Error("invalid group name: %q", group)
			exit(1)
		}
		args.Groups[i] = expandGroupPrefix(group)
	}

	// unescape title
	args.Title = html.UnescapeString(args.Title)

}

// expandGroupPrefix expands the a.b. abbreviation at the start of a group
// name. A link maker who writes a prefix twice ("a.b.alt.binaries.x",
// "a.b.a.b.x", "alt.binaries.alt.binaries.x") still names the group: the
// doubling is stripped. Prefixes match case-insensitively while the rest of
// the name keeps its case - real groups are not consistently lower case.
func expandGroupPrefix(g string) string {
	const abbrev, full = "a.b.", "alt.binaries."
	hasPrefixFold := func(s, prefix string) bool {
		return len(s) >= len(prefix) && strings.EqualFold(s[:len(prefix)], prefix)
	}
	for {
		if hasPrefixFold(g, abbrev) {
			g = full + g[len(abbrev):]
		}
		if len(g) > len(full) && strings.EqualFold(g[:len(full)], full) {
			if r := g[len(full):]; hasPrefixFold(r, abbrev) || hasPrefixFold(r, full) {
				g = r
				continue
			}
		}
		return g
	}
}

// parsedNzblnk holds the extracted values of a NZBLNK URI.
type parsedNzblnk struct {
	header   string
	title    string
	password string
	groups   []string
	date     string
}

// reNzblnkGroup: what a newsgroup name holds. Anything else, above all a line
// break, would reach the news server inside a command (GROUP ...) and could
// add commands of its own - both cases of letters are allowed, real groups
// are not consistently lower case.
var reNzblnkGroup = regexp.MustCompile(`^[a-zA-Z0-9][a-zA-Z0-9._+&-]{0,200}$`)

// control: characters no header, title or password from a link needs, and which
// could change a terminal's output or a command line: C0 and C1 controls, DEL,
// line and paragraph separators, and the marks that turn the direction of text.
func control(r rune) bool {
	return r < 0x20 || r == 0x7f || r >= 0x80 && r <= 0x9f || r == 0x2028 || r == 0x2029 ||
		r >= 0x202a && r <= 0x202e || r >= 0x2066 && r <= 0x2069 || r == 0x200e || r == 0x200f
}

// hasControl: s holds a control character.
func hasControl(s string) bool { return strings.IndexFunc(s, control) >= 0 }

// dropControl removes the control characters from s.
func dropControl(s string) string {
	if !hasControl(s) {
		return s
	}
	return strings.Map(func(r rune) rune {
		if control(r) {
			return -1
		}
		return r
	}, s)
}

// parseNzblnk extracts the query parameters of a NZBLNK URI. It returns an
// error when the URI cannot be parsed at all; a missing 'h' parameter is not
// treated as an error here so callers can decide how strict to be.
func parseNzblnk(raw string) (*parsedNzblnk, error) {
	nzblnk, err := url.Parse(raw)
	if err != nil {
		return nil, err
	}
	if !strings.EqualFold(nzblnk.Scheme, "nzblnk") {
		return nil, fmt.Errorf("invalid NZBLNK scheme %q", nzblnk.Scheme)
	}
	query, err := url.ParseQuery(nzblnk.RawQuery)
	if err != nil {
		return nil, err
	}
	link := &parsedNzblnk{
		header:   strings.TrimSpace(query.Get("h")),
		title:    dropControl(strings.TrimSpace(query.Get("t"))),
		password: dropControl(strings.TrimSpace(query.Get("p"))),
		date:     strings.TrimSpace(query.Get("d")),
	}
	if hasControl(link.header) {
		return nil, errors.New("control character in the NZBLNK header")
	}
	for _, group := range query["g"] {
		if strings.Contains(group, ",") || strings.Contains(group, ";") || strings.Contains(group, " ") {
			divider := regexp.MustCompile(` *[,; ] *`)
			for _, splitGroup := range divider.Split(group, -1) {
				if splitGroup = strings.TrimSpace(splitGroup); splitGroup != "" {
					link.groups = append(link.groups, splitGroup)
				}
			}
		} else if group = strings.TrimSpace(group); group != "" {
			link.groups = append(link.groups, group)
		}
	}
	for _, group := range link.groups {
		if !reNzblnkGroup.MatchString(group) {
			return nil, errors.New("characters that do not belong in a group name")
		}
	}
	return link, nil
}

func writeUsage(parser *parser.Parser) {
	var buf bytes.Buffer
	parser.WriteUsage(&buf)
	scanner := bufio.NewScanner(&buf)
	for scanner.Scan() {
		fmt.Println("   " + scanner.Text())
	}

}

func writeHelp(parser *parser.Parser) {
	var buf bytes.Buffer
	parser.WriteHelp(&buf)
	scanner := bufio.NewScanner(&buf)
	for scanner.Scan() {
		fmt.Println("   " + scanner.Text())
	}

}
