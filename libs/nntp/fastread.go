package nntp

// Fast, bandwidth-saving reads for header scans:
//
//   - XFEATURE COMPRESS GZIP: many providers (e.g. Giganews) compress multi-line
//     XOVER/XHDR/LIST responses with zlib/gzip when this is enabled. The status line then
//     ends with "[COMPRESS=GZIP]" and the body is a compressed stream followed by ".\r\n".
//     Measured on the test provider: XHDR Subject for 20,000 articles 0.64 s instead of 7.85 s.
//   - XZHDR / XZVER (xz.go): used when XFEATURE is refused and CAPABILITIES lists them.
//   - XHDR <header> instead of XOVER when only one field is needed (~80 instead of ~270
//     bytes per article for the Subject).
//   - OVER is tried once per connection; servers that reject it (the test provider answers 400)
//     get XOVER directly afterwards, saving a round trip per request.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"encoding/binary"
	"errors"
	"fmt"
	"hash/adler32"
	"io"
	"strconv"
	"strings"
	"sync/atomic"
	"time"
)

// compression state per connection (kept outside Conn to keep the original struct unchanged)
type fastState struct {
	compress bool
	noOver   bool
	group    string // currently selected group (set by Group)
	// status text of the last command; a compressed body is announced there
	lastStatus string
	// sentinel DATE answers still to be read (sent after each compressed request)
	sentinels int
	// XFEATURE COMPRESS GZIP TERMINATOR: the terminator is inside the compressed stream. The
	// stream is still not always finished: an answer of exactly n x 4,096 bytes loses its
	// last block on the test provider, so every request gets its own sentinel DATE too
	terminator bool
	// XZHDR / XZVER from CAPABILITIES, used when XFEATURE COMPRESS GZIP is refused (xz.go)
	xzhdr, xzver bool
	// repeatedSums: duplicate Adler-32 checksums dropped after TERMINATOR streams
	repeatedSums int
}

// multiline commands whose answers may come compressed
var compressibleCmds = []string{"OVER ", "XOVER ", "XHDR ", "HDR ", "LIST", "NEWGROUPS", "NEWNEWS", "LISTGROUP", "XZHDR ", "XZVER "}

func isCompressible(cmd string) bool {
	u := strings.ToUpper(cmd)
	for _, p := range compressibleCmds {
		if strings.HasPrefix(u, p) {
			return true
		}
	}
	return false
}

// sentinelSuffix returns "DATE\r\n" (and counts it) when a compressible command is sent on
// a compressing connection: its answer is a status line that marks the end of the
// compressed body unambiguously, and a stream the server never finished is recognised
// when DATE's answer arrives inside it (also with TERMINATOR).
func (c *Conn) sentinelSuffix(cmd string) string {
	if c.fast == nil || !isCompressible(cmd) || !c.fast.compress && !isXZ(cmd) {
		return ""
	}
	c.fast.sentinels++
	return "DATE\r\n"
}

// consumeSentinels reads pending sentinel answers before the next command.
func (c *Conn) consumeSentinels() error {
	for c.fast != nil && c.fast.sentinels > 0 {
		line, err := c.r.ReadString('\n')
		if err != nil {
			return err
		}
		if !strings.HasPrefix(line, "111") {
			return ProtocolError("unexpected answer instead of sentinel DATE: " + strings.TrimSpace(line))
		}
		c.fast.sentinels--
	}
	return nil
}

func (c *Conn) lastCompressed() bool {
	return c.fast != nil && c.fast.compress && strings.Contains(strings.ToUpper(c.fast.lastStatus), "COMPRESS=GZIP")
}

type errReader struct{ err error }

func (e errReader) Read([]byte) (int, error) { return 0, e.err }

var errStopLines = errors.New("stop")

// ErrStop can be returned by a line callback to stop reading early; the rest of the
// response is still consumed so the connection stays usable.
var ErrStop = errStopLines

func (c *Conn) state() *fastState {
	if c.fast == nil {
		c.fast = &fastState{}
	}
	return c.fast
}

