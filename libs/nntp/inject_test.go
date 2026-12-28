package nntp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"sync"
	"testing"
)

// TestNoCommandInjection: a group name with a line break (from a crafted NZBLNK link) is
// not sent. Nothing of it reaches the server, the error does not show the rest of the
// command (it may be a password), and the connection stays usable.
func TestNoCommandInjection(t *testing.T) {
	cli, srv := net.Pipe()
	var mu sync.Mutex
	var got []string
	go func() {
		r := bufio.NewReader(srv)
		fmt.Fprint(srv, "200 ready\r\n")
		for {
			line, err := r.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimRight(line, "\r\n")
			mu.Lock()
			got = append(got, line)
			mu.Unlock()
			switch word, _, _ := strings.Cut(line, " "); strings.ToUpper(word) {
			case "GROUP":
				fmt.Fprint(srv, "211 10 1 10 alt.binaries.test\r\n")
			case "QUIT":
				fmt.Fprint(srv, "205 bye\r\n")
				srv.Close()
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
	for _, name := range []string{
		"alt.binaries.test\r\nQUIT",
		"alt.binaries.test\nPOST",
		"alt.binaries.test\rQUIT",
		"alt.binaries.test\x00x",
	} {
		if _, _, _, err := c.Group(name); !errors.Is(err, ErrBadCommand) {
			t.Fatalf("Group(%q): %v, want ErrBadCommand", name, err)
		}
	}
	if err := c.HeaderLinesPipelined("Subject\r\nQUIT", [][2]int{{1, 2}}, func(int, int, []byte) error { return nil }); !errors.Is(err, ErrBadCommand) {
		t.Fatalf("pipelined: %v, want ErrBadCommand", err)
	}
	if _, _, err := c.cmd(2, "AUTHINFO PASS %s", "secret\r\nQUIT"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("the refusal shows more than the command word: %v", err)
	}
	if _, _, err := c.cmd(2, "AUTHINFO\r\nPASS secret"); err == nil || strings.Contains(err.Error(), "secret") {
		t.Fatalf("the refusal shows more than the command word: %v", err)
	}
	if _, _, _, err := c.Group("alt.binaries.test"); err != nil {
		t.Fatalf("the connection is not usable afterwards: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 || got[0] != "GROUP alt.binaries.test" {
		t.Fatalf("the server received %q, want only the last GROUP", got)
	}
}
