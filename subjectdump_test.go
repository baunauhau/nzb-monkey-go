package main

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"
)

// the subject dump stops at NZB_MONKEY_DUMP_MAX_MB instead of filling the disk
func TestSubjectDumpLimit(t *testing.T) {
	path := filepath.Join(t.TempDir(), "dump.tsv")
	t.Setenv("NZB_MONKEY_DUMP_SUBJECTS", path)
	t.Setenv("NZB_MONKEY_DUMP_MAX_MB", "1")
	sink := subjectDump()
	if sink == nil {
		t.Fatal("no sink")
	}
	subject := bytes.Repeat([]byte("x"), 100)
	for i := range 50000 { // ~5 MB
		sink(uint(i), subject)
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if st.Size() < 1<<20 || st.Size() > 1<<20+200 {
		t.Fatalf("dump has %d bytes, want just over 1 MB", st.Size())
	}
}