// EnableCompression asks the server to compress multi-line responses
// (XFEATURE COMPRESS GZIP). It returns false if the server does not support it;
// the connection keeps working uncompressed in that case.
func (c *Conn) EnableCompression() bool {
	// prefer TERMINATOR: self-delimiting streams (plain GZIP truncates on the test provider);
	// a sentinel DATE still follows every request (the 4,096-byte bug, sentinelSuffix)
	if _, _, err := c.cmd(290, "XFEATURE COMPRESS GZIP TERMINATOR"); err == nil {
		c.state().compress = true
		c.state().terminator = true
		return true
	}
	if _, _, err := c.cmd(290, "XFEATURE COMPRESS GZIP"); err != nil {
		return c.enableXZ() // XZHDR / XZVER, if CAPABILITIES lists them
	}
	c.state().compress = true
	return true
}

// hdrVerb and overVerb: the command for subjects and overviews on this connection.
func (c *Conn) hdrVerb() string {
	if c.fast != nil && !c.fast.compress && c.fast.xzhdr {
		return "XZHDR"
	}
	return "XHDR"
}

func (c *Conn) xzOver() bool {
	return c.fast != nil && !c.fast.compress && c.fast.xzver
}

// CompressionTerminator reports whether the TERMINATOR variant is active.
func (c *Conn) CompressionTerminator() bool {
	return c.fast != nil && c.fast.terminator
}

// readTerminatedLines: TERMINATOR mode (and XZ in the zlib format) - the zlib/gzip stream
// contains the whole body incl. the "." line. Go's decompressors stop exactly at the end of
// a finished stream, so the next answer stays untouched. With a sentinel DATE pending, a
// stream the server never finished (the 4,096-byte bug) is recognised when DATE's answer
// arrives inside it: the complete lines so far are delivered and ErrCompressedTruncated is
// returned, DATE's answer is left for the sentinel. A copy of the stream's Adler-32
// checksum right after it (sent by one provider) is dropped.
func (c *Conn) readTerminatedLines(fn func([]byte) error) error {
	head, err := c.r.Peek(2)
	if err != nil {
		return err
	}
	var src interface {
		io.Reader
		io.ByteReader
	} = c.r
	var g *dateGuard
	if c.fast != nil && c.fast.sentinels > 0 {
		g = &dateGuard{r: c.r}
		src = g
	}
	isGzip := head[0] == 0x1f && head[1] == 0x8b
	var zr io.ReadCloser
	if isGzip {
		gz, err := gzip.NewReader(src)
		if err != nil {
			return c.cutOr(g, err)
		}
		gz.Multistream(false)
		zr = gz
	} else if zr, err = zlib.NewReader(src); err != nil {
		return c.cutOr(g, err)
	}
	sum := adler32.New()
	dr := bufio.NewReaderSize(io.TeeReader(zr, sum), 256*1024)
	var fnErr error
	err = scanBody(dr, func(line []byte) error {
		err := fn(line)
		if err != nil && fnErr == nil {
			fnErr = err
		}
		return err
	})
	sawEnd := err == nil || err == fnErr // the "." line came
	if sawEnd {
		_, err = io.Copy(io.Discard, dr) // the rest of the stream and its checksum
	}
	if g != nil && g.ended {
		if fnErr != nil && fnErr != errStopLines {
			return fnErr
		}
		if sawEnd {
			return nil // all lines came, only the stream's end was lost
		}
		return ErrCompressedTruncated
	}
	if err != nil && err != fnErr {
		return err
	}
	zr.Close()
	if !isGzip {
		c.dropRepeatedSum(sum.Sum32())
	}
	if fnErr == errStopLines {
		return nil
	}
	return fnErr
}

// cutOr: an error while opening the stream is a cut stream when DATE's answer came instead.
func (c *Conn) cutOr(g *dateGuard, err error) error {
	if g != nil && g.ended {
		return ErrCompressedTruncated
	}
	return err
}

