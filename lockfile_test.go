package main

import (
	"os/user"
	"strings"
	"testing"
)

// TestLockFileName: the direct search lock file is per user (shared temp dir).
func TestLockFileName(t *testing.T) {
	u, err := user.Current()
	if err != nil {
		t.Skip(err)
	}
	if got := lockFileName(); got != "directSearch-"+u.Uid+".lock" || strings.ContainsAny(got, `/\`) {
		t.Fatalf("lock file %q", got)
	}
}
