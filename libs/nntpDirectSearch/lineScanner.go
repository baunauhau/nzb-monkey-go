package nntpDirectSearch

import (
	"context"
	"fmt"
	"html"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/Tensai75/nntp"
	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// messageScanner holds the state of one FastMessageScanner run; lineScanner turns the
// overview lines of matching articles into NZB files.
type messageScanner struct {
	header              string
	headerLower         string
	ctx                 context.Context
	ctxCancel           context.CancelFunc
	firstMessage        uint
	lastMessage         uint
	linesScannerWG      sync.WaitGroup
	linesScannerChannel chan string
	iterationNotifier   *callbackNotifier
	results             map[string]map[string]nzbparser.NzbFile
	resultsMutex        sync.Mutex
	lastError           atomic.Value
	messagesRead        atomic.Uint64
	bytesRead           atomic.Uint64
}

var (
	// ErrInvalidMessageRange indicates the provided message range is invalid.
	ErrInvalidMessageRange = fmt.Errorf("invalid message range")
	// ErrMessageScannerCancelled indicates the message scan was cancelled via context.
	ErrMessageScannerCancelled = fmt.Errorf("message scanner cancelled")
	// ErrRetrievingMessageOverview wraps errors encountered while requesting overviews.
	ErrRetrievingMessageOverview = func(first, last uint, err error) error {
		return fmt.Errorf("retrieving message overview failed for range %d-%d: %v", first, last, err)
	}
)

// lineScanner parses overview lines into NZB structures.
func (ds *DirectSearch) lineScanner() {
	matcher := newHeaderMatcher(ds.messageScanner.header)
	for {
		select {
		case <-ds.messageScanner.ctx.Done():
			return
		case line, ok := <-ds.messageScanner.linesScannerChannel:
			if !ok {
				return
			}
			overview, err := nntp.ParseOverviewLine(line)
			if err != nil {
				ds.log(fmt.Sprintf("Failed to parse message line \"%s\": %v", line, err))
				continue
			}
			subject := html.UnescapeString(strings.ToValidUTF8(overview.Subject, ""))
			if matcher.match([]byte(subject)) {
				if subject, err := subjectparser.Parse(subject); err == nil {
					var date int64
					if date = overview.Date.Unix(); date < 0 {
						date = 0
					}
					poster := strings.ToValidUTF8(overview.From, "")
					escapedGroup := html.EscapeString(ds.group)
					// make hashes
					headerHash := GetMD5Hash(subject.Header + poster + strconv.Itoa(subject.TotalFiles))
					fileHash := GetMD5Hash(headerHash + subject.Filename + strconv.Itoa(subject.File) + strconv.Itoa(subject.TotalSegments))
					ds.messageScanner.resultsMutex.Lock()
					if _, ok := ds.messageScanner.results[headerHash]; !ok {
						ds.messageScanner.results[headerHash] = make(map[string]nzbparser.NzbFile)
					}
					if _, ok := ds.messageScanner.results[headerHash][fileHash]; !ok {
						ds.messageScanner.results[headerHash][fileHash] = nzbparser.NzbFile{
							Groups:       []string{escapedGroup},
							Subject:      subject.Subject,
							Poster:       poster,
							Number:       subject.File,
							Filename:     subject.Filename,
							Basefilename: subject.Basefilename,
						}
					}
					file := ds.messageScanner.results[headerHash][fileHash]
					if file.Groups[len(file.Groups)-1] != escapedGroup {
						file.Groups = append(file.Groups, escapedGroup)
					}
					if subject.Segment == 1 {
						file.Subject = subject.Subject
					}
					if int(date) > file.Date {
						file.Date = int(date)
					}
					file.Segments = append(file.Segments, nzbparser.NzbSegment{
						Number: subject.Segment,
						Id:     html.EscapeString(strings.Trim(overview.MessageId, "<>")),
						Bytes:  overview.Bytes,
					})
					ds.messageScanner.results[headerHash][fileHash] = file
					ds.messageScanner.resultsMutex.Unlock()
				}
			}
			ds.messageScanner.messagesRead.Add(1)
			ds.messageScanner.iterationNotifier.Enqueue()
		}
	}
}
