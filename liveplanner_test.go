package main

import (
	"fmt"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

func fakePlan(group string, first, last uint) *groupPlan {
	p := &groupPlan{group: group}
	p.boundaries.FirstMessage.MessageID = first
	p.boundaries.LastMessage.MessageID = last
	return p
}

// TestLivePlannerEarlyStart: the small group is handed out while the large one is still
// being looked up, as soon as the large one's window is known to be larger; a group whose
// lower bound is still small holds the search back; failed lookups come last.
func TestLivePlannerEarlyStart(t *testing.T) {
	release := make(chan struct{})
	var capSeen int32
	lp := startLivePlanner([]string{"small", "big", "broken"}, 40, func(g string, h nntpDirectSearch.BoundaryHooks) *groupPlan {
		switch g {
		case "small":
			time.Sleep(20 * time.Millisecond)
			return fakePlan(g, 1, 1000)
		case "big":
			h.Window(500, 100000) // not known to be larger yet
			time.Sleep(50 * time.Millisecond)
			h.Window(50000, 100000) // now it is
			<-release
			capSeen = h.Cap.Load()
			return fakePlan(g, 1, 60000)
		default:
			p := &groupPlan{group: g, err: fmt.Errorf("no such group")}
			return p
		}
	})
	defer lp.stop()
	t0 := time.Now()
	p := lp.next()
	if p == nil || p.group != "small" {
		t.Fatalf("first: %+v", p)
	}
	if d := time.Since(t0); d < 40*time.Millisecond {
		t.Fatalf("small handed out after %v, before big's window was known to be larger", d)
	}
	if lp.left() != 2 {
		t.Fatalf("left %d", lp.left())
	}
	lp.yield()
	close(release)
	if p := lp.next(); p == nil || p.group != "big" {
		t.Fatalf("second: %+v", p)
	}
	lp.unyield()
	if capSeen != 10 {
		t.Fatalf("lookup cap during the search: %d, want 10 (40 connections / 4 / 1 lookup)", capSeen)
	}
	if p := lp.next(); p == nil || p.err == nil {
		t.Fatalf("third: want the failed lookup, got %+v", p)
	}
	if p := lp.next(); p != nil || lp.left() != 0 {
		t.Fatalf("after all: %+v, left %d", p, lp.left())
	}
}
