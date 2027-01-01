package main

// Several uploads of the same post by the same poster, for example a few files posted
// again years later: the search engines list them as separate results. They are offered as
// one and joined where that completes the post.

import (
	"cmp"
	"regexp"
	"slices"
	"strings"

	"github.com/Tensai75/nzbparser"
	"github.com/Tensai75/subjectparser"
)

// maxMergedPosts bounds the NZB files loaded for one result.
const maxMergedPosts = 10

// sameUpload reports whether two subjects are likely parts of one upload: the files are
// named alike, or, where the names say nothing, both carry the header searched for.
func sameUpload(a, b string) bool {
	x, y := baseName(a), baseName(b)
	if x != "" && x == y {
		return true
	}
	header := strings.ToLower(strings.TrimSpace(args.Header))
	if header == "" || !strings.Contains(strings.ToLower(a), header) || !strings.Contains(strings.ToLower(b), header) {
		return false
	}
	// names with the header in them mean something: "show.s01e01" is not "show.s01e02"
	return !strings.Contains(x, header) && !strings.Contains(y, header)
}

var reVolume = regexp.MustCompile(`(?i)(\.vol\d+[+-]\d+|\.part\d+|\.par2|\.rar|\.r\d\d|\.7z|\.zip|\.\d{3}|\.nfo|\.sfv|\.nzb)+$`)

func baseName(subject string) string {
	s, err := subjectparser.Parse(subject)
	if err != nil {
		return ""
	}
	name := s.Filename
	if name == "" {
		name = s.Basefilename
	}
	return strings.ToLower(reVolume.ReplaceAllString(name, ""))
}

// mergeCandidates joins the results that are uploads of the same post by the same poster.
// A joined result stays at the place of its first one.
func mergeCandidates(candidates []searchCandidate) []searchCandidate {
	if !conf.Comfort.MergeSamePosterResults {
		return candidates
	}
	var out []searchCandidate
next:
	for _, c := range candidates {
		if c.poster != "" {
			for i := range out {
				if out[i].poster == c.poster && len(out[i].id)+len(c.id) <= maxMergedPosts && sameUpload(out[i].subject, c.subject) {
					out[i].id = append(slices.Clone(out[i].id), c.id...)
					continue next
				}
			}
		}
		out = append(out, c)
	}
	return out
}

// mergeNZBs joins several uploads of one post. Parts are only taken from another upload if
// they fit: an upload packed anew has the same names but other contents.
//
//   - A complete upload stays as it is, the newest of them if there are several.
//   - A newer upload of some of its files replaces these: that is why it was made.
//   - If none is complete, the fullest is filled up from the others.
func mergeNZBs(nzbs []*nzbparser.Nzb) *nzbparser.Nzb {
	nzbs = slices.Clone(nzbs)
	slices.SortStableFunc(nzbs, func(a, b *nzbparser.Nzb) int { return cmp.Compare(postDate(b), postDate(a)) })
	files := 0
	for _, n := range nzbs {
		files = max(files, n.Files.Len())
	}
	full := func(n *nzbparser.Nzb) bool {
		return n.Files.Len() == files && n.Files.Len() >= n.TotalFiles && n.Segments >= n.TotalSegments
	}
	base := slices.IndexFunc(nzbs, full)
	complete := base >= 0
	if !complete {
		base = 0
		for i, n := range nzbs {
			if n.Segments > nzbs[base].Segments {
				base = i
			}
		}
	}
	out := *nzbs[base]
	out.Files = slices.Clone(out.Files)
	for i := range out.Files {
		out.Files[i].Segments = slices.Clone(out.Files[i].Segments)
	}
	changed := false
	// the newer uploads from the oldest to the newest, so that the newest counts
	for i := base - 1; i >= 0; i-- {
		if nzbs[i].Files.Len() < files && related(&out, nzbs[i]) {
			changed = addFrom(&out, nzbs[i], true, !complete) || changed
		} else if !complete && related(&out, nzbs[i]) {
			changed = addFrom(&out, nzbs[i], false, true) || changed
		}
	}
	if !complete {
		for _, n := range nzbs[base+1:] {
			if related(&out, n) {
				changed = addFrom(&out, n, false, true) || changed
			}
		}
	}
	if changed {
		nzbparser.ScanNzbFile(&out)
		slices.SortStableFunc(out.Files, func(a, b nzbparser.NzbFile) int { return cmp.Compare(a.Number, b.Number) })
	}
	return &out
}

