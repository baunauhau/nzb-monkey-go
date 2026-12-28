package nntp

// The 4,096-byte fault: one large provider never finishes the compressed stream
// of an answer whose uncompressed size is an exact multiple of 4,096 bytes. The
// client receives the zlib header and every deflate block but the last - no
// final block, no Adler-32, and in TERMINATOR mode no "." line - while the
// server considers the answer done and answers the next command at once.
// XFEATURE, XZHDR and XZVER answers are hit identically (byte-identical streams
// there). About 1 answer in 4,096.
//
// Detection: every compressed request is followed by a pipelined DATE. If the
// answer is complete, the "111 yyyymmddhhmmss" status line arrives after the
// stream; if the stream was cut, it arrives where the rest of the stream should
// be. The guard below feeds the compressed bytes to the decompressor and stops
// exactly there, without consuming the status line, so the connection stays in
// sync. Recovery: the lines decompressed so far are kept, and the missing tail
// is asked for again - a different length, hence a different size, hence not cut
// again. A range that yields nothing at all is halved instead (asking the same
// range again would produce the same size and be cut again).

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"strconv"
)

// errTruncated marks a compressed answer the server ended without finishing the
// stream. It is internal: the ranged readers recover transparently and only
// report an ErrStreamCut when recovery is exhausted.
var errTruncated = errors.New("nntp: compressed answer not finished")

// ErrStreamCut is returned when the server cut the compressed answer for a
// range that cannot be recovered: a single article whose line alone hits the
// 4,096-byte fault (the caller may treat that article as missing), or more
// recovery attempts than maxRecoveries.
var ErrStreamCut = errors.New("nntp: server cut the compressed answer")

// maxRecoveries bounds re-requests after cut answers per call (each cut has a
// probability of about 1/4096, so a handful of recoveries is noise; dozens mean
// something else is wrong).
const maxRecoveries = 32

// guard hands the compressed bytes of one stream to the decompressor byte by
// byte (flate reads no further than its stream then: what follows stays in r)
// and stops where the pipelined DATE answer "111 yyyymmddhhmmss" begins: a
// server that cut the stream sends it next. The bytes come from a window of
// what r holds (asking r for each byte measurably slows the decompressor);
// sync removes the handed-out bytes from r, before anyone else reads from it.
type guard struct {
	r   *bufio.Reader
	hit bool
	win []byte // peeked from r; win[:pos] handed out but still in r
	pos int
}

// sync removes the bytes handed out from r.
func (g *guard) sync() {
	if g.pos > 0 {
		g.r.Discard(g.pos)
	}
	g.win, g.pos = nil, 0
}

func (g *guard) ReadByte() (byte, error) {
	if g.hit {
		return 0, io.ErrUnexpectedEOF
	}
	if g.pos == len(g.win) {
		g.sync()
		if _, err := g.r.Peek(1); err != nil { // (waits for data)
			return 0, err
		}
		g.win, _ = g.r.Peek(g.r.Buffered())
	}
	b := g.win[g.pos]
	if b == '1' {
		p := g.win[g.pos:]
		if len(p) < 20 {
			// too few bytes in the window to tell: wait for 20 (as before), then
			// go on with a new window from here
			g.sync()
			if _, err := g.r.Peek(20); err != nil {
				return 0, err
			}
			p, _ = g.r.Peek(20)
			g.win, _ = g.r.Peek(g.r.Buffered())
		}
		pl := p
		if len(pl) > 20 {
			pl = pl[:20]
		}
		if isDateLine(pl) {
			g.hit = true
			return 0, io.ErrUnexpectedEOF
		}
	}
	g.pos++
	return b, nil
}

func (g *guard) Read(p []byte) (int, error) {
	for i := range p {
		b, err := g.ReadByte()
		if err != nil {
			return i, err
		}
		p[i] = b
	}
	return len(p), nil
}

// isDateLine reports whether p is exactly a DATE status line:
// "111 " + 14 digits + CRLF. The strict shape keeps the odds of a false hit
// inside compressed data negligible.
func isDateLine(p []byte) bool {
	if len(p) != 20 || string(p[:4]) != "111 " || p[18] != '\r' || p[19] != '\n' {
		return false
	}
	for _, b := range p[4:18] {
		if b < '0' || b > '9' {
			return false
		}
	}
	return true
}

// span is an inclusive article range being fetched.
type span struct{ a, b int }

// recoverSpans applies the recovery decision after a cut answer and returns the
// spans still to fetch. seen is the highest article number delivered so far
// (s.a-1 when nothing arrived). The second return value is false when the range
// is a single article that cannot be split.
func recoverSpans(s span, seen int) ([]span, bool) {
	switch {
	case seen >= s.b:
		return nil, true // everything arrived despite the cut stream
	case seen >= s.a:
		// progress: ask for the rest (a different length, so a different size)
		return []span{{seen + 1, s.b}}, true
	case s.a == s.b:
		return nil, false
	default:
		// nothing came: the same range would be cut again, so halve it
		mid := s.a + (s.b-s.a)/2
		return []span{{s.a, mid}, {mid + 1, s.b}}, true
	}
}

// leadingNumber parses the article number a header/overview line starts with.
func leadingNumber(line []byte) (int, bool) {
	i := 0
	for i < len(line) && line[i] >= '0' && line[i] <= '9' {
		i++
	}
	if i == 0 {
		return 0, false
	}
	n, err := strconv.Atoi(string(line[:i]))
	return n, err == nil
}

// consumeSentinel reads the answer of the DATE pipelined after a compressed
// request. The answer is due whenever compression is in use - after a complete
// stream just as after a cut one - and reading it keeps the connection in sync.
func (c *Conn) consumeSentinel() error {
	code, line, err := c.readStatus()
	if err != nil {
		return err
	}
	if code != 111 {
		return ProtocolError(fmt.Sprintf("expected the DATE answer, got %q", line))
	}
	return nil
}
