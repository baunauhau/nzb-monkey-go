package main

// Header index: remembers for the base name of a post (the file name without part,
// volume and archive suffixes, or the subject without counters) one article number where
// it was seen, per server and group. A later search for that header starts right there
// instead of looking up the date and scanning. Only names seen at least twice are kept: in
// obfuscated groups most articles carry a random subject of their own, which no header
// search can find anyway (measured: 60-80 MB per group and year instead of tens of GB).
//
// Storage: <cache>/nzb-monkey-go/headers/<server>/<group>/<block>.ix2, one file per 10 M
// article numbers, records of 6 bytes sorted by hash, so a lookup is a binary search per
// file: 4 bytes of the name's FNV-64a hash and 2 bytes for the position inside the block in
// steps of 256 articles. Both are enough: a wrong hit (another name with the same 32 bits,
// about 0.4 % of the lookups for a year of a busy group) only costs a normal search, and the
// scan searches millions of articles around the position anyway.

import (
	"bytes"
	"encoding/binary"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"

	"github.com/Tensai75/nntpDirectSearch"
)

const (
	indexBlock  = 10_000_000 // article numbers per index file
	indexRecord = 6
	indexStep   = 256 // precision of the stored position
	indexExt    = ".ix2"
)

func recKey(h uint64) uint32 { return uint32(h >> 32) }

var (
	quotedName  = regexp.MustCompile(`"([^"]+)"`)
	nameSuffix  = regexp.MustCompile(`(?i)(\.vol\d+\+\d+\.par2|\.part\d+\.rar|\.(7z|zip|rar)\.\d+|\.r\d{2,3}|\.\d{3}|\.par2|\.rar|\.7z|\.zip|\.nfo|\.sfv|\.srr|\.nzb|\.mkv|\.mp4|\.avi|\.iso|\.bin|\.exe|\.jpg|\.png|\.txt)$`)
	segCounter  = regexp.MustCompile(`\s*\(\d+/\d+\)`)
	fileCounter = regexp.MustCompile(`[\[(]\s*\d+\s*(/|of)\s*\d+\s*[\])]`)
	yencWord    = regexp.MustCompile(`(?i)\byenc\b`)
)

// normName: lowercase, normalised like the header match (mangled umlauts, extra spaces).
func normName(s string) string {
	b := nntpDirectSearch.NormalizeHeader([]byte(s), nil)
	return strings.TrimSpace(strings.ToLower(string(b)))
}

func stripSuffixes(name string) string {
	for {
		n := nameSuffix.ReplaceAllString(name, "")
		if n == name {
			return n
		}
		name = n
	}
}

// subjectKeys returns the names a subject is indexed under: the base name of the quoted
// file name, and the text before it (the post's own header, e.g. "xyz - [01/14] -"), or
// without a quoted name the subject without counters.
func subjectKeys(subject string) []string {
	var keys []string
	if loc := quotedName.FindStringSubmatchIndex(subject); loc != nil {
		if k := normName(stripSuffixes(subject[loc[2]:loc[3]])); len(k) >= 4 {
			keys = append(keys, k)
		}
		prefix := fileCounter.ReplaceAllString(subject[:loc[0]], "")
		prefix = strings.Trim(prefix, " -[]")
		if k := normName(prefix); len(k) >= 4 {
			keys = append(keys, k)
		}
		return keys
	}
	s := segCounter.ReplaceAllString(subject, "")
	s = fileCounter.ReplaceAllString(s, "")
	s = yencWord.ReplaceAllString(s, "")
	if k := normName(strings.Trim(s, " -")); len(k) >= 4 {
		keys = append(keys, k)
	}
	return keys
}

// headerKeys: the names a header from a link is looked up under.
func headerKeys(header string) []string {
	if ks := subjectKeys(header); len(ks) > 0 {
		k := normName(stripSuffixes(header))
		for _, x := range ks {
			if x == k {
				return ks
			}
		}
		return append(ks, k)
	}
	return nil
}

func keyHash(k string) uint64 {
	h := fnv.New64a()
	h.Write([]byte(k))
	return h.Sum64()
}

type headerIndex struct {
	dir      string
	maxBytes int64
	mu       sync.Mutex
	size     int64 // bytes on disk, -1 = not counted yet
}

func newHeaderIndex(server string, maxMB int) *headerIndex {
	base, err := os.UserCacheDir()
	if err != nil || server == "" {
		return nil
	}
	return &headerIndex{
		dir:      filepath.Join(base, "nzb-monkey-go", "headers", unsafeName.ReplaceAllString(strings.ToLower(server), "_")),
		maxBytes: int64(maxMB) << 20,
		size:     -1,
	}
}

func (x *headerIndex) groupDir(group string) string {
	return filepath.Join(x.dir, unsafeName.ReplaceAllString(group, "_"))
}

// Size returns the bytes the index takes on disk (caller holds mu).
func (x *headerIndex) sizeLocked() int64 {
	if x.size < 0 {
		x.size = 0
		filepath.WalkDir(x.dir, func(_ string, d fs.DirEntry, err error) error {
			if err == nil && !d.IsDir() {
				if fi, err := d.Info(); err == nil {
					x.size += fi.Size()
				}
			}
			return nil
		})
	}
	return x.size
}

