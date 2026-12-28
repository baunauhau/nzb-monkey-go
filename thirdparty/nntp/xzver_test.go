package nntp

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"errors"
	"fmt"
	"hash/adler32"
	"hash/crc32"
	"io"
	"strings"
	"testing"
)

const xzverTestDateResponse = "111 20261222120000\r\n"

func xzverTestConn(t *testing.T, response []byte) (*Conn, *bytes.Buffer) {
	t.Helper()
	var commands bytes.Buffer
	conn := &Conn{
		conn: faker{Writer: &commands},
		r:    bufio.NewReader(bytes.NewReader(response)),
	}
	return conn, &commands
}

func deflateForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w, err := flate.NewWriter(&out, flate.DefaultCompression)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func zlibForTest(t *testing.T, data []byte) []byte {
	t.Helper()
	var out bytes.Buffer
	w := zlib.NewWriter(&out)
	if _, err := w.Write(data); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	return out.Bytes()
}

func yencForTest(data []byte) []byte {
	var out bytes.Buffer
	line := make([]byte, 0, 128)
	flush := func() {
		if len(line) == 0 {
			return
		}
		out.Write(line)
		out.WriteString("\r\n")
		line = line[:0]
	}
	for _, b := range data {
		c := b + 42
		if c == 0 || c == '\t' || c == '\n' || c == '\r' || c == '=' || c == '.' {
			line = append(line, '=')
			c += 64
		}
		line = append(line, c)
		if len(line) >= 128 {
			flush()
		}
	}
	flush()
	return out.Bytes()
}

func yencResponse(payload []byte, crc uint32) []byte {
	var out bytes.Buffer
	out.WriteString("224 compressed data follows\r\n")
	out.WriteString("=ybegin line=128 size=-1\r\n")
	out.Write(yencForTest(payload))
	fmt.Fprintf(&out, "=yend crc=%08x\r\n", crc)
	out.WriteString(".\r\n")
	return out.Bytes()
}

func readXZVEROverview(t *testing.T, conn *Conn) (string, error) {
	t.Helper()
	reader, err := conn.OverviewReaderCompressed(1, 2)
	if err != nil {
		return "", err
	}
	data, err := io.ReadAll(reader)
	return string(data), err
}

func TestOverviewReaderCompressedWireFormats(t *testing.T) {
	payload := "1\ttest subject one\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n" +
		"2\ttest subject two\tposter@example.org\t22 Dec 2026 12:01:00 +0000\t<2@example.org>\t\t456\t20\r\n"

	tests := []struct {
		name     string
		response func(t *testing.T) []byte
	}{
		{
			name: "yenc raw deflate plaintext terminator",
			response: func(t *testing.T) []byte {
				compressed := deflateForTest(t, []byte(payload))
				return yencResponse(compressed, crc32.ChecksumIEEE(compressed))
			},
		},
		{
			name: "diablo binary zlib embedded terminator",
			response: func(t *testing.T) []byte {
				return append([]byte("224 compressed data follows\r\n"), zlibForTest(t, []byte(payload+".\r\n"))...)
			},
		},
		{
			name: "binary zlib plaintext terminator",
			response: func(t *testing.T) []byte {
				response := append([]byte("224 compressed data follows\r\n"), zlibForTest(t, []byte(payload))...)
				return append(response, ".\r\n"...)
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := append(tt.response(t), xzverTestDateResponse+xzverTestDateResponse...)
			conn, commands := xzverTestConn(t, response)
			got, err := readXZVEROverview(t, conn)
			if err != nil {
				t.Fatalf("reading compressed overview: %v", err)
			}
			if want := payload + ".\r\n"; got != want {
				t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
			}
			if _, err := conn.Date(); err != nil {
				t.Fatalf("connection is not synchronized after compressed response: %v", err)
			}
			if !strings.Contains(commands.String(), "XZVER 1-2\r\nDATE\r\n") {
				t.Fatalf("unexpected commands sent: %q", commands.String())
			}
		})
	}
}

func TestOverviewReaderCompressedEmptyResponse(t *testing.T) {
	tests := []struct {
		name     string
		response func(t *testing.T) []byte
	}{
		{
			name: "yenc raw deflate",
			response: func(t *testing.T) []byte {
				compressed := deflateForTest(t, nil)
				return yencResponse(compressed, crc32.ChecksumIEEE(compressed))
			},
		},
		{
			name: "binary zlib plaintext terminator",
			response: func(t *testing.T) []byte {
				response := append([]byte("224 compressed data follows\r\n"), zlibForTest(t, nil)...)
				return append(response, ".\r\n"...)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := append(tt.response(t), xzverTestDateResponse+xzverTestDateResponse...)
			conn, _ := xzverTestConn(t, response)
			got, err := readXZVEROverview(t, conn)
			if err != nil {
				t.Fatalf("reading empty compressed overview: %v", err)
			}
			if got != ".\r\n" {
				t.Fatalf("wrong empty response %q", got)
			}
			if _, err := conn.Date(); err != nil {
				t.Fatalf("connection is not synchronized after compressed response: %v", err)
			}
		})
	}
}

