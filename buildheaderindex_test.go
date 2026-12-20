package main

import "testing"

func TestCoverage(t *testing.T) {
	c := &coverage{path: t.TempDir() + "/built.txt"}
	c.add(12_000_350, 13_999_999)
	c.add(14_000_000, 15_000_000)
	for _, tc := range []struct {
		a, b uint
		want bool
	}{
		{12_000_100, 13_999_999, true}, // bounds a little earlier: within the slack
		{14_000_000, 15_050_000, true},
		{11_000_000, 13_999_999, false},
		{16_000_000, 17_999_999, false},
	} {
		if got := c.covers(tc.a, tc.b); got != tc.want {
			t.Errorf("covers(%d, %d) = %v", tc.a, tc.b, got)
		}
	}
	if !loadCoverageFrom(c.path).covers(14_000_000, 15_000_000) {
		t.Error("not read back")
	}
}