// dropRepeatedSum discards 4 bytes after a finished zlib stream when they repeat its
// Adler-32 checksum and the sentinel DATE's answer follows them (one provider sends the
// checksum twice; the copy would stand before the next answer and break the connection).
func (c *Conn) dropRepeatedSum(sum uint32) {
	if c.fast == nil || c.fast.sentinels == 0 {
		return
	}
	if p, err := c.r.Peek(4); err != nil || string(p) == "111 " {
		return // the usual case: DATE's answer follows at once
	}
	p, err := c.r.Peek(24)
	if err != nil || !isDateLine(p[4:24]) || binary.BigEndian.Uint32(p[:4]) != sum {
		return
	}
	c.r.Discard(4)
	c.state().repeatedSums++
}

// dateGuard hands the compressed bytes to the decompressor one at a time (flate reads no
// further than it needs from an io.ByteReader) and ends the stream when the next bytes are
// the sentinel DATE's answer "111 YYYYMMDDhhmmss\r\n": the server never finished it.
type dateGuard struct {
	r     *bufio.Reader
	ended bool
}

func (g *dateGuard) ReadByte() (byte, error) {
	if g.ended {
		return 0, io.ErrUnexpectedEOF
	}
	if p, err := g.r.Peek(1); err == nil && p[0] == '1' {
		if q, err := g.r.Peek(20); err == nil && isDateLine(q) {
			g.ended = true
			return 0, io.ErrUnexpectedEOF
		}
	}
	return g.r.ReadByte()
}

func (g *dateGuard) Read(p []byte) (int, error) {
	for i := range p {
		b, err := g.ReadByte()
		if err != nil {
			if i > 0 {
				return i, nil
			}
			return 0, err
		}
		p[i] = b
	}
	return len(p), nil
}

// RepeatedSums: how many duplicate stream checksums were dropped on this connection.
func (c *Conn) RepeatedSums() int {
	if c.fast == nil {
		return 0
	}
	return c.fast.repeatedSums
}

// Abort closes the network connection immediately. It is safe to call from another
// goroutine while a read is in progress (the read then fails), e.g. to cancel a request
// that hangs on the server. The owner of the connection must still discard it.
func (c *Conn) Abort() {
	atomic.StoreInt32(&c.aborted, 1)
	c.conn.Close()
}

// Aborted reports whether Abort was called. A connection that was aborted - even after
// its last request had already completed - must not be reused.
func (c *Conn) Aborted() bool {
	return atomic.LoadInt32(&c.aborted) == 1
}

// CurrentGroup returns the group selected by the last successful Group call ("" if none).
func (c *Conn) CurrentGroup() string {
	if c.fast == nil {
		return ""
	}
	return c.fast.group
}

// Compressed reports whether compression was enabled on this connection (XFEATURE, or
// XZHDR / XZVER).
func (c *Conn) Compressed() bool {
	return c.fast != nil && (c.fast.compress || c.fast.xzhdr || c.fast.xzver)
}

// readLines reads a multi-line body (compressed if the status line says so) and calls fn
// for every line without CRLF and with dot-unstuffing. Returning ErrStop from fn skips the
// remaining lines but still consumes the body.
func (c *Conn) readLines(status string, fn func([]byte) error) error {
	if strings.Contains(strings.ToUpper(status), "COMPRESS=GZIP") {
		return c.readCompressedLines(fn)
	}
	return scanBody(c.r, fn)
}

// scanBody reads lines until the terminating "." line.
func scanBody(r *bufio.Reader, fn func([]byte) error) error {
	var cbErr error
	for {
		line, err := r.ReadSlice('\n')
		if err == bufio.ErrBufferFull { // very long line: assemble it
			buf := append([]byte(nil), line...)
			for err == bufio.ErrBufferFull {
				line, err = r.ReadSlice('\n')
				buf = append(buf, line...)
			}
			line = buf
		}
		if err != nil {
			if err == io.EOF && cbErr == nil {
				return nil // compressed bodies may end without the inner terminator
			}
			if cbErr != nil && err == io.EOF {
				return cbErr
			}
			return err
		}
		line = bytes.TrimRight(line, "\r\n")
		if len(line) == 1 && line[0] == '.' {
			if cbErr == errStopLines {
				return nil
			}
			return cbErr
		}
		if cbErr != nil {
			continue // consume the rest
		}
		if len(line) > 1 && line[0] == '.' && line[1] == '.' {
			line = line[1:]
		}
		cbErr = fn(line)
	}
}

