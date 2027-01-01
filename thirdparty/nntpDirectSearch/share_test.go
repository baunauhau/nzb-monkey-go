package nntpDirectSearch

import (
	"testing"
	"time"
)

// grab takes as many connections as the lane gets.
func grab(l *ShareLane, pending bool, sample int) int {
	n := 0
	for l.acquire(pending, sample) {
		n++
		if sample > 0 {
			sample--
		}
	}
	return n
}

func TestConnShare(t *testing.T) {
	old := time.Now().Add(-time.Minute)
	t.Run("the first scan comes first", func(t *testing.T) {
		s := NewConnShare(40)
		a, b := s.Lane(), s.Lane()
		if n := grab(b, true, 50); n != 0 {
			t.Errorf("the second got %d connections, want none", n)
		}
		if n := grab(a, true, 50); n != 40 {
			t.Errorf("the first got %d connections, want all", n)
		}
	})
	t.Run("what the first has no work for goes on", func(t *testing.T) {
		s := NewConnShare(40)
		a, b := s.Lane(), s.Lane()
		grab(b, true, 0)
		if n := grab(a, false, 0); n != 20 {
			t.Errorf("copies at the end of the first: %d, want half", n)
		}
		if n := grab(b, true, 0); n != 15 {
			t.Errorf("the second got %d, want the rest but an eighth", n)
		}
	})
	t.Run("samples next to a long scan", func(t *testing.T) {
		s := NewConnShare(40)
		a, b := s.Lane(), s.Lane()
		a.started = old
		grab(a, true, 0)
		grab(b, true, 50) // asks: all taken
		a.busy -= 30
		if n := grab(a, true, 0); n != 10 {
			t.Errorf("the first took %d more, want 10: half is for the samples", n)
		}
		if n := grab(b, true, 50); n != 15 {
			t.Errorf("the second got %d for its samples, want 15", n)
		}
		b.busy = 0
		if n := grab(b, true, 0); n != 0 {
			t.Errorf("the second got %d after its samples, want none", n)
		}
	})
	t.Run("the post's group comes first", func(t *testing.T) {
		s := NewConnShare(40)
		a, b := s.Lane(), s.Lane()
		a.started = old
		b.setHit()
		if n := grab(a, true, 50); n != 0 {
			t.Errorf("the group without the post got %d, want none", n)
		}
		if n := grab(b, true, 0); n != 40 {
			t.Errorf("the post's group got %d, want all", n)
		}
	})
	t.Run("when to start another", func(t *testing.T) {
		s := NewConnShare(40)
		a := s.Lane()
		grab(a, true, 5)
		if s.Spare() {
			t.Error("another scan right at the start")
		}
		s.lastStart = old
		if s.Spare() {
			t.Error("another scan although the first has work and is young")
		}
		a.started = old
		if !s.Spare() {
			t.Error("no other scan next to a long one")
		}
		a.setHit()
		if s.Spare() {
			t.Error("another scan although the post was found")
		}
		grab(a, false, 0)
		if s.Spare() {
			t.Error("another scan although the post's group is still being read")
		}
		a.End()
		if a.busy = 0; !s.Spare() || a.Hit() {
			t.Error("an ended scan still counts")
		}
	})
}

// A group the server does not answer must not hold up the one that has the post.
func TestFastScansShareConnections(t *testing.T) {
	hung, good := newFakeNNTP(), newFakeNNTP()
	hung.total, good.total = 40_000, 40_000
	hung.hangChunk = 10_001
	hung.hits, good.hits = nil, map[int]string{}
	for i := 1; i <= 9; i++ {
		good.hits[20_000+i] = `[1/1] - "SECRET.rar" yEnc (` + string(rune('0'+i)) + `/9)`
	}
	a, stopA := newTestSearch(t, hung)
	defer stopA()
	b, stopB := newTestSearch(t, good)
	defer stopB()
	share := NewConnShare(int(a.config.Connections))
	la, lb := share.Lane(), share.Lane()
	stop, done := make(chan struct{}), make(chan error, 1)
	go func() {
		_, err := a.FastMessageScanner("SECRET", 1, 40_000, FastScanOptions{Center: 20_000, StopWhenComplete: true, Lane: la, Stop: stop}, nil)
		la.End()
		done <- err
	}()
	t0 := time.Now()
	nzbs, err := b.FastMessageScanner("SECRET", 1, 40_000, FastScanOptions{Center: 20_000, StopWhenComplete: true, Lane: lb}, nil)
	lb.End()
	if err != nil || len(nzbs) != 1 {
		t.Fatalf("%d posts, %v, want 1", len(nzbs), err)
	}
	if d := time.Since(t0); d > 3*time.Second {
		t.Errorf("found after %s, want right away", d)
	}
	close(stop)
	select {
	case err := <-done:
		if err != nil {
			t.Errorf("stopped scan: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Error("the stopped scan goes on")
	}
	for end := time.Now().Add(4 * time.Second); ; time.Sleep(20 * time.Millisecond) {
		share.mu.Lock()
		busy := la.busy + lb.busy
		share.mu.Unlock()
		if busy == 0 {
			break
		}
		if time.Now().After(end) {
			t.Fatalf("%d connections never given back", busy)
		}
	}
}
