package nntp

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"compress/zlib"
	"fmt"
	"net"
	"strings"
	"testing"
)

// fakeServer answers a scripted sequence of commands on one side of a pipe.
// XHDR/XOVER return the requested range of `lines` articles plus a dot-stuffed line;
// with truncate set, compressed answers covering article 3000 are cut off after
// article 2999 (the stream is sync-flushed but never finished, like the test provider sometimes does).
func fakeServer(t *testing.T, srv net.Conn, lines int, truncate bool) {
	fakeServerOpts(t, srv, lines, truncate, false)
}

func fakeServerOpts(t *testing.T, srv net.Conn, lines int, truncate, allowTerminator bool) {
	fakeServerFaults(t, srv, lines, fakeFaults{truncate: truncate, terminator: allowTerminator})
}

// fakeFaults: truncate cuts compressed answers covering article 3000 (with TERMINATOR: the
// stream is flushed after article 2999 and never finished, like the 4,096-byte bug);
// repeatSum sends the Adler-32 checksum of every TERMINATOR stream twice.
// emptyCut > 0: with TERMINATOR, a range of more than 8 articles containing that article
// is cut before its first line. commands, if set, gets every command line received.
type fakeFaults struct {
	truncate, terminator, repeatSum bool
	emptyCut                        int
	commands                        *[]string
}

func fakeServerFaults(t *testing.T, srv net.Conn, lines int, ff fakeFaults) {
	truncate, allowTerminator := ff.truncate, ff.terminator
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	compressNext, terminator := false, false
	body := func(prefix string, a, b int, upto int) string {
		var sb strings.Builder
		for i := a; i <= b && i <= lines && i <= upto; i++ {
			fmt.Fprintf(&sb, "%d %s subject %d\r\n", i, prefix, i)
		}
		if upto >= b {
			sb.WriteString("..dotstuffed\r\n")
		}
		return sb.String()
	}
	for {
		cmd, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		if ff.commands != nil {
			*ff.commands = append(*ff.commands, cmd)
		}
		switch {
		case cmd == "XFEATURE COMPRESS GZIP TERMINATOR":
			if !allowTerminator {
				fmt.Fprint(srv, "500 unknown\r\n")
				continue
			}
			compressNext, terminator = true, true
			fmt.Fprint(srv, "290 ok\r\n")
		case cmd == "XFEATURE COMPRESS GZIP":
			compressNext = true
			fmt.Fprint(srv, "290 ok\r\n")
		case cmd == "DATE":
			fmt.Fprint(srv, "111 20261205010203\r\n")
		case strings.HasPrefix(cmd, "OVER "):
			fmt.Fprint(srv, "400 Unrecognized command\r\n")
		case strings.HasPrefix(cmd, "XOVER "), strings.HasPrefix(cmd, "XHDR "):
			code := "221"
			if strings.HasPrefix(cmd, "XOVER") {
				code = "224"
			}
			f := strings.Fields(cmd)
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			cut := truncate && compressNext && a < 3000 && b >= 3000
			upto := b
			if cut {
				upto = 2999
			}
			if e := ff.emptyCut; e > 0 && terminator && a <= e && e <= b && b-a > 8 {
				cut, upto = true, a-1
			}
			text := body(cmd[:4], a, b, upto)
			if !cut {
				text += ".\r\n"
			}
			if compressNext && terminator { // stream incl. terminator, nothing after it
				var buf bytes.Buffer
				w := zlib.NewWriter(&buf)
				if cut {
					w.Write([]byte(body(cmd[:4], a, b, upto)))
					w.Flush() // the last block is lost: the stream is never finished
				} else {
					w.Write([]byte(body(cmd[:4], a, b, b) + ".\r\n"))
					w.Close()
					if ff.repeatSum {
						buf.Write(buf.Bytes()[buf.Len()-4:])
					}
				}
				fmt.Fprintf(srv, "%s data follows [COMPRESS=GZIP]\r\n", code)
				srv.Write(buf.Bytes())
			} else if compressNext {
				var buf bytes.Buffer
				if strings.Contains(cmd, "gzip") {
					w := gzip.NewWriter(&buf)
					w.Write([]byte(text))
					w.Close()
				} else {
					w := zlib.NewWriter(&buf)
					w.Write([]byte(text))
					if cut {
						w.Flush()                               // sync flush, stream never finished
						w.Write([]byte("2999 lost partial li")) // compressed but not flushed: lost
					} else {
						w.Close()
					}
				}
				fmt.Fprintf(srv, "%s data follows [COMPRESS=GZIP]\r\n", code)
				srv.Write(buf.Bytes())
				fmt.Fprint(srv, ".\r\n")
			} else {
				fmt.Fprintf(srv, "%s data follows\r\n%s", code, text)
			}
		case cmd == "QUIT":
			fmt.Fprint(srv, "205 bye\r\n")
			return
		default:
			fmt.Fprint(srv, "500 what\r\n")
		}
	}
}

