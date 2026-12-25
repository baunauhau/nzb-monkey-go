package nntp

import (
	"bufio"
	"bytes"
	"compress/flate"
	"compress/zlib"
	"fmt"
	"hash/crc32"
	"net"
	"strings"
	"testing"
)

// xzServer refuses XFEATURE and offers XZHDR / XZVER in CAPABILITIES. format is "yenc"
// (raw deflate, yEnc encoded, "." outside) or "zlib" (Diablo style, "." inside).
// fault, for answers covering article 3000 (first time only): "cut" ends the answer after
// article 2999 at a line end, "midline" in the middle of a yEnc line, "crc" sends a wrong
// CRC. Plain XHDR / XOVER answer uncompressed.
func xzServer(t *testing.T, srv net.Conn, lines int, format, fault string) {
	r := bufio.NewReader(srv)
	fmt.Fprint(srv, "200 ready\r\n")
	faulted := false
	body := func(prefix string, a, b int) string {
		var sb strings.Builder
		for i := a; i <= b && i <= lines; i++ {
			fmt.Fprintf(&sb, "%d %s subject %d\r\n", i, prefix, i)
		}
		sb.WriteString("..dotstuffed\r\n")
		return sb.String()
	}
	for {
		cmd, err := r.ReadString('\n')
		if err != nil {
			return
		}
		cmd = strings.TrimSpace(cmd)
		f := strings.Fields(cmd)
		switch {
		case strings.HasPrefix(cmd, "XFEATURE"):
			fmt.Fprint(srv, "500 Unsupported command.\r\n")
		case cmd == "CAPABILITIES":
			fmt.Fprint(srv, "101 Capability list:\r\nVERSION 2\r\nREADER\r\nXZVER\r\nXZHDR\r\n.\r\n")
		case cmd == "DATE":
			fmt.Fprint(srv, "111 20261226010203\r\n")
		case strings.HasPrefix(cmd, "OVER "):
			fmt.Fprint(srv, "500 what\r\n")
		case f[0] == "XHDR" || f[0] == "XOVER":
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			code := map[string]string{"XHDR": "221", "XOVER": "224"}[f[0]]
			fmt.Fprintf(srv, "%s data follows\r\n%s.\r\n", code, body(f[0][:4], a, b))
		case f[0] == "XZHDR" || f[0] == "XZVER":
			var a, b int
			fmt.Sscanf(f[len(f)-1], "%d-%d", &a, &b)
			code := map[string]string{"XZHDR": "221", "XZVER": "224"}[f[0]]
			prefix := map[string]string{"XZHDR": "XHDR", "XZVER": "XOVE"}[f[0]]
			if a > lines {
				fmt.Fprint(srv, "423 No articles in that range\r\n")
				continue
			}
			mode := ""
			if !faulted && a < 3000 && b >= 3000 {
				mode, faulted = fault, fault != ""
			}
			text := body(prefix, a, b)
			if format == "zlib" {
				var buf bytes.Buffer
				w := zlib.NewWriter(&buf)
				w.Write([]byte(text + ".\r\n"))
				w.Close()
				fmt.Fprintf(srv, "%s data follows [COMPRESS=GZIP]\r\n", code)
				srv.Write(buf.Bytes())
				continue
			}
			// yEnc: one block per 1,000 articles (the real server: 10,000), then "."
			fmt.Fprintf(srv, "%s Header follows\r\n", code)
			stopped := false
			last := b
			if lines < last {
				last = lines
			}
			for from := a; from <= last && !stopped; {
				to := from - from%1000 + 999
				if to > b {
					to = b
				}
				part := body(prefix, from, to)
				if to < b && to < lines {
					part = part[:strings.Index(part, "..dotstuffed")] // only the last block has it
				}
				inBlock := from <= 3000 && 3000 <= to
				var raw bytes.Buffer
				w, _ := flate.NewWriter(&raw, flate.DefaultCompression)
				if inBlock && (mode == "cut" || mode == "midline") {
					w.Write([]byte(body(prefix, from, 2999)[:strings.Index(body(prefix, from, 2999), "..dotstuffed")]))
					w.Flush() // complete up to 2999, stream not finished
				} else {
					w.Write([]byte(part))
					w.Close()
				}
				enc := yEncode(raw.Bytes())
				fmt.Fprint(srv, "=ybegin line=128 size=-1\r\n")
				switch {
				case inBlock && mode == "cut":
					srv.Write([]byte(enc))
					stopped = true
				case inBlock && mode == "midline":
					cut := strings.LastIndex(enc, "\r\n")
					srv.Write([]byte(enc[:cut+2] + "ABCDEFG")) // part of one more line, no line end
					stopped = true
				default:
					crc := crc32.ChecksumIEEE(raw.Bytes())
					if inBlock && mode == "crc" {
						crc++
					}
					fmt.Fprintf(srv, "%s=yend crc32=%08x\r\n", enc, crc)
				}
				from = to + 1
			}
			if !stopped {
				fmt.Fprint(srv, ".\r\n")
			}
		case cmd == "QUIT":
			fmt.Fprint(srv, "205 bye\r\n")
			return
		default:
			fmt.Fprint(srv, "500 what\r\n")
		}
	}
}

