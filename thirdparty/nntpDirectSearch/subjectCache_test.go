package nntpDirectSearch

import (
	"fmt"
	"testing"

	"github.com/Tensai75/subjectparser"
)

// The cache must return exactly what the parser does, for every form of counter.
func TestSubjectCacheLikeParser(t *testing.T) {
	forms := []string{
		`[01/13] - "SECRET.part01.rar" yEnc (%d/40)`,
		`SECRET [3/12] "some.show.r01" yEnc (%d/40) 123456`,
		`(03/12) "some.show.r01" yEnc (%d/40)`,
		`"some.show.vol003+04.par2" yEnc (%d/40)`,
		`some.show.r01 (%d/40)`,
		`File 3 of 12 "some.show.r01" yEnc (%d/40)`,
		`[90,15 GB] [001/313] - "ANF.par2" yEnc (%d/40) [1/2]`,
		`a/b "some.show.r01" yEnc (%d/40) and/or more`,
		`"some.show.r01" yEnc [%d/40]`,
		`(%d/40) "some.show.r01" yEnc`,
		`[1/2] [3/4] (5/6) "x.r01" (%d/40)`,
		`"x.r01" yEnc (%d/0)`,
		`"x.r01" yEnc ( %d/40)`,
		`no counter %d`,
		`  "spaces around.r01" yEnc (%d/40)  `,
		`"ümlaut – dash.r01" yEnc (%d/40)`,
		`(%d/40)`,
	}
	c := &subjectCache{}
	for _, form := range forms {
		for _, n := range []int{3, 1, 0, 2, 12, 39, 40, 41, 100, 3} {
			s := fmt.Sprintf(form, n)
			want, wantErr := subjectparser.Parse(s)
			got, uncounted, err := c.parse(s)
			if got != want || uncounted != noFileCount(s) || (err == nil) != (wantErr == nil) {
				t.Errorf("%q:\n got %+v %v\nwant %+v %v", s, got, err, want, wantErr)
			}
		}
	}
	if len(c.m) == 0 {
		t.Error("nothing was cached")
	}
}
