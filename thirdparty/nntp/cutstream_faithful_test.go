package nntp

// The 4,096-byte fault as the provider shows it (see fence.go), unlike cutServer in
// cutstream_test.go, which cuts the first N answers at half their bytes:
//
//   - an answer is cut if and only if its uncompressed size (incl. ".\r\n", TERMINATOR
//     mode) is an exact multiple of 4,096 bytes, so asking for the same range again is
//     cut again;
//   - what arrives is what the deflater had emitted before the last 4,096 input bytes,
//     never flushed or finished: for small answers often only the zlib header.

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"fmt"
	"net"
	"strings"
	"testing"
)

const faithfulArticles = 200000

// faithfulLine gives lines of varying length, so ranges of every size exist.
func faithfulLine(i int, overview bool) string {
	subject := fmt.Sprintf("subject %d %s", i, strings.Repeat("x", (i*7919)%180))
	if overview {
		return fmt.Sprintf("%d\t%s\tposter\tdate\t<id%d>\t\t100\t1\r\n", i, subject, i)
	}
	return fmt.Sprintf("%d %s\r\n", i, subject)
}

func faithfulAnswer(a, b int, overview bool) []byte {
	var body bytes.Buffer
	for i := a; i <= b && i <= faithfulArticles; i++ {
		body.WriteString(faithfulLine(i, overview))
	}
	body.WriteString(".\r\n")
	return body.Bytes()
}

// faithfulCompress returns the answer as the provider sends it and counts the cuts.
func faithfulCompress(in []byte, cuts *int) []byte {
	var buf bytes.Buffer
	w, _ := zlib.NewWriterLevel(&buf, zlib.BestSpeed) // header 78 01, as the provider
	if len(in)%4096 == 0 {
		*cuts++
		w.Write(in[:len(in)-4096]) // never flushed, never closed
		return buf.Bytes()
	}
	w.Write(in)
	w.Close()
	return buf.Bytes()
}

type faithfulServer struct {
	cuts     int
	commands []string
}

func (s *faithfulServer) serve(srv net.Conn) {
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd := strings.TrimSpace(line)
		s.commands = append(s.commands, cmd)
		f := strings.Fields(cmd)
		switch {
		case cmd == "XFEATURE COMPRESS GZIP TERMINATOR":
			fmt.Fprint(srv, "290 ok\r\n")
		case f[0] == "XHDR" || f[0] == "XOVER" || f[0] == "XZVER":
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			status := map[string]string{
				"XHDR":  "221 data follows [COMPRESS=GZIP]",
				"XOVER": "224 data follows [COMPRESS=GZIP]",
				"XZVER": "224 compressed data follows",
			}[f[0]]
			fmt.Fprintf(srv, "%s\r\n", status)
			srv.Write(faithfulCompress(faithfulAnswer(a, b, f[0] != "XHDR"), &s.cuts))
		case cmd == "DATE":
			fmt.Fprint(srv, "111 20261205010203\r\n")
		default:
			fmt.Fprint(srv, "500 what\r\n")
		}
	}
}

func faithfulConn(t *testing.T) (*Conn, *faithfulServer) {
	t.Helper()
	s := &faithfulServer{}
	cli, srv := net.Pipe()
	t.Cleanup(func() { cli.Close() })
	go s.serve(srv)
	conn, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !conn.EnableCompression() {
		t.Fatal("test server refused compression")
	}
	return conn, s
}

// faithfulRange returns the end of a range from a whose answer is exactly blocks ×
// 4,096 bytes (blocks 0: the first multiple of at least minBlocks blocks).
func faithfulRange(t *testing.T, a, blocks, minBlocks int, overview bool) int {
	t.Helper()
	size := len(".\r\n")
	for b := a; b <= faithfulArticles; b++ {
		size += len(faithfulLine(b, overview))
		n := size / 4096
		if size%4096 == 0 && (blocks == 0 && n >= minBlocks || n == blocks) {
			return b
		}
		if blocks > 0 && n > blocks {
			return 0
		}
	}
	return 0
}