// postDate is the time of the first file (0 if there is none).
func postDate(n *nzbparser.Nzb) int {
	date := 0
	for _, f := range n.Files {
		if f.Date > 0 && (date == 0 || f.Date < date) {
			date = f.Date
		}
	}
	return date
}

func fileKey(f *nzbparser.NzbFile) string {
	if f.Filename != "" {
		return strings.ToLower(f.Filename)
	}
	return f.Subject
}

// related reports whether two uploads hold files of the same post: a file name in both,
// names of one series, or numbers that complement each other under the searched header.
func related(a, b *nzbparser.Nzb) bool {
	names, bases, numbers := map[string]bool{}, map[string]bool{}, map[int]bool{}
	for i := range a.Files {
		f := &a.Files[i]
		names[fileKey(f)], numbers[f.Number] = true, true
		bases[baseName(f.Subject)] = true
	}
	delete(bases, "")
	overlap, header := false, false
	for i := range b.Files {
		f := &b.Files[i]
		if names[fileKey(f)] || bases[baseName(f.Subject)] {
			return true
		}
		overlap = overlap || f.Number == 0 || numbers[f.Number]
		header = header || sameUpload(a.Files[0].Subject, f.Subject)
	}
	return header && !overlap && a.TotalFiles == b.TotalFiles && a.TotalFiles > 1
}

// sameCut: both copies of a file were cut into the same segments.
func sameCut(a, b *nzbparser.NzbFile) bool {
	if a.TotalSegments != b.TotalSegments || a.TotalSegments == 0 {
		return false
	}
	size := map[int]int{}
	for _, s := range a.Segments {
		size[s.Number] = s.Bytes
	}
	for _, s := range b.Segments {
		// (the last one may be of any size; the headers in front differ a little)
		if n := size[s.Number]; n > 0 && s.Bytes > 0 && max(n, s.Bytes)-min(n, s.Bytes) > max(n, s.Bytes)/50 {
			return false
		}
	}
	return true
}

// addFrom takes what fits from another upload: with replace its complete copies of files,
// otherwise only segments that are missing, and with add files that are missing.
func addFrom(to, from *nzbparser.Nzb, replace, add bool) bool {
	changed := false
	at, numbers := map[string]int{}, map[int]bool{}
	for i := range to.Files {
		at[fileKey(&to.Files[i])] = i
		numbers[to.Files[i].Number] = true
	}
	for _, f := range from.Files {
		i, there := at[fileKey(&f)]
		if !there {
			// a place that is taken belongs to a file with another name
			taken := from.TotalFiles == to.TotalFiles && f.Number > 0 && numbers[f.Number]
			if add && !taken && to.Files.Len() < to.TotalFiles {
				at[fileKey(&f)] = len(to.Files)
				to.Files = append(to.Files, f)
				changed = true
			}
			continue
		}
		have := &to.Files[i]
		if !sameCut(have, &f) {
			continue
		}
		first, second := have.Segments, f.Segments
		if replace && f.Segments.Len() >= f.TotalSegments {
			first, second = second, first
		}
		merged, known := slices.Clone(first), map[int]bool{}
		for _, s := range merged {
			known[s.Number] = true
		}
		for _, s := range second {
			if !known[s.Number] {
				known[s.Number] = true
				merged = append(merged, s)
			}
		}
		if slices.Equal(merged, have.Segments) {
			continue
		}
		slices.SortStableFunc(merged, func(a, b nzbparser.NzbSegment) int { return cmp.Compare(a.Number, b.Number) })
		have.Segments = merged
		for _, g := range f.Groups {
			if !slices.Contains(have.Groups, g) {
				have.Groups = append(slices.Clone(have.Groups), g)
			}
		}
		changed = true
	}
	return changed
}
