package nntp

import (
	"bufio"
	"errors"
	"fmt"
	"net"
	"strings"
	"testing"
	"time"
)

// TestGreeting: a connection closed before the greeting is ErrNoGreeting, a 502 greeting
// an Error with code 502 (the pool waits on both while others are open).
func TestGreeting(t *testing.T) {
	cli, srv := net.Pipe()
	go srv.Close()
	if _, err := newConn(cli); !errors.Is(err, ErrNoGreeting) {
		t.Fatalf("closed before the greeting: %v, want ErrNoGreeting", err)
	}
	cli, srv = net.Pipe()
	go func() { fmt.Fprint(srv, "502 too many connections\r\n"); srv.Close() }()
	_, err := newConn(cli)
	var e Error
	if !errors.As(err, &e) || e.Code != 502 || !strings.HasPrefix(err.Error(), "502") {
		t.Fatalf("502 greeting: %v", err)
	}
}

// TestCommandTimeout: a command the server never answers fails after CommandTimeout
// instead of blocking until the system gives up on the connection.
func TestCommandTimeout(t *testing.T) {
	old := CommandTimeout
	CommandTimeout = 200 * time.Millisecond
	t.Cleanup(func() { CommandTimeout = old })
	cli, srv := net.Pipe()
	go func() {
		fmt.Fprint(srv, "200 ready\r\n")
		r := bufio.NewReader(srv)
		for {
			if _, err := r.ReadString('\n'); err != nil {
				return
			}
			// never answers
		}
	}()
	c, err := newConn(cli)
	if err != nil {
		t.Fatal(err)
	}
	t0 := time.Now()
	if _, _, _, err := c.Group("alt.binaries.test"); err == nil {
		t.Fatal("GROUP without an answer did not fail")
	}
	if d := time.Since(t0); d > 2*time.Second {
		t.Fatalf("GROUP failed only after %v", d)
	}
	srv.Close()
}
