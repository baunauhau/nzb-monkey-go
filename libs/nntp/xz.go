package nntp

// XZHDR and XZVER: compressed variants of XHDR and XOVER that some servers offer instead
// of XFEATURE COMPRESS GZIP. They were never standardised; two formats exist:
//
//   - zlib (Diablo style): a zlib stream holding the lines and the final ".\r\n", as with
//     XFEATURE COMPRESS GZIP TERMINATOR. Read by readTerminatedLines.
//   - yEnc (documented by Astraweb): the lines as raw deflate, yEnc encoded between an
//     "=ybegin" and an "=yend" line (with the CRC of the deflate bytes), then the plain
//     ".". Read by readYEnc.
//
// They are used only when the server refuses XFEATURE COMPRESS GZIP and lists them in
// CAPABILITIES. Every XZ request is followed by its own DATE (also when pipelined), so an
// answer the server never finishes is recognised at once: DATE's answer arrives instead of
// the rest. The rest is then requested again (withContinuation).

import (
	"bufio"
	"bytes"
	"compress/flate"
	"hash/crc32"
	"strconv"
	"strings"
)

// enableXZ asks CAPABILITIES whether XZHDR and XZVER are offered.
func (c *Conn) enableXZ() bool {
	code, _, err := c.cmd(101, "CAPABILITIES")
	if err != nil || code != 101 {
		return false
	}
	st := c.state()
	_ = scanBody(c.r, func(line []byte) error {
		switch strings.ToUpper(strings.Fields(string(line) + " ")[0]) {
		case "XZHDR":
			st.xzhdr = true
		case "XZVER":
			st.xzver = true
		}
		return nil
	})
	return st.xzhdr || st.xzver
}

// xz reports whether cmd is an XZ request (it gets a DATE of its own).
func isXZ(cmd string) bool {
	u := strings.ToUpper(cmd)
	return strings.HasPrefix(u, "XZHDR ") || strings.HasPrefix(u, "XZVER ")
}

// readXZLines reads the body of an XZHDR or XZVER answer in either format.
func (c *Conn) readXZLines(fn func([]byte) error) error {
	head, err := c.r.Peek(2)
	if err != nil {
		return err
	}
	switch {
	case string(head) == "=y":
		return c.readYEnc(fn)
	case head[0] == 0x78 || head[0] == 0x1f && head[1] == 0x8b:
		return c.readTerminatedLines(fn)
	}
	return scanBody(c.r, fn) // a server that answers plain after all
}

// readSentinel reads the answer of the DATE sent after one XZ request.
func (c *Conn) readSentinel() error {
	if c.fast == nil || c.fast.sentinels == 0 {
		return nil
	}
	line, err := c.r.ReadString('\n')
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "111") {
		return ProtocolError("unexpected answer instead of sentinel DATE: " + strings.TrimSpace(line))
	}
	c.fast.sentinels--
	return nil
}

// isDateLine: p (20 bytes) is the answer to DATE, "111 YYYYMMDDhhmmss\r\n".
func isDateLine(p []byte) bool {
	if len(p) != 20 || string(p[:4]) != "111 " || p[18] != '\r' || p[19] != '\n' {
		return false
	}
	for _, b := range p[4:18] {
		if !isDigit(b) {
			return false
		}
	}
	return true
}

// readRawLine returns the next line without "\r\n" (long lines assembled; valid until the
// next read).
func readRawLine(r *bufio.Reader) ([]byte, error) {
	line, err := r.ReadSlice('\n')
	if err == bufio.ErrBufferFull {
		buf := append([]byte(nil), line...)
		for err == bufio.ErrBufferFull {
			line, err = r.ReadSlice('\n')
			buf = append(buf, line...)
		}
		line = buf
	}
	if err != nil {
		return nil, err
	}
	return bytes.TrimRight(line, "\r\n"), nil
}

