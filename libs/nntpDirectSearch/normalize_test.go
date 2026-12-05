package nntpDirectSearch

import "testing"

func TestNormalizeHeader(t *testing.T) {
	m := newHeaderMatcher("Example Deutsche Hörbuch-Sammlung – 2023")
	for _, subj := range []string{
		`(001/154) - Description - "Example Deutsche Hrbuch-Sammlung  2023.par2" - 43,14 GB - yEnc (1/1)`, // as posted
		`"example deutsche hörbuch-sammlung – 2023.part01.rar" yEnc (1/99)`,                               // UTF-8
		"\"Example Deutsche H\xf6rbuch-Sammlung \x96 2023.rar\" yEnc (1/9)",                               // Latin-1 / cp1252
	} {
		if !m.match([]byte(subj)) {
			t.Errorf("no match: %q", subj)
		}
	}
	if m.match([]byte(`"Example Deutsche Hrbuch-Sammlung 2022.par2"`)) {
		t.Error("matched a different year")
	}
	if got := string(NormalizeHeader([]byte("  A\tB  –  C "), nil)); got != "a b c" {
		t.Errorf("NormalizeHeader: %q", got)
	}
}