// ErrCompressedTruncated: the server ended a compressed response before the compressed
// stream was complete (seen on the test provider for some ranges: the last lines are missing). The
// complete lines received so far have been delivered; the connection stays usable.
var ErrCompressedTruncated = errors.New("compressed response truncated by the server")

// streamGuard feeds the raw compressed bytes to the decompressor byte by byte (flate never
// reads ahead from an io.ByteReader) and reports the end of the response when the next
// bytes are the terminator ".\r\n" followed by a status line. Every compressed request is
// followed by a sentinel DATE command (see cmd), so a status line always follows.
type streamGuard struct {
	r     *bufio.Reader
	ended bool
}

func (g *streamGuard) atEnd() bool {
	b, err := g.r.Peek(7)
	if err != nil || b[0] != '.' || b[1] != '\r' || b[2] != '\n' {
		return false
	}
	return isDigit(b[3]) && isDigit(b[4]) && isDigit(b[5]) && b[6] == ' '
}

func isDigit(b byte) bool { return '0' <= b && b <= '9' }

func (g *streamGuard) ReadByte() (byte, error) {
	if g.ended || g.atEnd() {
		g.ended = true
		return 0, io.ErrUnexpectedEOF
	}
	return g.r.ReadByte()
}

func (g *streamGuard) Read(p []byte) (int, error) {
	for i := range p {
		b, err := g.ReadByte()
		if err != nil {
			if i > 0 {
				return i, nil
			}
			return 0, err
		}
		p[i] = b
	}
	return len(p), nil
}

func (c *Conn) readCompressedLines(fn func([]byte) error) error {
	if c.fast != nil && c.fast.terminator {
		return c.readTerminatedLines(fn)
	}
	if c.fast == nil || c.fast.sentinels == 0 {
		return ProtocolError("compressed response without sentinel")
	}
	g := &streamGuard{r: c.r}
	head, err := c.r.Peek(2) // gzip starts with 0x1f 0x8b, zlib with 0x78
	if err != nil {
		return err
	}
	var zr io.Reader
	if head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(g)
		if err != nil {
			return err
		}
		gz.Multistream(false)
		zr = gz
	} else {
		if zr, err = zlib.NewReader(g); err != nil {
			return err
		}
	}

	var cbErr error
	var pending []byte
	buf := make([]byte, 32*1024)
	innerEnd, truncated := false, false
	for !innerEnd {
		n, err := zr.Read(buf)
		pending = append(pending, buf[:n]...)
		for {
			i := bytes.IndexByte(pending, '\n')
			if i < 0 {
				break
			}
			line := bytes.TrimRight(pending[:i], "\r")
			pending = pending[i+1:]
			if len(line) == 1 && line[0] == '.' {
				innerEnd = true // the server compressed the terminator, too
				break
			}
			if cbErr != nil {
				continue
			}
			if len(line) > 1 && line[0] == '.' && line[1] == '.' {
				line = line[1:]
			}
			cbErr = fn(line)
		}
		if err == io.EOF {
			break // complete stream
		}
		if err != nil {
			if g.ended {
				truncated = !innerEnd // stream cut off; a partial last line is dropped
				break
			}
			return err
		}
	}
	// skip whatever is left of the compressed stream (flush marker, checksum), then ".\r\n"
	for !g.ended {
		if _, err := g.ReadByte(); err != nil && !g.ended {
			return err
		}
	}
	if _, err := c.r.Discard(3); err != nil {
		return err
	}
	if cbErr != nil && cbErr != errStopLines {
		return cbErr
	}
	if truncated {
		return ErrCompressedTruncated
	}
	return nil
}

// OverviewLines streams the overview lines of articles begin..end to fn (compressed if
// enabled). Lines are passed raw (tab separated); see ParseOverviewLine. If the server
// truncates a compressed answer, the rest is requested again from the last article seen.
func (c *Conn) OverviewLines(begin, end int, fn func(line []byte) error) error {
	return c.withContinuation(begin, end, func(a, b int, seen func(int)) error {
		return c.overviewOnce(a, b, func(line []byte) error {
			if n, ok := leadingNumber(line); ok {
				seen(n)
			}
			return fn(line)
		})
	})
}