// faithfulStart finds a start whose range is exactly blocks × 4,096 bytes.
func faithfulStart(t *testing.T, blocks int) (int, int) {
	t.Helper()
	for a := 1; a < 100000; a++ {
		if b := faithfulRange(t, a, blocks, 0, false); b > 0 {
			return a, b
		}
	}
	t.Fatalf("no range of %d blocks", blocks)
	return 0, 0
}

// checkOnce fails unless got holds every article of a..b exactly once (in any order).
func checkOnce(t *testing.T, got []int, a, b int) {
	t.Helper()
	if len(got) != b-a+1 {
		t.Fatalf("%d-%d: got %d articles, want %d", a, b, len(got), b-a+1)
	}
	seen := make(map[int]bool, len(got))
	for _, n := range got {
		if n < a || n > b || seen[n] {
			t.Fatalf("%d-%d: article %d out of range or twice", a, b, n)
		}
		seen[n] = true
	}
}

func checkInOrder(t *testing.T, got []int, a, b int) {
	t.Helper()
	checkOnce(t, got, a, b)
	for i, n := range got {
		if n != a+i {
			t.Fatalf("%d-%d: article %d at position %d", a, b, n, i)
		}
	}
}

// TestFaithfulCutLargeAnswers: large answers of exactly n × 4,096 bytes, read with
// each ranged reader, arrive complete and in order after one cut.
func TestFaithfulCutLargeAnswers(t *testing.T) {
	readers := []struct {
		name      string
		overview  bool
		minBlocks int
		read      func(c *Conn, a, b int, fn func(int)) error
	}{
		{"XHDR", false, 1, func(c *Conn, a, b int, fn func(int)) error {
			return c.HeaderLines("Subject", a, b, func(n int, _ []byte) error { fn(n); return nil })
		}},
		{"XHDR over 100 blocks", false, 100, func(c *Conn, a, b int, fn func(int)) error {
			return c.HeaderLines("Subject", a, b, func(n int, _ []byte) error { fn(n); return nil })
		}},
		{"XOVER", true, 16, func(c *Conn, a, b int, fn func(int)) error {
			return c.OverviewLines(a, b, func(l []byte) error { n, _ := leadingNumber(l); fn(n); return nil })
		}},
		{"XZVER", true, 16, func(c *Conn, a, b int, fn func(int)) error {
			return c.CompressedOverviewLines(a, b, func(l []byte) error { n, _ := leadingNumber(l); fn(n); return nil })
		}},
	}
	for _, rd := range readers {
		t.Run(rd.name, func(t *testing.T) {
			for _, a := range []int{1, 1000, 5000, 37000} {
				b := faithfulRange(t, a, 0, rd.minBlocks, rd.overview)
				if b == 0 {
					t.Fatalf("no range from %d", a)
				}
				conn, srv := faithfulConn(t)
				var got []int
				if err := rd.read(conn, a, b, func(n int) { got = append(got, n) }); err != nil {
					t.Fatalf("%d-%d: %v", a, b, err)
				}
				checkInOrder(t, got, a, b)
				if srv.cuts == 0 {
					t.Fatalf("%d-%d: the answer was not cut, the test proves nothing", a, b)
				}
			}
		})
	}
}