func TestFastReads(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServer(t, srv, 5000, false)
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}

	count := func(header string) (int, []byte) {
		n := 0
		var last []byte
		if err := c.HeaderLines(header, 1, 5000, func(num int, v []byte) error {
			n++
			last = append(last[:0], v...)
			return nil
		}); err != nil {
			t.Fatalf("%s: %v", header, err)
		}
		return n, last
	}

	// uncompressed
	if n, _ := count("Subject"); n != 5000 { // the dot-stuffed line has no number and is skipped
		t.Fatalf("plain: got %d lines", n)
	}
	// compressed (zlib), twice in a row: stream boundaries must stay intact
	if !c.EnableCompression() || !c.Compressed() {
		t.Fatal("compression not enabled")
	}
	for i := 0; i < 2; i++ {
		if n, last := count("Subject"); n != 5000 || string(last) != "XHDR subject 5000" {
			t.Fatalf("zlib run %d: %d lines, last %q", i, n, last)
		}
	}
	// gzip variant
	if n, _ := count("Subject-gzip"); n != 5000 {
		t.Fatalf("gzip: got %d lines", n)
	}
	// OVER rejected -> XOVER, dot-unstuffing, early stop keeps the connection usable
	var got []string
	err = c.OverviewLines(1, 5000, func(line []byte) error {
		got = append(got, string(line))
		if len(got) == 10 {
			return ErrStop
		}
		return nil
	})
	if err != nil || len(got) != 10 {
		t.Fatalf("overview early stop: %v, %d lines", err, len(got))
	}
	var all, unstuffed int
	if err := c.OverviewLines(1, 5000, func(line []byte) error {
		all++
		if string(line) == ".dotstuffed" {
			unstuffed++
		}
		return nil
	}); err != nil || all != 5001 || unstuffed != 1 {
		t.Fatalf("overview after stop: %v, %d lines, unstuffed %d", err, all, unstuffed)
	}
	if !c.fast.noOver {
		t.Fatal("OVER rejection not remembered")
	}
	// pipelining: three requests at once, answers in order, stream stays in sync
	per := map[int]int{}
	if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 5000}, {1, 5000}, {1, 5000}}, func(i, n int, v []byte) error {
		per[i]++
		return nil
	}); err != nil || per[0] != 5000 || per[1] != 5000 || per[2] != 5000 {
		t.Fatalf("pipelined: %v %v", err, per)
	}
	if count, _ := count("Subject"); count != 5000 {
		t.Fatalf("XHDR after pipelining: %d lines (stream out of sync?)", count)
	}
	if d, err := ParseDate("Fri, 04 Dec 2026 13:53:30 -0800 (UTC)"); err != nil || d.UTC().Hour() != 21 {
		t.Fatalf("ParseDate: %v %v", d, err)
	}
	c.Quit()
}

// The test provider sometimes truncates compressed answers: the complete lines must be delivered, the
// rest requested again, and the connection must stay in sync (also when pipelining).
func TestCompressedTruncation(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServer(t, srv, 5000, true)
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() {
		t.Fatal("compression not enabled")
	}
	seen := map[int]int{}
	if err := c.HeaderLines("Subject", 1, 5000, func(n int, v []byte) error {
		seen[n]++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 5000 || seen[2999] != 1 || seen[3000] != 1 || seen[5000] != 1 {
		t.Fatalf("after truncation: %d distinct articles, 2999 x%d, 3000 x%d", len(seen), seen[2999], seen[3000])
	}
	per := map[int]map[int]bool{}
	if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}, {4001, 5000}}, func(i, n int, v []byte) error {
		if per[i] == nil {
			per[i] = map[int]bool{}
		}
		per[i][n] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(per[0]) != 2000 || len(per[1]) != 2000 || len(per[2]) != 1000 {
		t.Fatalf("pipelined after truncation: %d %d %d", len(per[0]), len(per[1]), len(per[2]))
	}
	overview := 0
	if err := c.OverviewLines(2500, 3500, func(line []byte) error { overview++; return nil }); err != nil || overview != 1002 { // 1001 articles + the dot-stuffed line
		t.Fatalf("overview after truncation: %v, %d lines", err, overview)
	}
	if _, err := c.Date(); err != nil { // stream still in sync (pending sentinels consumed)
		t.Fatalf("DATE afterwards: %v", err)
	}
	c.Quit()
}

// TERMINATOR mode (preferred): complete streams, stream stays in sync.
func TestTerminatorMode(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServerOpts(t, srv, 5000, false, true)
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() || !c.CompressionTerminator() {
		t.Fatal("TERMINATOR mode not enabled")
	}
	seen := map[int]bool{}
	if err := c.HeaderLines("Subject", 1, 5000, func(n int, v []byte) error { seen[n] = true; return nil }); err != nil || len(seen) != 5000 {
		t.Fatalf("HeaderLines: %v, %d", err, len(seen))
	}
	per := map[int]int{}
	if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}, {4001, 5000}}, func(i, n int, v []byte) error {
		per[i]++
		return nil
	}); err != nil || per[0] != 2000 || per[1] != 2000 || per[2] != 1000 {
		t.Fatalf("pipelined: %v %v", err, per)
	}
	n := 0
	if err := c.OverviewLines(2500, 3500, func(l []byte) error { n++; return nil }); err != nil || n != 1002 {
		t.Fatalf("overview: %v %d", err, n)
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	if c.fast.sentinels != 0 {
		t.Fatalf("%d sentinels left after DATE", c.fast.sentinels)
	}
	c.Quit()
}