func (c *Conn) overviewOnce(begin, end int, fn func(line []byte) error) error {
	st := c.state()
	if c.xzOver() {
		code, _, err := c.cmd(224, "XZVER %d-%d", begin, end)
		if err != nil {
			if code == 423 || code == 420 {
				return nil
			}
			return err
		}
		return c.readXZLines(fn)
	}
	if !st.noOver {
		code, status, err := c.cmd(224, "OVER %d-%d", begin, end)
		if err == nil {
			return c.readLines(status, fn)
		}
		if code != 500 && code != 400 {
			if code == 423 || code == 420 {
				return nil // no articles in range
			}
			return err
		}
		st.noOver = true
	}
	code, status, err := c.cmd(224, "XOVER %d-%d", begin, end)
	if err != nil {
		if code == 423 || code == 420 {
			return nil
		}
		return err
	}
	return c.readLines(status, fn)
}

// withContinuation runs a ranged request and, if the server truncated its compressed
// answer, requests the remainder after the last article seen (up to 8 times). A cut answer
// without a single line is asked for again in two halves (twice at most): the server cuts
// by answer size, so the same range would be cut the same way again.
func (c *Conn) withContinuation(begin, end int, run func(a, b int, seen func(int)) error) error {
	return c.continueRange(begin, end, run, 2)
}

func (c *Conn) continueRange(begin, end int, run func(a, b int, seen func(int)) error, splits int) error {
	a := begin
	for attempt := 0; ; attempt++ {
		last := -1
		err := run(a, end, func(n int) {
			if n > last {
				last = n
			}
		})
		if err != ErrCompressedTruncated {
			return err
		}
		switch {
		case last >= end:
			return nil // every article came, only the end of the answer was lost
		case last >= a && attempt < 8:
			a = last + 1
		case last < a && splits > 0 && end > a:
			mid := a + (end-a)/2
			if err := c.continueRange(a, mid, run, splits-1); err != nil {
				return err
			}
			return c.continueRange(mid+1, end, run, splits-1)
		default:
			return err // no progress: give up
		}
	}
}

func leadingNumber(line []byte) (int, bool) {
	n, i := 0, 0
	for ; i < len(line) && isDigit(line[i]); i++ {
		n = n*10 + int(line[i]-'0')
	}
	return n, i > 0
}

// HeaderLines streams one header field (e.g. "Subject", "Date", "From") of articles
// begin..end to fn as (article number, value). Uses XHDR, compressed if enabled.
func (c *Conn) HeaderLines(header string, begin, end int, fn func(number int, value []byte) error) error {
	return c.withContinuation(begin, end, func(a, b int, seen func(int)) error {
		return c.headerOnce(header, a, b, func(n int, v []byte) error {
			seen(n)
			return fn(n, v)
		})
	})
}

func (c *Conn) headerOnce(header string, begin, end int, fn func(number int, value []byte) error) error {
	verb := c.hdrVerb()
	code, status, err := c.cmd(221, "%s %s %d-%d", verb, header, begin, end)
	if err != nil {
		if code == 423 || code == 420 {
			return nil
		}
		return err
	}
	read := c.readLines
	if verb == "XZHDR" {
		read = func(_ string, fn func([]byte) error) error { return c.readXZLines(fn) }
	}
	return read(status, func(line []byte) error {
		sp := bytes.IndexByte(line, ' ')
		if sp <= 0 {
			return nil
		}
		n, err := strconv.Atoi(string(line[:sp]))
		if err != nil {
			return nil
		}
		return fn(n, line[sp+1:])
	})
}

// String form for debugging.
func (s *fastState) String() string {
	return fmt.Sprintf("compress=%v noOver=%v xzhdr=%v xzver=%v", s.compress, s.noOver, s.xzhdr, s.xzver)
}

// ParseDate parses an RFC 5322 date as found in Date headers.
func ParseDate(date string) (time.Time, error) {
	return parseDate(strings.TrimSpace(date))
}