// yEncode encodes b in lines of 128 characters, dot-stuffed for NNTP.
func yEncode(b []byte) string {
	var sb strings.Builder
	n := 0
	for _, x := range b {
		o := x + 42
		if o == 0 || o == '\n' || o == '\r' || o == '=' || n == 0 && o == '.' {
			if o == '.' {
				sb.WriteByte('.') // NNTP dot stuffing of a line starting with '.'
			} else {
				sb.WriteByte('=')
				o += 64
			}
		}
		sb.WriteByte(o)
		if n++; n >= 128 {
			sb.WriteString("\r\n")
			n = 0
		}
	}
	if n > 0 {
		sb.WriteString("\r\n")
	}
	return sb.String()
}

func TestXZFallback(t *testing.T) {
	for _, format := range []string{"yenc", "zlib"} {
		for _, fault := range []string{"", "cut", "midline", "crc"} {
			if format == "zlib" && fault != "" {
				continue // Diablo style: self-delimiting like TERMINATOR
			}
			t.Run(format+"/"+fault, func(t *testing.T) {
				cli, srv := net.Pipe()
				go xzServer(t, srv, 5000, format, fault)
				c, err := newConn(cli)
				if err != nil {
					t.Fatal(err)
				}
				if !c.EnableCompression() || !c.Compressed() || c.CompressionTerminator() {
					t.Fatalf("XZ not enabled: %v", c.fast)
				}
				seen := map[int]int{}
				err = c.HeaderLines("Subject", 1, 5000, func(n int, v []byte) error {
					if want := fmt.Sprintf("XHDR subject %d", n); string(v) != want {
						t.Fatalf("line %d: %q", n, v)
					}
					seen[n]++
					return nil
				})
				if err != nil {
					t.Fatalf("HeaderLines: %v", err)
				}
				if len(seen) != 5000 {
					t.Fatalf("HeaderLines: %d lines", len(seen))
				}
				for n, k := range seen {
					if k != 1 {
						t.Fatalf("article %d %d times", n, k)
					}
				}
				per := map[int]int{}
				err = c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}, {4001, 5000}, {6001, 7000}},
					func(i, n int, v []byte) error { per[i]++; return nil })
				if err != nil || per[0] != 2000 || per[1] != 2000 || per[2] != 1000 || per[3] != 0 {
					t.Fatalf("pipelined: %v %v", err, per)
				}
				n := 0
				if err := c.OverviewLines(2500, 3500, func(l []byte) error {
					if !bytes.Contains(l, []byte("XOVE subject")) && string(l) != ".dotstuffed" {
						t.Fatalf("overview line %q", l)
					}
					n++
					return nil
				}); err != nil || n != 1002 {
					t.Fatalf("overview: %v %d", err, n)
				}
				if d, err := c.Date(); err != nil || d.Year() != 2026 {
					t.Fatalf("DATE afterwards (in sync?): %v %v", d, err)
				}
				c.Quit()
			})
		}
	}
}

// TestXZPipelinedCut: a cut in the middle of a pipelined batch is fetched again and the
// connection stays in sync (each XZ request has a DATE of its own).
func TestXZPipelinedCut(t *testing.T) {
	for _, fault := range []string{"cut", "midline"} {
		cli, srv := net.Pipe()
		go xzServer(t, srv, 5000, "yenc", fault)
		c, err := newConn(cli)
		if err != nil {
			t.Fatal(err)
		}
		c.EnableCompression()
		seen := map[int]int{}
		if err := c.HeaderLinesPipelined("Subject", [][2]int{{1, 2000}, {2001, 4000}, {4001, 5000}},
			func(i, n int, v []byte) error { seen[n]++; return nil }); err != nil || len(seen) != 5000 {
			t.Fatalf("%s: %v, %d lines", fault, err, len(seen))
		}
		for n, k := range seen {
			if k != 1 {
				t.Fatalf("%s: article %d %d times", fault, n, k)
			}
		}
		if _, err := c.Date(); err != nil || c.fast.sentinels != 0 {
			t.Fatalf("%s: out of sync: %v, %d sentinels", fault, err, c.fast.sentinels)
		}
		c.Quit()
	}
}

func TestXZNotOffered(t *testing.T) {
	cli, srv := net.Pipe()
	go func() {
		r := bufio.NewReader(srv)
		fmt.Fprint(srv, "200 ready\r\n")
		for {
			cmd, err := r.ReadString('\n')
			if err != nil {
				return
			}
			switch strings.TrimSpace(cmd) {
			case "CAPABILITIES":
				fmt.Fprint(srv, "101 list\r\nVERSION 2\r\nREADER\r\n.\r\n")
			case "QUIT":
				fmt.Fprint(srv, "205 bye\r\n")
				return
			default:
				fmt.Fprint(srv, "500 what\r\n")
			}
		}
	}()
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	if c.EnableCompression() || c.Compressed() || c.hdrVerb() != "XHDR" || c.xzOver() {
		t.Fatalf("compression without support: %v", c.fast)
	}
	c.Quit()
}

func TestYEncRoundTrip(t *testing.T) {
	all := make([]byte, 0, 512)
	for i := 0; i < 512; i++ {
		all = append(all, byte(i))
	}
	all = append([]byte{'.' - 42}, all...) // a line that starts with '.' (dot stuffing)
	var got []byte
	for _, line := range strings.Split(strings.TrimSuffix(yEncode(all), "\r\n"), "\r\n") {
		if strings.HasPrefix(line, "..") {
			line = line[1:]
		}
		got = yDecode(got, []byte(line))
	}
	if !bytes.Equal(got, all) {
		t.Fatal("yEnc round trip differs")
	}
	if size, crc, ok := yEndFields([]byte("=yend size=12 part=1 pcrc32=0000abcd")); size != 12 || crc != 0xabcd || !ok {
		t.Fatalf("yend fields: %d %x %v", size, crc, ok)
	}
}
