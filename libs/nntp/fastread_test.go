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
			text := body(cmd[:4], a, b, upto)
			if !cut {
				text += ".\r\n"
			}
			if compressNext && terminator { // complete stream incl. terminator, nothing after it
				var buf bytes.Buffer
				w := zlib.NewWriter(&buf)
				w.Write([]byte(body(cmd[:4], a, b, b) + ".\r\n"))
				w.Close()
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
	// the classic read paths must keep working with compression enabled
	r, err := c.OverviewReader(1, 5000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			t.Fatalf("OverviewReader: %v after %d lines", err, n)
		}
		if strings.TrimSpace(line) == "." {
			break
		}
		n++
	}
	if n != 5001 {
		t.Fatalf("OverviewReader: %d lines", n)
	}
	if count, _ := count("Subject"); count != 5000 {
		t.Fatalf("XHDR after OverviewReader: %d lines (stream out of sync?)", count)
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

// TERMINATOR mode (preferred): complete streams, no sentinel, stream stays in sync.
func TestTerminatorMode(t *testing.T) {
	cli, srv := net.Pipe()
	go fakeServerOpts(t, srv, 5000, true, true) // truncation would only hit the old mode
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
	if c.fast.sentinels != 0 {
		t.Fatal("no sentinel expected in TERMINATOR mode")
	}
	if _, err := c.Date(); err != nil {
		t.Fatalf("DATE afterwards: %v", err)
	}
	c.Quit()
}