// readStatus reads one response status line (like cmd, without sending anything).
func (c *Conn) readStatus() (code uint, line string, err error) {
	line, err = c.r.ReadString('\n')
	if err != nil {
		return 0, "", err
	}
	line = strings.TrimSpace(line)
	if len(line) < 4 || line[3] != ' ' {
		return 0, "", ProtocolError("short response: " + line)
	}
	i, err := strconv.ParseUint(line[0:3], 10, 0)
	if err != nil {
		return 0, "", ProtocolError("invalid response code: " + line)
	}
	code = uint(i)
	line = line[4:]
	c.state().lastStatus = line
	return code, line, nil
}

// HeaderLinesPipelined sends one XHDR per range at once (pipelining, RFC 3977 3.5) and
// then reads the answers in order; fn gets the range index with every line. This hides
// the server's per-request latency without opening more connections.
// A server error for one range is returned after all answers have been read, so the
// connection stays in sync.
func (c *Conn) HeaderLinesPipelined(header string, ranges [][2]int, fn func(rangeIndex, number int, value []byte) error) error {
	if c.Aborted() {
		return ProtocolError("connection aborted")
	}
	if c.br != nil {
		if err := c.br.discard(); err != nil {
			return err
		}
		c.br = nil
	}
	if err := c.consumeSentinels(); err != nil {
		return err
	}
	if err := checkCommand(header); err != nil {
		return err
	}
	verb := c.hdrVerb()
	xz := verb == "XZHDR"
	// XZ and TERMINATOR: one DATE per request, so a stream the server never finishes is
	// recognised at once (xz.go, readTerminatedLines); plain GZIP: one after the batch
	perReq := xz || c.CompressionTerminator()
	var b strings.Builder
	for _, r := range ranges {
		fmt.Fprintf(&b, "%s %s %d-%d\r\n", verb, header, r[0], r[1])
		if perReq {
			b.WriteString(c.sentinelSuffix(verb + " "))
		}
	}
	if !perReq {
		b.WriteString(c.sentinelSuffix("XHDR ")) // one sentinel after the batch is enough
	}
	if _, err := io.WriteString(c.conn, b.String()); err != nil {
		return err
	}
	var firstErr error
	type cont struct{ index, from, to int }
	var truncated []cont
	for i := range ranges {
		code, status, err := c.readStatus()
		if err != nil {
			return err // stream broken: the connection must be discarded
		}
		if code != 221 {
			if code != 420 && code != 423 && firstErr == nil {
				firstErr = Error{code, status}
			}
			if perReq {
				if err := c.readSentinel(); err != nil {
					return err
				}
			}
			continue
		}
		idx := i
		last := -1
		read := c.readLines
		if xz {
			read = func(_ string, fn func([]byte) error) error { return c.readXZLines(fn) }
		}
		pending := c.state().sentinels
		err = read(status, func(line []byte) error {
			sp := bytes.IndexByte(line, ' ')
			if sp <= 0 {
				return nil
			}
			n, err := strconv.Atoi(string(line[:sp]))
			if err != nil {
				return nil
			}
			if n > last {
				last = n
			}
			return fn(idx, n, line[sp+1:])
		})
		// readYEnc consumes the DATE itself when the server cut a line in the middle
		if perReq && (err == nil || err == ErrCompressedTruncated) && c.fast.sentinels == pending {
			if serr := c.readSentinel(); serr != nil {
				return serr
			}
		}
		if err == ErrCompressedTruncated {
			from := ranges[i][0]
			if last >= from {
				from = last + 1
			}
			switch to := ranges[i][1]; {
			case from > to:
			case last < ranges[i][0] && from < to:
				// not a single line: the server cuts by answer size, so the same range
				// would be cut again; ask for it in two halves right away
				mid := from + (to-from)/2
				truncated = append(truncated, cont{i, from, mid}, cont{i, mid + 1, to})
			default:
				truncated = append(truncated, cont{i, from, to})
			}
			continue
		}
		if err != nil {
			return err
		}
	}
	for _, t := range truncated { // the stream is in sync again: fetch the missing tails
		idx := t.index
		if err := c.HeaderLines(header, t.from, t.to, func(n int, v []byte) error {
			return fn(idx, n, v)
		}); err != nil {
			return err
		}
	}
	return firstErr
}