// TestTerminatorCut: a TERMINATOR stream the server never finishes (the 4,096-byte bug)
// is recognised by the sentinel DATE; the complete lines are kept, the rest is asked for
// again, and the connection stays in sync, also when pipelining.
func TestTerminatorCut(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServerFaults(t, srv, 5000, fakeFaults{truncate: true, terminator: true})
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() || !c.CompressionTerminator() {
		t.Fatal("TERMINATOR mode not enabled")
	}
	seen := map[int]int{}
	if err := c.HeaderLines("Subject", 1, 5000, func(n int, v []byte) error { seen[n]++; return nil }); err != nil {
		t.Fatal(err)
	}
	if len(seen) != 5000 || seen[2999] != 1 || seen[3000] != 1 {
		t.Fatalf("after the cut: %d articles, 2999 x%d, 3000 x%d", len(seen), seen[2999], seen[3000])
	}
	per := map[int]map[int]bool{}
	if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}, {4001, 5000}}, func(i, n int, v []byte) error {
		if per[i] == nil {
			per[i] = map[int]bool{}
		}
		per[i][n] = true
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(per[0]) != 2000 || len(per[1]) != 2000 || len(per[2]) != 1000 {
		t.Fatalf("pipelined after the cut: %d %d %d", len(per[0]), len(per[1]), len(per[2]))
	}
	n := 0
	if err := c.OverviewLines(2500, 3500, func(l []byte) error { n++; return nil }); err != nil || n != 1002 {
		t.Fatalf("overview after the cut: %v %d", err, n)
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	c.Quit()
}

// TestTerminatorEmptyCut: a cut answer without a single line is asked for again in halves
// (the same range would be cut the same way); a range that stays cut is given up.
func TestTerminatorEmptyCut(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServerFaults(t, srv, 5000, fakeFaults{terminator: true, emptyCut: 4000})
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() {
		t.Fatal("compression not enabled")
	}
	got := map[int]bool{}
	if err := c.HeaderLines("Subject", 3990, 4000, func(n int, v []byte) error { got[n] = true; return nil }); err != nil || len(got) != 11 {
		t.Fatalf("empty cut answer: %v, %d articles", err, len(got))
	}
	if err := c.HeaderLines("Subject", 3900, 4100, func(int, []byte) error { return nil }); err != ErrCompressedTruncated {
		t.Fatalf("a range still cut after two splits: %v, want ErrCompressedTruncated", err)
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	c.Quit()
}

// TestPipelinedEmptyCutSplitsAtOnce: a pipelined range cut before its first line is not
// asked for again unchanged (it would be cut again, as the cut depends on the answer's
// size) but in two halves right away; all its articles still arrive exactly once.
func TestPipelinedEmptyCutSplitsAtOnce(t *testing.T) {
	var commands []string
	cli, srv := net.Pipe()
	go fakeServerFaults(t, srv, 5000, fakeFaults{terminator: true, emptyCut: 4000, commands: &commands})
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() {
		t.Fatal("compression not enabled")
	}
	per := map[int]map[int]int{}
	ranges := [][2]int{{3900, 3989}, {3990, 4000}, {4001, 4100}}
	if err := c.HeaderLinesPipelined("Subject", ranges, func(i, n int, v []byte) error {
		if per[i] == nil {
			per[i] = map[int]int{}
		}
		per[i][n]++
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	for i, r := range ranges {
		for n := r[0]; n <= r[1]; n++ {
			if per[i][n] != 1 {
				t.Fatalf("range %d, article %d: %d times, want once", i, n, per[i][n])
			}
		}
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	asked := 0
	for _, cmd := range commands {
		if strings.HasSuffix(cmd, " 3990-4000") {
			asked++
		}
	}
	if asked != 1 {
		t.Fatalf("the cut range was asked for %d times unchanged, want once: %q", asked, commands)
	}
	c.Quit()
}

// TestRepeatedChecksum: one provider sends the Adler-32 checksum of every TERMINATOR stream
// twice; the copy is dropped and the next answers stay readable.
func TestRepeatedChecksum(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServerFaults(t, srv, 5000, fakeFaults{terminator: true, repeatSum: true})
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !c.EnableCompression() {
		t.Fatal("compression not enabled")
	}
	for i := 0; i < 3; i++ {
		n := 0
		if err := c.HeaderLines("Subject", 1, 5000, func(int, []byte) error { n++; return nil }); err != nil || n != 5000 {
			t.Fatalf("run %d: %v, %d lines", i, err, n)
		}
	}
	per := map[int]int{}
	if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}}, func(i, n int, v []byte) error {
		per[i]++
		return nil
	}); err != nil || per[0] != 2000 || per[1] != 2000 {
		t.Fatalf("pipelined: %v %v", err, per)
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	if c.RepeatedSums() != 5 {
		t.Fatalf("%d repeated checksums dropped, want 5", c.RepeatedSums())
	}
	c.Quit()
}