// readYEnc reads an answer in the yEnc format and passes each decompressed line to fn.
// A server may split a large answer into several blocks ("=ybegin" .. "=yend", each its
// own deflate stream with its own CRC; seen: one block per 10,000 articles), then ".".
// An answer the server never finished (DATE's answer arrives before "=yend") gives
// ErrCompressedTruncated after the complete lines decoded so far; DATE's answer is left for
// readSentinel. A block whose CRC or size does not match also gives ErrCompressedTruncated:
// nothing from it or a later block is delivered, the rest of the answer is still read.
func (c *Conn) readYEnc(fn func([]byte) error) error {
	var cbErr error
	damaged := false
	deliver := func(raw []byte) {
		br := bufio.NewReaderSize(flate.NewReader(bytes.NewReader(raw)), 64*1024)
		for {
			line, err := br.ReadSlice('\n')
			if err == bufio.ErrBufferFull {
				buf := append([]byte(nil), line...)
				for err == bufio.ErrBufferFull {
					line, err = br.ReadSlice('\n')
					buf = append(buf, line...)
				}
				line = buf
			}
			if err != nil {
				return // end of the stream (the "." is outside it), or where it was cut
			}
			line = bytes.TrimRight(line, "\r\n")
			if len(line) == 1 && line[0] == '.' {
				return // some servers put the terminator inside as well
			}
			if len(line) > 1 && line[0] == '.' && line[1] == '.' {
				line = line[1:]
			}
			if cbErr == nil {
				cbErr = fn(line)
			}
		}
	}
	result := func(cut bool) error {
		if cbErr != nil && cbErr != errStopLines {
			return cbErr
		}
		if cut || damaged {
			return ErrCompressedTruncated
		}
		return nil
	}
	for {
		if p, _ := c.r.Peek(20); isDateLine(p) {
			return result(true) // cut between blocks
		}
		line, err := readRawLine(c.r)
		if err != nil {
			return err
		}
		if len(line) == 1 && line[0] == '.' {
			return result(false)
		}
		if !bytes.HasPrefix(line, []byte("=ybegin")) {
			if len(line) > 40 {
				line = line[:40]
			}
			return ProtocolError("yEnc answer: expected =ybegin, got " + strconv.Quote(string(line)))
		}
		// one block
		var raw []byte
		cut := false
		size, crc, haveCRC := -1, uint32(0), false
		for {
			if p, _ := c.r.Peek(20); isDateLine(p) {
				cut = true
				break
			}
			line, err := readRawLine(c.r)
			if err != nil {
				return err
			}
			if n := len(line) - 18; n >= 0 && isDateLine(append(line[n:len(line):len(line)], '\r', '\n')) {
				// cut in the middle of a line: DATE's answer follows the partial line directly
				if c.fast != nil && c.fast.sentinels > 0 {
					c.fast.sentinels-- // consumed here
				}
				raw = yDecode(raw, line[:n])
				cut = true
				break
			}
			if bytes.HasPrefix(line, []byte("=ypart")) {
				continue
			}
			if bytes.HasPrefix(line, []byte("=yend")) {
				size, crc, haveCRC = yEndFields(line)
				break
			}
			if len(line) > 1 && line[0] == '.' && line[1] == '.' {
				line = line[1:] // NNTP dot stuffing
			}
			raw = yDecode(raw, line)
		}
		if !cut && (size >= 0 && size != len(raw) || haveCRC && crc32.ChecksumIEEE(raw) != crc) {
			damaged = true // asked for again from the last line delivered
		}
		if !damaged {
			deliver(raw)
		}
		if cut {
			return result(true)
		}
	}
}

// yDecode appends the yEnc decoding of one line to dst.
func yDecode(dst, line []byte) []byte {
	for i := 0; i < len(line); i++ {
		b := line[i]
		if b == '=' && i+1 < len(line) {
			i++
			b = line[i] - 64
		}
		dst = append(dst, b-42)
	}
	return dst
}

// yEndFields reads size= and crc32= (or pcrc32=) of an "=yend" line.
func yEndFields(line []byte) (size int, crc uint32, haveCRC bool) {
	size = -1
	for _, f := range strings.Fields(string(line)) {
		k, v, _ := strings.Cut(f, "=")
		switch k {
		case "size":
			if n, err := strconv.Atoi(v); err == nil {
				size = n
			}
		case "crc32", "pcrc32":
			if n, err := strconv.ParseUint(v, 16, 32); err == nil {
				crc, haveCRC = uint32(n), true
			}
		}
	}
	return size, crc, haveCRC
}
