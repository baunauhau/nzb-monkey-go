package nntp

// Tests for the 4,096-byte fault (see fence.go): a server that never finishes
// the compressed stream of an answer whose uncompressed size is an exact
// multiple of 4,096 bytes, but answers the next command at once. The client
// pipelines DATE after every compressed request, recognises the cut when the
// DATE answer shows up inside the stream, and recovers transparently.

import (
	"bufio"
	"bytes"
	"compress/zlib"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
)

// cutServer answers XHDR, XOVER and XZVER for articles 1..n on one side of a
// pipe, always compressed. The first cutAt compressed answers are broken the
// way the faulty server breaks them: the stream is truncated to a fraction of
// its bytes (the final deflate block and the checksum never arrive), and the
// server moves on to the next command as if the answer were complete.
func cutServer(srv net.Conn, n int, cutAt *int) {
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	compress := false
	for {
		cmd, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		f := strings.Fields(cmd)
		switch {
		case cmd == "XFEATURE COMPRESS GZIP TERMINATOR":
			compress = true
			fmt.Fprint(srv, "290 ok\r\n")
		case strings.HasPrefix(cmd, "XHDR "), strings.HasPrefix(cmd, "XOVER "):
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			code := "221"
			if f[0] == "XOVER" {
				code = "224"
			}
			var body strings.Builder
			for i := a; i <= b && i <= n; i++ {
				if f[0] == "XOVER" {
					fmt.Fprintf(&body, "%d\tsubject %d\tposter\tdate\t<id%d>\t\t100\t1\r\n", i, i, i)
				} else {
					fmt.Fprintf(&body, "%d %s %d\r\n", i, f[1], i)
				}
			}
			body.WriteString(".\r\n")
			if !compress {
				fmt.Fprintf(srv, "%s data follows\r\n%s", code, body.String())
				continue
			}
			var buf bytes.Buffer
			w := zlib.NewWriter(&buf)
			w.Write([]byte(body.String()))
			w.Close()
			out := buf.Bytes()
			if *cutAt > 0 {
				*cutAt--
				out = out[:len(out)/2]
			}
			fmt.Fprintf(srv, "%s data follows [COMPRESS=GZIP]\r\n", code)
			srv.Write(out)
		case strings.HasPrefix(cmd, "XZVER "):
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			var body strings.Builder
			for i := a; i <= b && i <= n; i++ {
				fmt.Fprintf(&body, "%d\tsubject %d\tposter\tdate\t<id%d>\t\t100\t1\r\n", i, i, i)
			}
			body.WriteString(".\r\n")
			var buf bytes.Buffer
			w := zlib.NewWriter(&buf)
			w.Write([]byte(body.String()))
			w.Close()
			out := buf.Bytes()
			if *cutAt > 0 {
				*cutAt--
				out = out[:len(out)/2]
			}
			fmt.Fprint(srv, "224 compressed data follows\r\n")
			srv.Write(out)
		case cmd == "DATE":
			fmt.Fprint(srv, "111 20261205010203\r\n")
		default:
			fmt.Fprint(srv, "500 what\r\n")
		}
	}
}

func cutConn(t *testing.T, n int, cutAt *int) *Conn {
	t.Helper()
	cli, srv := net.Pipe()
	go cutServer(srv, n, cutAt)
	conn, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if !conn.EnableCompression() {
		t.Fatal("test server refused compression")
	}
	return conn
}

