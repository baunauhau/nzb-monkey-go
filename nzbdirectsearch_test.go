package main

import (
	"errors"
	"testing"
	"time"

	"github.com/Tensai75/fslock"
	"github.com/Tensai75/nntpDirectSearch"
)

// acquireLock must acquire, release and re-acquire the lock file
func TestAcquireLock(t *testing.T) {
	tempPath = t.TempDir()

	lock, err := acquireLock()
	if err != nil {
		t.Fatalf("acquireLock: %v", err)
	}

	// while held, a second lock on the same file must report ErrLocked
	second := fslock.New(directSearchLockPath())
	if err := second.TryLock(); !errors.Is(err, fslock.ErrLocked) {
		t.Errorf("second TryLock err = %v, want ErrLocked", err)
	}

	if err := lock.Unlock(); err != nil {
		t.Fatalf("unlock: %v", err)
	}

	// after release, acquiring must succeed again
	lock2, err := acquireLock()
	if err != nil {
		t.Fatalf("re-acquire: %v", err)
	}
	if err := lock2.Unlock(); err != nil {
		t.Fatalf("unlock after re-acquire: %v", err)
	}
}

// directSearchServerList must fall back to the flat DIRECTSEARCH fields when
// no imported server list is present, and prefer the list when it is.
func TestDirectSearchServerList(t *testing.T) {
	defer func() { conf = Configuration{} }()

	conf.Directsearch = DirectSearch{
		Host:        "flat.example",
		Port:        119,
		Username:    "u",
		Password:    "p",
		Connections: 10,
	}
	list := directSearchServerList()
	if len(list) != 1 {
		t.Fatalf("expected single flat server, got %d", len(list))
	}
	if list[0].Host != "flat.example" || list[0].Port != 119 || list[0].Connections != 10 {
		t.Fatalf("flat server entry not populated from config: %+v", list[0])
	}

	conf.Directsearch.Servers = []UsenetServer{
		{Host: "a.example", Port: 563},
		{Host: "b.example", Port: 563},
	}
	list = directSearchServerList()
	if len(list) != 2 || list[0].Host != "a.example" || list[1].Host != "b.example" {
		t.Fatalf("imported server list not used: %+v", list)
	}
}

// validateUsenetServer must reject incomplete entries and apply the default
// connection count.
func TestValidateUsenetServer(t *testing.T) {
	bad := []UsenetServer{
		{},
		{Host: "h", Username: "u"},
		{Host: "h", Username: "u", Password: "p", Port: 0},
		{Host: "h", Username: "u", Password: "p", Port: 70000},
	}
	for i, s := range bad {
		if err := validateUsenetServer(&s); err == nil {
			t.Fatalf("server %d accepted: %+v", i, s)
		}
	}
	good := UsenetServer{Host: "h", Username: "u", Password: "p", Port: 563}
	if err := validateUsenetServer(&good); err != nil {
		t.Fatalf("valid server rejected: %v", err)
	}
	if good.Connections != 20 {
		t.Fatalf("default connections not applied: %d", good.Connections)
	}
}

func TestCenterMessage(t *testing.T) {
	t0 := time.Date(2026, 12, 1, 0, 0, 0, 0, time.UTC)
	b := nntpDirectSearch.BoundariesScannerResult{
		FirstMessage: nntpDirectSearch.BoundariesScannerResultMessage{MessageID: 1000, Date: t0},
		LastMessage:  nntpDirectSearch.BoundariesScannerResultMessage{MessageID: 2000, Date: t0.Add(10 * time.Hour)},
	}
	for _, c := range []struct {
		at   time.Time
		want uint
	}{
		{t0.Add(5 * time.Hour), 1500},
		{t0.Add(9 * time.Hour), 1900},
		{t0.Add(-time.Hour), 1000},     // before the window: its start
		{t0.Add(20 * time.Hour), 2000}, // after it: its end
	} {
		if got := centerMessage(b, c.at.Unix()); got != c.want {
			t.Errorf("centerMessage at %v = %d, want %d", c.at, got, c.want)
		}
	}
	b.LastMessage.Date = t0 // unusable dates: the middle
	if got := centerMessage(b, t0.Unix()); got != 1500 {
		t.Errorf("same dates: %d, want 1500", got)
	}
}