func TestOverviewReaderCompressedYEncRawDeflateZlibLookingPrefix(t *testing.T) {
	// This is a valid raw deflate stream consisting of a non-final stored
	// block followed by a final empty stored block. Its first two bytes also
	// satisfy all zlib header checks, so header sniffing would misdecode it.
	payload := []byte("aaaaaaaaaaaaaaaaaaaaaaaaaaa\r\n")
	compressed := append([]byte{0x08, 0x1d, 0x00, 0xe2, 0xff}, payload...)
	compressed = append(compressed, 0x01, 0x00, 0x00, 0xff, 0xff)
	response := append(yencResponse(compressed, crc32.ChecksumIEEE(compressed)), xzverTestDateResponse+xzverTestDateResponse...)
	conn, _ := xzverTestConn(t, response)
	got, err := readXZVEROverview(t, conn)
	if err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if want := string(payload) + ".\r\n"; got != want {
		t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection is not synchronized after compressed response: %v", err)
	}
}

func TestOverviewReaderCompressedFinalLineWithoutCRLF(t *testing.T) {
	payload := "1\ttest subject one\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n" +
		"2\ttest subject two\tposter@example.org\t22 Dec 2026 12:01:00 +0000\t<2@example.org>\t\t456\t20"
	compressed := deflateForTest(t, []byte(payload))
	response := append(yencResponse(compressed, crc32.ChecksumIEEE(compressed)), xzverTestDateResponse+xzverTestDateResponse...)
	conn, _ := xzverTestConn(t, response)
	got, err := readXZVEROverview(t, conn)
	if err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if want := payload + "\r\n.\r\n"; got != want {
		t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection is not synchronized after compressed response: %v", err)
	}
}

func TestDecodeYEncTransportLineUnstuffsLeadingDot(t *testing.T) {
	// After NNTP dot-unstuffing, the initial dot decodes to byte 4 and the
	// second byte decodes to 160.
	decoded, err := decodeYEncTransportLine([]byte("..\xca"))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(decoded, []byte{4, 160}) {
		t.Fatalf("wrong decoded bytes: %v", decoded)
	}
}

func TestOverviewReaderCompressedYEncCRCError(t *testing.T) {
	payload := []byte("1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n")
	compressed := deflateForTest(t, payload)
	conn, _ := xzverTestConn(t, yencResponse(compressed, crc32.ChecksumIEEE(compressed)^1))
	_, err := readXZVEROverview(t, conn)
	if err == nil || !strings.Contains(err.Error(), "CRC mismatch") {
		t.Fatalf("expected yEnc CRC mismatch, got %v", err)
	}
}

func TestOverviewReaderCompressedRejectsTruncatedRawStream(t *testing.T) {
	payload := []byte("1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n.\r\n")
	compressed := zlibForTest(t, payload)
	response := append([]byte("224 compressed data follows\r\n"), compressed[:len(compressed)/2]...)
	conn, _ := xzverTestConn(t, response)
	_, err := readXZVEROverview(t, conn)
	if err == nil {
		t.Fatal("expected truncated compressed stream error")
	}
}

func TestOverviewReaderCompressedRejectsInvalidRawStream(t *testing.T) {
	conn, _ := xzverTestConn(t, []byte("224 compressed data follows\r\nnot a zlib stream\r\n"))
	if _, err := conn.OverviewReaderCompressed(1, 2); err == nil {
		t.Fatal("expected invalid compressed stream error")
	}
}

// long answers arrive as several independent yEnc blocks, each with its own
// =ybegin header, deflate stream and CRC; only the last block is followed
// by the plaintext terminator
func yencMultiBlockResponse(t *testing.T, payloads [][]byte) []byte {
	t.Helper()
	var out bytes.Buffer
	out.WriteString("224 compressed data follows\r\n")
	for _, payload := range payloads {
		out.WriteString("=ybegin line=128 size=-1\r\n")
		out.Write(yencForTest(payload))
		fmt.Fprintf(&out, "=yend crc=%08x\r\n", crc32.ChecksumIEEE(payload))
	}
	out.WriteString(".\r\n")
	return out.Bytes()
}