// TestCutStreamRecoversTail: the first compressed answer is cut after half its
// bytes. The lines decompressed before the cut are kept, the missing tail is
// asked for again, and every article arrives exactly once, in order.
func TestCutStreamRecoversTail(t *testing.T) {
	cuts := 1
	conn := cutConn(t, 40, &cuts)
	var got []int
	err := conn.HeaderLines("Subject", 1, 40, func(n int, v []byte) error {
		got = append(got, n)
		return nil
	})
	if err != nil {
		t.Fatalf("HeaderLines with a cut answer: %v", err)
	}
	if len(got) != 40 {
		t.Fatalf("got %d articles, want 40", len(got))
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("article %d at position %d: duplicates or disorder", n, i)
		}
	}
	// the connection survives the cut: a follow-up request works
	var count int
	if err := conn.HeaderLines("Subject", 1, 5, func(n int, v []byte) error {
		count++
		return nil
	}); err != nil {
		t.Fatalf("connection broken after the cut recovery: %v", err)
	}
	if count != 5 {
		t.Fatalf("follow-up request got %d articles, want 5", count)
	}
}

// TestCutStreamBisects: a cut answer so small that nothing decompresses must
// not be asked again at the same size (it would be cut again); the range is
// halved instead.
func TestCutStreamBisects(t *testing.T) {
	cuts := 2
	conn := cutConn(t, 20, &cuts)
	var got []int
	err := conn.OverviewLines(1, 20, func(line []byte) error {
		n, ok := leadingNumber(line)
		if !ok {
			t.Fatalf("malformed overview line %q", line)
		}
		got = append(got, n)
		return nil
	})
	if err != nil {
		t.Fatalf("OverviewLines with cut answers: %v", err)
	}
	if len(got) != 20 {
		t.Fatalf("got %d articles, want 20", len(got))
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("article %d at position %d: duplicates or disorder", n, i)
		}
	}
}

// TestCutStreamXZVER: the binary-zlib XZVER path recovers the same way.
func TestCutStreamXZVER(t *testing.T) {
	cli, srv := net.Pipe()
	cuts := 1
	go cutServer(srv, 30, &cuts)
	conn, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	var got []int
	err = conn.CompressedOverviewLines(1, 30, func(line []byte) error {
		n, ok := leadingNumber(line)
		if !ok {
			t.Fatalf("malformed overview line %q", line)
		}
		got = append(got, n)
		return nil
	})
	if err != nil {
		t.Fatalf("CompressedOverviewLines with a cut answer: %v", err)
	}
	if len(got) != 30 {
		t.Fatalf("got %d articles, want 30", len(got))
	}
	for i, n := range got {
		if n != i+1 {
			t.Fatalf("article %d at position %d: duplicates or disorder", n, i)
		}
	}
}

// TestCutStreamPipelined: a cut in one pipelined range neither breaks the
// ranges behind it nor loses the missing tail.
func TestCutStreamPipelined(t *testing.T) {
	cuts := 1
	conn := cutConn(t, 60, &cuts)
	got := map[int][]int{}
	ranges := [][2]int{{1, 20}, {21, 40}, {41, 60}}
	results, err := conn.HeaderLinesPipelinedDetailed("Subject", ranges, func(i, n int, v []byte) error {
		got[i] = append(got[i], n)
		return nil
	})
	if err != nil {
		t.Fatalf("pipelined call: %v", err)
	}
	for i, res := range results {
		if res != nil {
			t.Fatalf("range %d: %v", i, res)
		}
		if len(got[i]) != 20 {
			t.Fatalf("range %d: got %d articles, want 20", i, len(got[i]))
		}
		for j, n := range got[i] {
			if want := ranges[i][0] + j; n != want {
				t.Fatalf("range %d: article %d at position %d, want %d", i, n, j, want)
			}
		}
	}
}

// TestCutStreamSingleArticle: a single-article range cannot be split; the
// caller gets ErrStreamCut and may treat the article as missing.
func TestCutStreamSingleArticle(t *testing.T) {
	cli, srv := net.Pipe()
	// every answer is cut: the recovery re-requests never succeed
	cuts := 100
	go cutServer(srv, 5, &cuts)
	conn, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	conn.EnableCompression()
	err = conn.HeaderLines("Subject", 3, 3, func(n int, v []byte) error {
		return nil
	})
	if !errors.Is(err, ErrStreamCut) {
		t.Fatalf("single cut article: got %v, want ErrStreamCut", err)
	}
}
