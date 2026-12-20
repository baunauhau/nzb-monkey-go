package main

import (
	"fmt"
	"reflect"
	"testing"
)

func TestSubjectKeys(t *testing.T) {
	for _, tc := range []struct {
		subject string
		want    []string
	}{
		{`abcdefghij - [01/14] - "SecretName123.par2" - 126,06 MB - yEnc (1/1)`, []string{"secretname123", "abcdefghij"}},
		{`abcdefghij - [02/14] - "SecretName123.part01.rar" - 126,06 MB - yEnc (3/69)`, []string{"secretname123", "abcdefghij"}},
		{`[097/182] "Some.Movie.2020.7z.097" (669/732)`, []string{"some.movie.2020"}},
		{`[03/40] "SecretName123.vol07+08.par2" yEnc (1/9)`, []string{"secretname123"}},
		{`RandomSubjectWithoutQuotes yEnc (12/99)`, []string{"randomsubjectwithoutquotes"}},
		{`(1/2)`, nil},
	} {
		if got := subjectKeys(tc.subject); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: got %q, want %q", tc.subject, got, tc.want)
		}
	}
	if got := headerKeys("SecretName123"); !reflect.DeepEqual(got, []string{"secretname123"}) {
		t.Errorf("headerKeys: %q", got)
	}
}

// names seen once are not stored, names seen twice with their lowest article; a lookup
// finds them, a second flush adds nothing twice; the size limit stops writing
func TestHeaderIndex(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir()) // macOS: UserCacheDir under HOME
	ix := newHeaderIndex("news.example.com:563", 100)
	c := newIndexCollector(ix, "alt.binaries.test")
	for i := uint(0); i < 3; i++ {
		c.Sink(5_000_100+i, []byte(fmt.Sprintf(`[%d/3] "SecretName123.part%d.rar" yEnc (1/5)`, i+1, i+1)))
	}
	for i := uint(0); i < 1000; i++ {
		c.Sink(12_000_000+i, []byte(fmt.Sprintf(`[1/1] "random%08d" yEnc (1/1)`, i)))
	}
	c.Sink(19_999_999, []byte(`[1/2] "OtherPost999.rar" yEnc (1/2)`))
	c.Sink(20_000_001, []byte(`[2/2] "OtherPost999.r00" yEnc (1/2)`)) // other block
	added, full, err := c.Flush()
	if err != nil || full || added != 2 {
		t.Fatalf("added %d, full %v, err %v; want 2 names", added, full, err)
	}
	// positions are stored in steps of indexStep articles
	near := func(got []uint, want uint) bool {
		return len(got) == 1 && absDiffUint(got[0], want) <= indexStep
	}
	// stored at the middle of the articles the name was seen in (5_000_100..5_000_102)
	if got := ix.Lookup("alt.binaries.test", headerKeys("SecretName123")); !near(got, 5_000_101) {
		t.Fatalf("lookup: %v", got)
	}
	if got := ix.Lookup("alt.binaries.test", headerKeys("OtherPost999")); !near(got, 20_000_000) {
		t.Fatalf("lookup across blocks: %v", got)
	}
	if got := ix.Lookup("alt.binaries.test", headerKeys("random00000001")); len(got) != 0 {
		t.Fatalf("a name seen once was stored: %v", got)
	}
	if got := ix.Lookup("alt.binaries.other", headerKeys("SecretName123")); len(got) != 0 {
		t.Fatalf("other group: %v", got)
	}
	// the same again: nothing new
	c2 := newIndexCollector(ix, "alt.binaries.test")
	c2.Sink(5_000_100, []byte(`[1/3] "SecretName123.part1.rar" yEnc (1/5)`))
	c2.Sink(5_000_101, []byte(`[2/3] "SecretName123.part2.rar" yEnc (1/5)`))
	if added, _, _ := c2.Flush(); added != 0 {
		t.Fatalf("stored twice: %d", added)
	}
	// a newer observation replaces the position
	c4 := newIndexCollector(ix, "alt.binaries.test")
	c4.Sink(5_400_000, []byte(`[1/3] "SecretName123.part1.rar" yEnc (1/5)`))
	c4.Sink(5_600_000, []byte(`[3/3] "SecretName123.part3.rar" yEnc (1/5)`))
	c4.Flush()
	if got := ix.Lookup("alt.binaries.test", headerKeys("SecretName123")); !near(got, 5_500_000) {
		t.Fatalf("not replaced: %v", got)
	}

	// limit: a full index stores nothing more
	small := newHeaderIndex("news.example.com:563", 1)
	small.maxBytes = 2 * indexRecord // two records
	c3 := newIndexCollector(small, "alt.binaries.test")
	for i := uint(0); i < 10; i++ {
		name := fmt.Sprintf(`"Name%04d.rar" (1/2)`, i)
		c3.Sink(i*indexBlock, []byte(name)) // one block per name
		c3.Sink(i*indexBlock+1, []byte(name))
	}
	added, full, _ = c3.Flush()
	if !full || added >= 10 {
		t.Fatalf("limit: added %d, full %v", added, full)
	}
}