func TestOverviewReaderCompressedYEncMultiBlock(t *testing.T) {
	row1 := "1\ttest subject one\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n"
	row2 := "2\ttest subject two\tposter@example.org\t22 Dec 2026 12:01:00 +0000\t<2@example.org>\t\t456\t20\r\n"
	row3 := "3\ttest subject three\tposter@example.org\t22 Dec 2026 12:02:00 +0000\t<3@example.org>\t\t789\t30\r\n"
	payload := row1 + row2 + row3

	tests := []struct {
		name   string
		blocks [][]byte
	}{
		{
			name: "two blocks row aligned",
			blocks: [][]byte{
				deflateForTest(t, []byte(row1+row2)),
				deflateForTest(t, []byte(row3)),
			},
		},
		{
			name: "three blocks",
			blocks: [][]byte{
				deflateForTest(t, []byte(row1)),
				deflateForTest(t, []byte(row2)),
				deflateForTest(t, []byte(row3)),
			},
		},
		{
			name: "row split across blocks",
			blocks: [][]byte{
				deflateForTest(t, []byte(row1+row2[:len(row2)/2])),
				deflateForTest(t, []byte(row2[len(row2)/2:]+row3)),
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := append(yencMultiBlockResponse(t, tt.blocks), xzverTestDateResponse+xzverTestDateResponse...)
			conn, _ := xzverTestConn(t, response)
			got, err := readXZVEROverview(t, conn)
			if err != nil {
				t.Fatalf("reading multi-block compressed overview: %v", err)
			}
			if want := payload + ".\r\n"; got != want {
				t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
			}
			if _, err := conn.Date(); err != nil {
				t.Fatalf("connection is not synchronized after multi-block response: %v", err)
			}
		})
	}
}

// the CRC of each block must be validated individually
func TestOverviewReaderCompressedYEncMultiBlockCRCError(t *testing.T) {
	row := "1\tsubject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n"
	good := deflateForTest(t, []byte(row))

	var out bytes.Buffer
	out.WriteString("224 compressed data follows\r\n")
	out.WriteString("=ybegin line=128 size=-1\r\n")
	out.Write(yencForTest(good))
	fmt.Fprintf(&out, "=yend crc=%08x\r\n", crc32.ChecksumIEEE(good))
	out.WriteString("=ybegin line=128 size=-1\r\n")
	out.Write(yencForTest(good))
	out.WriteString("=yend crc=deadbeef\r\n")
	out.WriteString(".\r\n")

	conn, _ := xzverTestConn(t, out.Bytes())
	reader, err := conn.OverviewReaderCompressed(1, 2)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if _, err := io.ReadAll(reader); err == nil {
		t.Fatal("expected a CRC error for the corrupted second block")
	}
}

// TestXzverRepeatedChecksumDropped: a server that appends a second copy of the
// zlib stream's Adler-32 checksum (seen in the wild, 2026-12) must not break
// the synchronization of the connection: the copy is dropped before the next
// status line is read.
func TestXzverRepeatedChecksumDropped(t *testing.T) {
	payload := "1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n"
	compressed := zlibForTest(t, []byte(payload+".\r\n"))

	response := append([]byte("224 compressed data follows\r\n"), compressed...)
	response = append(response, adler32Of(t, payload+".\r\n")...)
	response = append(response, xzverTestDateResponse+xzverTestDateResponse...)

	conn, _ := xzverTestConn(t, response)
	got, err := readXZVEROverview(t, conn)
	if err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if want := payload + ".\r\n"; got != want {
		t.Fatalf("wrong overview data\ngot:  %q\nwant: %q", got, want)
	}
	// the checksum copy stands before the pipelined DATE answer and is
	// dropped while it is read, so conn.lastSum is already consumed here:
	// the synchronization check below is what verifies the drop
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection broken by repeated checksum: %v", err)
	}
}

// TestXzverNoChecksumDroppedWithoutRepeat: without a repeated checksum the
// bytes of the next answer must stay untouched.
func TestXzverNoChecksumDroppedWithoutRepeat(t *testing.T) {
	payload := "1\ttest subject\tposter@example.org\t22 Dec 2026 12:00:00 +0000\t<1@example.org>\t\t123\t10\r\n"
	compressed := zlibForTest(t, []byte(payload+".\r\n"))

	response := append([]byte("224 compressed data follows\r\n"), compressed...)
	response = append(response, xzverTestDateResponse+xzverTestDateResponse...)

	conn, _ := xzverTestConn(t, response)
	if _, err := readXZVEROverview(t, conn); err != nil {
		t.Fatalf("reading compressed overview: %v", err)
	}
	if _, err := conn.Date(); err != nil {
		t.Fatalf("connection broken without repeated checksum: %v", err)
	}
}

func adler32Of(t *testing.T, data string) []byte {
	t.Helper()
	sum := adler32.Checksum([]byte(data))
	return []byte{byte(sum >> 24), byte(sum >> 16), byte(sum >> 8), byte(sum)}
}

// TestBadCommandNotSent: a command argument with a line break in it (a group
// name from a crafted link, say) must never reach the wire: the rest of the
// line would arrive as a command of its own over the logged-in connection.
func TestBadCommandNotSent(t *testing.T) {
	conn, commands := xzverTestConn(t, nil)
	if _, _, _, err := conn.Group("a.b\r\nQUIT"); !errors.Is(err, ErrBadCommand) {
		t.Fatalf("want ErrBadCommand, got %v", err)
	}
	if commands.Len() != 0 {
		t.Fatalf("the refused command reached the wire: %q", commands.String())
	}
	if _, _, _, err := conn.Group("a.b\x00POST"); !errors.Is(err, ErrBadCommand) {
		t.Fatalf("want ErrBadCommand for NUL, got %v", err)
	}
	if commands.Len() != 0 {
		t.Fatalf("the refused command reached the wire: %q", commands.String())
	}
}