// TestFaithfulCutSmallAnswers: answers of exactly 1, 2 and 4 × 4,096 bytes bring
// nothing that decompresses; the range is halved and arrives complete, alone and as
// the middle range of a pipeline.
func TestFaithfulCutSmallAnswers(t *testing.T) {
	for _, blocks := range []int{1, 2, 4} {
		a, b := faithfulStart(t, blocks)
		t.Run(fmt.Sprintf("%d blocks", blocks), func(t *testing.T) {
			conn, srv := faithfulConn(t)
			var got []int
			if err := conn.HeaderLines("Subject", a, b, func(n int, _ []byte) error {
				got = append(got, n)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			checkInOrder(t, got, a, b)
			if srv.cuts == 0 {
				t.Fatal("the answer was not cut, the test proves nothing")
			}
		})
		t.Run(fmt.Sprintf("%d blocks pipelined", blocks), func(t *testing.T) {
			conn, srv := faithfulConn(t)
			ranges := [][2]int{{a - 50, a - 1}, {a, b}, {b + 1, b + 50}}
			got := make([][]int, len(ranges))
			if err := conn.HeaderLinesPipelined("Subject", ranges, func(i, n int, _ []byte) error {
				got[i] = append(got[i], n)
				return nil
			}); err != nil {
				t.Fatal(err)
			}
			for i, r := range ranges {
				checkInOrder(t, got[i], r[0], r[1])
			}
			if srv.cuts == 0 {
				t.Fatal("the answer was not cut, the test proves nothing")
			}
			t.Logf("commands: %q", srv.commands)
		})
	}
}

// TestFaithfulCutPipelineHalvesAtOnce: a pipelined range cut before its first
// line must not be asked for unchanged once more - the same bytes are cut the
// same way again - but halved right away.
func TestFaithfulCutPipelineHalvesAtOnce(t *testing.T) {
	a, b := faithfulStart(t, 1) // 1 block: nothing decompresses before the cut
	conn, srv := faithfulConn(t)
	ranges := [][2]int{{a - 50, a - 1}, {a, b}, {b + 1, b + 50}}
	got := make([][]int, len(ranges))
	if err := conn.HeaderLinesPipelined("Subject", ranges, func(i, n int, _ []byte) error {
		got[i] = append(got[i], n)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, r := range ranges {
		checkInOrder(t, got[i], r[0], r[1])
	}
	full := fmt.Sprintf("XHDR Subject %d-%d", a, b)
	mid := a + (b-a)/2
	left := fmt.Sprintf("XHDR Subject %d-%d", a, mid)
	right := fmt.Sprintf("XHDR Subject %d-%d", mid+1, b)
	var fullN, leftN, rightN int
	for _, cmd := range srv.commands {
		switch cmd {
		case full:
			fullN++
		case left:
			leftN++
		case right:
			rightN++
		}
	}
	if fullN != 1 {
		t.Fatalf("the cut range itself was asked for %d times, want 1 (the pipelined one)", fullN)
	}
	if leftN == 0 || rightN == 0 {
		t.Fatalf("the halves were not asked for: %q", srv.commands)
	}
}

// A pipelined range whose answer is cut is re-asked after the pipeline - unless
// the connection dies before that: then the range must report an error, not
// success with its tail missing.
func TestCutRecoveryNotAbandonedWhenPipelineDies(t *testing.T) {
	a, b := faithfulStart(t, 1)
	// a server that answers the first range (cut) and its sentinel, then vanishes
	cli, srv := net.Pipe()
	defer cli.Close()
	go func() {
		r := bufio.NewReader(srv)
		fmt.Fprint(srv, "200 ready\r\n")
		answered := 0
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			cmd := strings.TrimSpace(line)
			switch {
			case cmd == "XFEATURE COMPRESS GZIP TERMINATOR":
				fmt.Fprint(srv, "290 ok\r\n")
			case strings.HasPrefix(cmd, "XHDR"):
				answered++
				if answered > 1 {
					srv.Close() // dies before the second answer
					return
				}
				fmt.Fprint(srv, "221 data follows [COMPRESS=GZIP]\r\n")
				var x, y int
				fmt.Sscanf(strings.Fields(cmd)[len(strings.Fields(cmd))-1], "%d-%d", &x, &y)
				cuts := 0
				srv.Write(faithfulCompress(faithfulAnswer(x, y, false), &cuts))
			case cmd == "DATE":
				fmt.Fprint(srv, "111 20261205010203\r\n")
			default:
				fmt.Fprint(srv, "500 what\r\n")
			}
		}
	}()
	conn, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !conn.EnableCompression() {
		t.Fatal("test server refused compression")
	}
	ranges := [][2]int{{a, b}, {b + 1, b + 30}}
	results, err := conn.HeaderLinesPipelinedDetailed("Subject", ranges, func(i, n int, v []byte) error {
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if results[0] == nil {
		t.Fatal("range 0 was cut and never recovered, but reports success: its tail articles are silently missing")
	}
	if results[1] == nil {
		t.Fatal("range 1 got no answer at all, but reports success")
	}
}
