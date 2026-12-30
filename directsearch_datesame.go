package main

// Same numbering: two hosts of one provider (e.g. one in Europe and one in
// America) can share one spool and so the same article numbers: the date
// points of one are valid for the other, those of another provider never.
// Such pairs are kept in <cache root>/same-numbering.txt ("a b why" per line,
// the server keys of the two), found from their points (compareNumbering) or
// set in the configuration (dates_as).
//
// Ported from nzblnk-turbo internal/index/same.go (baunauhau/nzblnk-turbo
// commit a123aa9259).

import (
	"bufio"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"

	"github.com/Tensai75/nntpDirectSearch"
)

const sameNumberingFile = "same-numbering.txt"

var sameMu sync.Mutex

// sameNumbering returns, per server key, the other keys with the same
// numbering (pairs taken both ways and through each other).
func sameNumbering(dir string) map[string][]string {
	direct := map[string][]string{}
	f, err := os.Open(filepath.Join(dir, sameNumberingFile))
	if err == nil {
		sc := bufio.NewScanner(f)
		for sc.Scan() {
			fs := strings.Fields(sc.Text())
			if len(fs) >= 2 && !strings.HasPrefix(fs[0], "#") && fs[0] != fs[1] {
				a, b := strings.ToLower(fs[0]), strings.ToLower(fs[1])
				direct[a] = append(direct[a], b)
				direct[b] = append(direct[b], a)
			}
		}
		f.Close()
	}
	out := map[string][]string{}
	for start := range direct {
		seen := map[string]bool{start: true}
		todo := []string{start}
		for len(todo) > 0 {
			x := todo[0]
			todo = todo[1:]
			for _, y := range direct[x] {
				if !seen[y] {
					seen[y] = true
					out[start] = append(out[start], y)
					todo = append(todo, y)
				}
			}
		}
		sort.Strings(out[start])
	}
	return out
}

// addSameNumbering records that a and b count alike (why: how it was found);
// false if known.
func addSameNumbering(dir, a, b, why string) (bool, error) {
	a, b = strings.ToLower(a), strings.ToLower(b)
	if a == b {
		return false, nil
	}
	sameMu.Lock()
	defer sameMu.Unlock()
	for _, x := range sameNumbering(dir)[a] {
		if x == b {
			return false, nil
		}
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return false, err
	}
	f, err := os.OpenFile(filepath.Join(dir, sameNumberingFile), os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o644)
	if err != nil {
		return false, err
	}
	defer f.Close()
	_, err = fmt.Fprintf(f, "%s %s %s\n", a, b, strings.ReplaceAll(why, "\n", " "))
	return err == nil, err
}

// numberingVerdict of compareNumbering.
type numberingVerdict int

const (
	numberingUndecided numberingVerdict = iota
	numberingSame
	numberingDifferent
)

func (v numberingVerdict) String() string {
	return [...]string{"undecided", "same numbering", "different"}[v]
}

// The limits of compareNumbering. This cache keeps one point per day, so the
// article numbers of one day are compared instead of interpolating dates
// (nzblnk-turbo's offsetMinutes wants hours-spaced points). Per group the
// median article offset of the days both folders contain, normalized by the
// daily article volume: measured on production data (2026-12-30), two hosts
// of one provider scored 0.02-0.30, different providers 118-534. A group
// counts with at least compareMinDays common days, a verdict needs
// compareAllDays in total.
const (
	sameRelOffset      = 2.0
	differentRelOffset = 10.0
	compareMinDays     = 10
	compareAllDays     = 30
)

// compareNumbering tells from the date points of two server folders whether
// they count alike; n is the number of days compared.
func compareNumbering(dir, a, b string) (v numberingVerdict, n int) {
	files, _ := filepath.Glob(filepath.Join(dir, a, "*.txt"))
	same, diff := 0, 0
	for _, f := range files {
		_, daysA := readDateCacheFile(f)
		_, daysB := readDateCacheFile(filepath.Join(dir, b, filepath.Base(f)))
		if len(daysA) < 3 || len(daysB) < 3 {
			continue
		}
		vol := dailyVolume(daysA)
		if vol <= 0 {
			vol = dailyVolume(daysB)
		}
		if vol <= 0 {
			continue
		}
		var offsets []float64
		for d, pa := range daysA {
			if pb, ok := daysB[d]; ok {
				if o := pa.Article - pb.Article; o < 0 {
					offsets = append(offsets, float64(-o))
				} else {
					offsets = append(offsets, float64(o))
				}
			}
		}
		if len(offsets) < compareMinDays {
			continue
		}
		n += len(offsets)
		sort.Float64s(offsets)
		switch rel := offsets[len(offsets)/2] / vol; {
		case rel <= sameRelOffset:
			same++
		case rel >= differentRelOffset:
			diff++
		}
	}
	switch {
	case diff > 0:
		return numberingDifferent, n
	case same > 0 && n >= compareAllDays:
		return numberingSame, n
	}
	return numberingUndecided, n
}

