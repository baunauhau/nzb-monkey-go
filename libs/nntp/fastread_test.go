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
func fakeServer(t *testing.T, srv net.Conn, lines int) {
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	compressNext := false
	body := func(prefix string) string {
		var b strings.Builder
		for i := 1; i <= lines; i++ {
			fmt.Fprintf(&b, "%d %s subject %d\r\n", i, prefix, i)
		}
		b.WriteString("..dotstuffed\r\n")
		return b.String()
	}
	for {
		cmd, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		switch {
		case cmd == "XFEATURE COMPRESS GZIP":
			compressNext = true
			fmt.Fprint(srv, "290 ok\r\n")
		case strings.HasPrefix(cmd, "OVER "):
			fmt.Fprint(srv, "400 Unrecognized command\r\n")
		case strings.HasPrefix(cmd, "XOVER "), strings.HasPrefix(cmd, "XHDR "):
			code := "221"
			if strings.HasPrefix(cmd, "XOVER") {
				code = "224"
			}
			text := body(cmd[:4]) + ".\r\n"
			if compressNext {
				var buf bytes.Buffer
				if strings.Contains(cmd, "gzip") {
					w := gzip.NewWriter(&buf)
					w.Write([]byte(text))
					w.Close()
				} else {
					w := zlib.NewWriter(&buf)
					w.Write([]byte(text))
					w.Close()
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
	go fakeServer(t, srv, 5000)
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
	c.Quit()
}
