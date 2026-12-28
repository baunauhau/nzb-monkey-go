package nntpPool

import (
	"context"
	"errors"
	"testing"
	"time"
)

// TestGetCancelledWhileWaiting covers cancellation after Get has started a new
// connection attempt and is waiting for a pooled connection.
func TestGetCancelledWhileWaiting(t *testing.T) {
	pool, err := New(&Config{
		Host:         "127.0.0.1",
		Port:         1,
		User:         "u",
		Pass:         "p",
		MaxConns:     1,
		ConnWaitTime: time.Hour,
	}, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer pool.Close()

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() {
		_, err := pool.Get(ctx)
		done <- err
	}()
	time.Sleep(20 * time.Millisecond)
	cancel()

	select {
	case err := <-done:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("Get returned %v, want context.Canceled", err)
		}
		if pool.(*connectionPool).closed {
			t.Fatal("caller cancellation closed the shared pool")
		}
	case <-time.After(time.Second):
		t.Fatal("Get did not unblock after context cancellation")
	}
}

// TestRetryWait covers the retry delay after refused connections: a refusal by
// closing before the greeting is probed far less often than a 502/482 answer,
// because the provider blocks the account for a while and immediate redials
// make the block longer.
func TestRetryWait(t *testing.T) {
	pool := &connectionPool{connWaitTime: 10 * time.Second}
	if got := pool.retryWait(false); got != 10*time.Second {
		t.Fatalf("busy refusal retry wait = %v, want connWaitTime", got)
	}
	if got := pool.retryWait(true); got != silentRefusalWait {
		t.Fatalf("silent refusal retry wait = %v, want %v", got, silentRefusalWait)
	}
	if silentRefusalWait < time.Minute {
		t.Fatalf("silent refusal wait %v is too short for a 15-30 minute account block", silentRefusalWait)
	}
}
