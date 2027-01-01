package nntpDirectSearch

import (
	"strconv"
	"strings"
	"sync"

	"github.com/Tensai75/subjectparser"
)

// subjectCache parses subjects, each file's only once: the subjects of its segments differ
// in nothing but the segment number, "(12/806)" at the end. A large post has hundreds of
// segments a file, and parsing a subject takes about 20 µs.
type subjectCache struct {
	mu sync.RWMutex
	m  map[string]parsedSubject
}

type parsedSubject struct {
	subjectparser.Subject
	uncounted bool // no file counter, see noFileCount
}

// subjectCacheMax bounds the cache (files, not segments)
const subjectCacheMax = 50000

// cutSegment splits a subject around the number of its last counter "(n/m)". Not ok: there
// is none, n or m is 0, or a slash follows that may belong to another counter.
func cutSegment(s string) (before, after string, n int, ok bool) {
	slash := strings.LastIndexByte(s, '/')
	if slash < 0 {
		return "", "", 0, false
	}
	open := slash
	for open > 0 && s[open-1] >= '0' && s[open-1] <= '9' {
		open--
	}
	end := slash + 1
	for end < len(s) && s[end] >= '0' && s[end] <= '9' {
		end++
	}
	if open == slash || open == 0 || s[open-1] != '(' || end == slash+1 || end == len(s) || s[end] != ')' {
		return "", "", 0, false
	}
	n, err := strconv.Atoi(s[open:slash])
	if total, err2 := strconv.Atoi(s[slash+1 : end]); err != nil || err2 != nil || n == 0 || total == 0 {
		return "", "", 0, false
	}
	return s[:open], s[slash:], n, true
}

// parse returns what subjectparser.Parse and noFileCount do.
func (c *subjectCache) parse(subject string) (subjectparser.Subject, bool, error) {
	subject = strings.TrimSpace(subject)
	before, after, n, ok := cutSegment(subject)
	if !ok {
		s, err := subjectparser.Parse(subject)
		return s, noFileCount(subject), err
	}
	key := before + after
	c.mu.RLock()
	p, hit := c.m[key]
	c.mu.RUnlock()
	if hit {
		p.Subject.Subject, p.Segment = subject, n
		return p.Subject, p.uncounted, nil
	}
	s, err := subjectparser.Parse(subject)
	uncounted := noFileCount(subject)
	if err == nil && s.Segment == n {
		c.mu.Lock()
		if c.m == nil {
			c.m = map[string]parsedSubject{}
		}
		if len(c.m) < subjectCacheMax {
			c.m[key] = parsedSubject{s, uncounted}
		}
		c.mu.Unlock()
	}
	return s, uncounted, err
}
