# nntpDirectSearch

A Go library to find a post on an NNTP server and build its NZB from the article headers.
It turns dates into article numbers, scans the subjects outward from the article of a
given date, stops at the first complete post and fetches the full overview lines only for
the articles of that post.

This is the turbo version used by the nzb-monkey-go fork; how and why it works this way is
described in [docs/turbo.md](../../docs/turbo.md) and [docs/ideas.md](../../docs/ideas.md).

## Features

- **Date → article number** (`FastBoundaries`): every connection probes one article date at
  a time, each answer places the next probe; bracket ends are checked with the median of
  5 dates. Slow probes are sent again on another connection.
- **Subject scan** (`FastMessageScanner`): `XHDR Subject` in chunks of 5,000 articles,
  gzip-compressed where the server supports it, ordered by distance to a start article,
  with probing on a grid for large posts, hedging of slow chunks and an early stop.
- **Overviews only for the hits**, read in parallel; a straggling range is taken over from
  its last line by an idle connection.
- **Header normalisation** (`NormalizeHeader`): ASCII lower case, non-ASCII bytes dropped,
  whitespace collapsed, so mangled umlauts and dashes still match.
- **Date cache** (`SetDateCache`, `BuildDateCache`): optional storage of article dates
  between searches.
- **Progress counters, events and stats**, cancellable via a context, non-blocking debug
  log channel.

## Dependencies

- `github.com/Tensai75/nntpPool` - NNTP connection pool
- `github.com/Tensai75/nntp` - NNTP protocol (with `XHDR`/`XOVER` compression)
- `github.com/Tensai75/nzbparser` - NZB generation
- `github.com/Tensai75/subjectparser` - file and segment counters in subjects

## Usage

```go
pool, err := nntpPool.New(&nntpPool.Config{
	Host: "news.example.com", Port: 563, SSL: true, User: user, Pass: pass,
	MaxConns: 20, Compression: true, // compression is used only if the server offers it
}, 0)
if err != nil {
	log.Fatal(err)
}
ds, err := nntpDirectSearch.New(pool, ctx)
if err != nil {
	log.Fatal(err)
}
err = ds.SetConfig(nntpDirectSearch.DirectSearchConfig{
	Connections:                20,
	OverviewTimeout:            5,    // seconds
	OverviewRetries:            3,    // a chunk is given up after this many failures
	BoundariesScannerTolerance: 15,   // seconds: a date bracket this narrow counts as found
	FastBoundariesMinSpan:      5000, // or one this many articles wide (0 = tolerance only)
})
go func() {
	for msg := range ds.Log {
		log.Println("[DEBUG]", msg)
	}
}()
if err := ds.SwitchToGroup("alt.binaries.example"); err != nil {
	log.Fatal(err)
}
```

### Search window: dates to article numbers

```go
posted := time.Date(2026, 12, 1, 18, 0, 0, 0, time.UTC)
targets := []time.Time{posted.Add(-72 * time.Hour), posted, posted.Add(72 * time.Hour)}
res, err := ds.FastBoundaries(targets, 15*time.Second, nil)
// res[i].Low / res[i].High: the last article before and the first after targets[i]
first, center, last := res[0].Low.MessageID, res[1].Low.MessageID, res[2].High.MessageID
```

`FastBoundariesInGroupWith(group, targets, tolerance, conns, hooks)` does the same in a given
group with a share of the connections, so several groups can be looked up at the same time.
`BoundaryHooks.Window` reports bounds of the window size as they narrow,
`BoundaryHooks.Cap` lowers the connections while the lookup runs.

### Finding the post

```go
nzbs, err := ds.FastMessageScanner("Some.Post.Name", first, last, nntpDirectSearch.FastScanOptions{
	Center:           center,
	StopWhenComplete: true,
	ProbeSpacing:     20000, // about 5 minutes of the group's volume; 0 = no probing
	Stats:            func(s nntpDirectSearch.FastScanStats) { log.Printf("%+v", s) },
}, nil)
for _, nzb := range nzbs {
	log.Printf("found %d files", len(nzb.Files))
}
```

All options and their defaults are documented on `FastScanOptions` in `fastScanner.go`.

### Date cache

```go
ds.SetDateCache(myCache) // implements Points(group) and Add(group, points), safe for concurrent use
_, err = ds.BuildDateCache("alt.binaries.example", nntpDirectSearch.DateCacheBuildOptions{})
```

Cached points only decide where the first probes go; every point a result relies on is
read from the server again.

## Errors

- `ErrNoGroupSelected` - a scan without `SwitchToGroup` first
- `ErrGroupHasNoArticles` - the group has no usable articles
- `ErrInvalidMessageRange` - start or end is 0, or start > end
- `ErrNoDates` - no article date could be read
- `ErrMessageScannerCancelled` - the context was cancelled
- `ErrRetrievingMessageOverview(first, last, err)` - more than half the chunks failed, or the
  overviews of a range could not be read

## Tests

```bash
GOFLAGS=-mod=mod go test -race ./...
```

The tests run against an in-process fake NNTP server that can delay, stall, cut off or
fail given requests, skew dates and refuse compression.
