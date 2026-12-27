package nntpPool

import (
	"bufio"
	"context"
	"fmt"
	"net"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// TestClosedBeforeGreeting: a server that closes new connections before its greeting once
// the account is full (one provider does that instead of answering 502) is refusing them:
// the pool keeps the connections it has, lowers its limit and stops asking for more.
func TestClosedBeforeGreeting(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	var accepted int32
	go func() {
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			if atomic.AddInt32(&accepted, 1) > 2 {
				c.Close() // the account is full: closed before the greeting
				continue
			}
			go serve(c)
		}
	}()
	port := ln.Addr().(*net.TCPAddr).Port
	p, err := New(&Config{Host: "127.0.0.1", Port: uint32(port), User: "u", Pass: "p", MaxConns: 10,
		ConnWaitTime: 50 * time.Millisecond, MaxConnErrors: 3, MaxTooManyConnsErrors: 1}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer p.Close()
	ctx := context.Background()
	a, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	b, err := p.Get(ctx)
	if err != nil {
		t.Fatal(err)
	}
	// a third request waits: without the fix every retry (every 50 ms) dialled again
	wait, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	go p.Get(wait)
	time.Sleep(900 * time.Millisecond)
	if n := atomic.LoadInt32(&accepted); n > 5 {
		t.Fatalf("%d connections dialled in 0.9 s: the pool kept asking a full account", n)
	}
	if _, total := p.Conns(); total != 2 {
		t.Fatalf("%d connections open, want the 2 the server took", total)
	}
	p.Put(a)
	p.Put(b)
}

func serve(c net.Conn) {
	defer c.Close()
	fmt.Fprint(c, "200 ready\r\n")
	r := bufio.NewReader(c)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return
		}
		switch cmd := strings.ToUpper(strings.TrimSpace(line)); {
		case strings.HasPrefix(cmd, "AUTHINFO USER"):
			fmt.Fprint(c, "381 password\r\n")
		case strings.HasPrefix(cmd, "AUTHINFO PASS"):
			fmt.Fprint(c, "281 ok\r\n")
		case cmd == "DATE":
			fmt.Fprint(c, "111 20261205010203\r\n")
		case cmd == "QUIT":
			fmt.Fprint(c, "205 bye\r\n")
			return
		default:
			fmt.Fprint(c, "500 what\r\n")
		}
	}
}
