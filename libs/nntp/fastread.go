package nntp

// Fast, bandwidth-saving reads for header scans:
//
//   - XFEATURE COMPRESS GZIP: many providers (e.g. Giganews) compress multi-line
//     XOVER/XHDR/LIST responses with zlib/gzip when this is enabled. The status line then
//     ends with "[COMPRESS=GZIP]" and the body is a compressed stream followed by ".\r\n".
//     Measured on the test provider: XHDR Subject for 20,000 articles 0.64 s instead of 7.85 s.
//   - XHDR <header> instead of XOVER when only one field is needed (~80 instead of ~270
//     bytes per article for the Subject).
//   - OVER is tried once per connection; servers that reject it (the test provider answers 400)
//     get XOVER directly afterwards, saving a round trip per request.

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
)

// compression state per connection (kept outside Conn to keep the original struct unchanged)
type fastState struct {
	compress bool
	noOver   bool
	group    string // currently selected group (set by Group)
	// status text of the last command; a compressed body is announced there
	lastStatus string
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
	if _, _, err := c.cmd(290, "XFEATURE COMPRESS GZIP"); err != nil {
		return false
	}
	c.state().compress = true
	return true
}

// Abort closes the network connection immediately. It is safe to call from another
// goroutine while a read is in progress (the read then fails), e.g. to cancel a request
// that hangs on the server. The owner of the connection must still discard it.
func (c *Conn) Abort() {
	c.conn.Close()
}

// CurrentGroup returns the group selected by the last successful Group call ("" if none).
func (c *Conn) CurrentGroup() string {
	if c.fast == nil {
		return ""
	}
	return c.fast.group
}

// Compressed reports whether compression was enabled on this connection.
func (c *Conn) Compressed() bool {
	return c.fast != nil && c.fast.compress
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

func (c *Conn) readCompressedLines(fn func([]byte) error) error {
	// gzip starts with 0x1f 0x8b, zlib with 0x78
	head, err := c.r.Peek(2)
	if err != nil {
		return err
	}
	var zr io.ReadCloser
	if head[0] == 0x1f && head[1] == 0x8b {
		gz, err := gzip.NewReader(c.r)
		if err != nil {
			return err
		}
		gz.Multistream(false) // stop exactly at the end of this stream
		zr = gz
	} else {
		if zr, err = zlib.NewReader(c.r); err != nil {
			return err
		}
	}
	dr := bufio.NewReaderSize(zr, 256*1024)
	cbErr := scanBody(dr, fn)
	// drain to the end of the compressed stream (checksum), then the outer ".\r\n"
	if _, err := io.Copy(io.Discard, dr); err != nil {
		return err
	}
	zr.Close()
	term, err := c.r.ReadString('\n')
	if err != nil {
		return err
	}
	if strings.TrimSpace(term) != "." {
		return ProtocolError("missing terminator after compressed body: " + term)
	}
	if cbErr == errStopLines {
		return nil
	}
	return cbErr
}

// OverviewLines streams the overview lines of articles begin..end to fn (compressed if
// enabled). Lines are passed raw (tab separated); see ParseOverviewLine.
func (c *Conn) OverviewLines(begin, end int, fn func(line []byte) error) error {
	st := c.state()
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

// HeaderLines streams one header field (e.g. "Subject", "Date", "From") of articles
// begin..end to fn as (article number, value). Uses XHDR, compressed if enabled.
func (c *Conn) HeaderLines(header string, begin, end int, fn func(number int, value []byte) error) error {
	code, status, err := c.cmd(221, "XHDR %s %d-%d", header, begin, end)
	if err != nil {
		if code == 423 || code == 420 {
			return nil
		}
		return err
	}
	return c.readLines(status, func(line []byte) error {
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
	return fmt.Sprintf("compress=%v noOver=%v", s.compress, s.noOver)
}