// dailyVolume estimates the articles posted per day from the median
// consecutive-day article delta (day gaps of at most 3 count, so a weekend
// hole does not look like triple volume).
func dailyVolume(days map[int64]nntpDirectSearch.DatePoint) float64 {
	ds := make([]int64, 0, len(days))
	for d := range days {
		ds = append(ds, d)
	}
	sort.Slice(ds, func(i, j int) bool { return ds[i] < ds[j] })
	var deltas []float64
	for i := 1; i < len(ds); i++ {
		if gap := ds[i] - ds[i-1]; gap >= 1 && gap <= 3 {
			if delta := days[ds[i]].Article - days[ds[i-1]].Article; delta > 0 {
				deltas = append(deltas, float64(delta)/float64(gap))
			}
		}
	}
	if len(deltas) == 0 {
		return 0
	}
	sort.Float64s(deltas)
	return deltas[len(deltas)/2]
}

// detectSameNumbering compares every two server folders not known to count
// alike and records those that do; it returns them.
func detectSameNumbering(dir string) [][2]string {
	svs, _ := os.ReadDir(dir)
	var names []string
	for _, sv := range svs {
		if sv.IsDir() && !strings.HasPrefix(sv.Name(), ".") {
			names = append(names, sv.Name())
		}
	}
	known := sameNumbering(dir)
	var found [][2]string
	for i := range names {
		for j := i + 1; j < len(names); j++ {
			a, b := names[i], names[j]
			if containsString(known[a], b) {
				continue
			}
			if v, n := compareNumbering(dir, a, b); v == numberingSame {
				if ok, _ := addSameNumbering(dir, a, b, fmt.Sprintf("points (%d compared)", n)); ok {
					found = append(found, [2]string{a, b})
				}
			}
		}
	}
	return found
}

func containsString(l []string, s string) bool {
	for _, x := range l {
		if x == s {
			return true
		}
	}
	return false
}

// datesAsServerKey resolves a dates_as token ("host" or "host:port") against
// the configured servers and returns the matching server's cache key.
func datesAsServerKey(token string, servers []UsenetServer) (string, bool) {
	host, port, hasPort := strings.Cut(strings.ToLower(strings.TrimSpace(token)), ":")
	for _, s := range servers {
		if strings.ToLower(s.Host) != host {
			continue
		}
		if hasPort && fmt.Sprint(s.Port) != port {
			continue
		}
		return namespaceKey(fmt.Sprintf("%s:%d", strings.ToLower(s.Host), s.Port)), true
	}
	return "", false
}

// applyDatesAsConfig records configured dates_as pairs. The value is a
// space-separated list of pairs: each two tokens name two servers that share
// the same article numbering.
func applyDatesAsConfig(root string, servers []UsenetServer) {
	fields := strings.Fields(conf.Directsearch.DatesAs)
	if len(fields)%2 != 0 {
		Log.Warn("dates_as needs pairs of servers - the last entry '%s' has no partner", fields[len(fields)-1])
	}
	for i := 0; i+1 < len(fields); i += 2 {
		a, okA := datesAsServerKey(fields[i], servers)
		b, okB := datesAsServerKey(fields[i+1], servers)
		if !okA || !okB {
			Log.Warn("dates_as: '%s %s' does not match two configured servers", fields[i], fields[i+1])
			continue
		}
		if ok, err := addSameNumbering(root, a, b, "configuration (dates_as)"); err != nil {
			Log.Warn("dates_as: %v", err)
		} else if ok {
			Log.Info("dates_as: servers '%s' and '%s' share article numbering", fields[i], fields[i+1])
		}
	}
}

// runSameNumberingDetection records configured same-numbering pairs and finds
// new ones from the cached points, once per cache root and process.
var sameDetectMu sync.Mutex
var sameDetectDone = map[string]bool{}

func runSameNumberingDetection(root string) {
	sameDetectMu.Lock()
	if sameDetectDone[root] {
		sameDetectMu.Unlock()
		return
	}
	sameDetectDone[root] = true
	sameDetectMu.Unlock()
	applyDatesAsConfig(root, directSearchServerList())
	for _, p := range detectSameNumbering(root) {
		Log.Info("Date cache: servers '%s' and '%s' share article numbering - sharing date points", p[0], p[1])
	}
}