// Lookup returns every article number stored for one of the keys in the group.
func (x *headerIndex) Lookup(group string, keys []string) []uint {
	files, _ := filepath.Glob(filepath.Join(x.groupDir(group), "*"+indexExt))
	var out []uint
	for _, k := range keys {
		h := recKey(keyHash(k))
		for _, f := range files {
			block, err := strconv.ParseUint(strings.TrimSuffix(filepath.Base(f), indexExt), 10, 64)
			if err != nil {
				continue
			}
			for _, off := range lookupFile(f, h) {
				out = append(out, uint(block*indexBlock)+off*indexStep+indexStep/2)
			}
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i] < out[j] })
	return out
}

// lookupFile returns the stored positions (in indexStep units) of hash h.
func lookupFile(path string, h uint32) []uint {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return nil
	}
	n := int(fi.Size() / indexRecord)
	var rec [indexRecord]byte
	at := func(i int) (uint32, uint, bool) {
		if _, err := f.ReadAt(rec[:], int64(i)*indexRecord); err != nil {
			return 0, 0, false
		}
		return binary.LittleEndian.Uint32(rec[:4]), uint(binary.LittleEndian.Uint16(rec[4:])), true
	}
	i := sort.Search(n, func(i int) bool {
		k, _, ok := at(i)
		return !ok || k >= h
	})
	var out []uint
	for ; i < n; i++ {
		k, a, ok := at(i)
		if !ok || k != h {
			break
		}
		out = append(out, a)
	}
	return out
}

// Add stores hash -> article entries, merged into the block files (a newer observation of
// the same name in the same block replaces the older one: it may have seen more of the
// post). Returns how many names were new; nothing is written once the index has reached its
// size limit.
func (x *headerIndex) Add(group string, entries map[uint64]uint) (added int, full bool, err error) {
	x.mu.Lock()
	defer x.mu.Unlock()
	blocks := map[uint64]map[uint32]uint16{}
	for h, a := range entries {
		b := uint64(a) / indexBlock
		if blocks[b] == nil {
			blocks[b] = map[uint32]uint16{}
		}
		blocks[b][recKey(h)] = uint16((uint64(a) % indexBlock) / indexStep)
	}
	dir := x.groupDir(group)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return 0, false, err
	}
	for b, add := range blocks {
		if x.maxBytes > 0 && x.sizeLocked() >= x.maxBytes {
			return added, true, nil
		}
		path := filepath.Join(dir, strconv.FormatUint(b, 10)+indexExt)
		old, _ := os.ReadFile(path)
		recs := map[uint32]uint16{}
		for i := 0; i+indexRecord <= len(old); i += indexRecord {
			recs[binary.LittleEndian.Uint32(old[i:])] = binary.LittleEndian.Uint16(old[i+4:])
		}
		n, changed := 0, false
		for h, a := range add {
			old, ok := recs[h]
			if !ok {
				n++
			}
			if !ok || old != a {
				recs[h] = a
				changed = true
			}
		}
		if !changed {
			continue
		}
		keys := make([]uint32, 0, len(recs))
		for h := range recs {
			keys = append(keys, h)
		}
		sort.Slice(keys, func(i, j int) bool { return keys[i] < keys[j] })
		var buf bytes.Buffer
		buf.Grow(len(keys) * indexRecord)
		var rec [indexRecord]byte
		for _, h := range keys {
			binary.LittleEndian.PutUint32(rec[:4], h)
			binary.LittleEndian.PutUint16(rec[4:], recs[h])
			buf.Write(rec[:])
		}
		tmp, err := os.CreateTemp(dir, ".tmp-*")
		if err != nil {
			return added, false, err
		}
		if _, err := tmp.Write(buf.Bytes()); err != nil {
			tmp.Close()
			os.Remove(tmp.Name())
			return added, false, err
		}
		tmp.Close()
		if err := os.Rename(tmp.Name(), path); err != nil {
			os.Remove(tmp.Name())
			return added, false, err
		}
		x.size += int64(buf.Len() - len(old))
		added += n
	}
	return added, false, nil
}

// indexCollector gathers the names of the subjects a scan reads and stores those seen at
// least twice when flushed, at the middle of the articles they were seen in: a later scan
// starting there reaches both ends of the post soonest (the first article would leave half
// of a scan outward from it in front of the post). It flushes on its own when
// it holds too many names, to bound the memory.
type indexCollector struct {
	ix    *headerIndex
	group string
	limit int
	mu    sync.Mutex
	seen  map[uint64]indexEntry
	added int
	full  bool
}

type indexEntry struct {
	lo, hi uint
	count  uint32
}

func newIndexCollector(ix *headerIndex, group string) *indexCollector {
	return &indexCollector{ix: ix, group: group, limit: 4_000_000, seen: map[uint64]indexEntry{}}
}

func (c *indexCollector) Sink(num uint, subject []byte) {
	keys := subjectKeys(string(subject))
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, k := range keys {
		h := keyHash(k)
		e := c.seen[h]
		if e.count == 0 || num < e.lo {
			e.lo = num
		}
		if num > e.hi {
			e.hi = num
		}
		e.count++
		c.seen[h] = e
	}
	if len(c.seen) >= c.limit {
		c.flushLocked()
	}
}

func (c *indexCollector) Flush() (added int, full bool, err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	err = c.flushLocked()
	return c.added, c.full, err
}

func (c *indexCollector) flushLocked() error {
	entries := map[uint64]uint{}
	for h, e := range c.seen {
		if e.count >= 2 {
			entries[h] = e.lo + (e.hi-e.lo)/2
		}
	}
	c.seen = map[uint64]indexEntry{}
	if len(entries) == 0 || c.full {
		return nil
	}
	n, full, err := c.ix.Add(c.group, entries)
	c.added += n
	c.full = c.full || full
	return err
}
