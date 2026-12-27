package main

import (
	"strings"
	"testing"
	"time"

	"github.com/Tensai75/nntpDirectSearch"
)

// TestWindowBeyondRetention: a window whose first article is dated after its end is
// reported as beyond the server's header retention; any other window is searched.
func TestWindowBeyondRetention(t *testing.T) {
	end := time.Date(2023, 3, 1, 12, 0, 0, 0, time.UTC)
	msg := func(d time.Time) nntpDirectSearch.BoundariesScannerResultMessage {
		return nntpDirectSearch.BoundariesScannerResultMessage{MessageID: 1, Date: d}
	}
	if err := windowBeyondRetention("alt.binaries.test", msg(end.Add(-time.Hour)), end); err != nil {
		t.Fatalf("articles in the window: %v", err)
	}
	if err := windowBeyondRetention("alt.binaries.test", msg(time.Time{}), end); err != nil {
		t.Fatalf("unknown date: %v", err)
	}
	err := windowBeyondRetention("alt.binaries.test", msg(time.Date(2024, 5, 31, 8, 0, 0, 0, time.UTC)), end)
	if err == nil || !strings.Contains(err.Error(), "retention") || !strings.Contains(err.Error(), "2024") {
		t.Fatalf("window before the oldest header: %v", err)
	}
}
