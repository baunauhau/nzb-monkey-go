# turbo-minimal: the turbo direct search as a small patch set

This branch carries the main speed-ups of the turbo direct search as a series of small,
separate commits on top of the **current upstream code** (Tensai75/nzb-monkey-go `main` of
23 December 2026, libraries nntp v0.1.6, nntpPool v0.1.4, nntpDirectSearch v0.2.3). It is
meant for taking the speed-ups over into upstream or another fork: every commit can be
read, tested and merged on its own.

## The three branches

| Branch | Purpose | Based on | Size (production code) |
|---|---|---|---|
| `turbo` (to become `turbo-history`) | the history of the work: classic and turbo scanners side by side, every experiment | upstream of February 2026 | ~4,900 lines added |
| `turbo-cleanup` (to become the main branch) | the full turbo search for the release: date cache, header index, early start in the smallest group, progress board, prompts; classic scanners removed | upstream of February 2026 | ~4,900 added, ~1,700 removed |
| **`turbo-minimal`** (this one) | the core speed-ups only, for merging elsewhere; the classic scan stays and can be switched back on | **upstream of December 2026** | **~1,470 lines added** |

## The commits

`9c5ae33` copies the upstream libraries unchanged, so `git diff 9c5ae33` shows only the
turbo changes. Each commit below touches one library where possible and would make one
pull request against that library:

| # | Commit | Repository | Lines (+tests) | What it does |
|---|---|---|---|---|
| 1 | `a5e6fd5` | nntp | 10 (+16) | `parseDate` uses the numeric offset before a zone comment (`-0800 (UTC)` was 8 h off) |
| 2 | `cada881` | nntp | 34 (+70) | `Quit` never reads: closing a connection during a read crashed with "slice bounds out of range" |
| 3 | `46494ce` | nntp | 227 (+149) | `HeaderLines` / `HeaderLinesPipelined` / `OverviewLines`, compressed with `XFEATURE COMPRESS GZIP TERMINATOR`, plain otherwise |
| 4 | `276d2bc` | nntpPool | 25 | compression per connection, no `DATE` ping for connections just returned, 482/502 = wait |
| 5 | `88e151f` | nntpDirectSearch | 51 (+22) | `NormalizeHeader`: finds posts whose umlauts or dashes were mangled; also used by the classic scanner |
| 6 | `3ed0747` | nntpDirectSearch | 644 (+406) | `FastMessageScanner`: subjects only, outward from the date, early stop, probing, one extra copy of slow requests, overviews only for the hits |
| 7 | `b2aa1ea`, `b7e8549` | nntp, nntpDirectSearch | 240 (+70) | `FastBoundaries`: dates to article numbers in parallel rounds, 5-article medians, extra copy of slow probes |
| 8 | `e96f8b2` | nzb-monkey-go | 241 (+144) | `fast_scan`, `compression`, `stop_when_complete`; all groups planned at once, smallest first, other groups only around an incomplete post |

`27ca049` only makes the vendored libraries build against each other.

How each idea works and what it brought is described in [ideas.md](ideas.md) (on the
`turbo-cleanup` branch), with measurements.

## What is left out, and what it costs

These figures are estimates from the measurements of the full version. `turbo-minimal` has
not been measured against a live server yet.

| Left out | In `turbo-cleanup` | Expected cost |
|---|---|---|
| Plain `COMPRESS GZIP` with a sentinel command and re-requests of cut-off answers | yes | servers without `TERMINATOR` read uncompressed (correct, slower) |
| Date lookup without rounds, 1-article probes | yes | old posts +3–10 s, recent posts +1–3 s for the date lookup |
| Search starts in the smallest group before all lookups are done | yes | 1–5 s with several groups |
| Copies of a cut-off chunk asked for in parts; idle connections take over stragglers after 1 s; overviews taken over from the last line | yes | large posts: overviews 10–30 s slower; a chunk the server always cuts off is given up instead of read in parts |
| Finer probe grids after the coarse one | yes | a large post between two probes is found by the outward scan, a little later |
| Date cache, header index, `--build-…` commands | yes | repeat searches: 3–12 s; a link with a wrong date is not rescued by the index |
| Date prompt, widen-window prompt, 72 h default window | yes | upstream behaviour: no date = no direct search; window ±12 h unless configured |
| Progress board, password masking in logs | yes | upstream output |

Expected overall: about 80–90 % of the cold-search speed-up of the full version. For
example, recent small posts in 7–15 s instead of 6.5–12.7 s, and the ~100 GB post in
about 70–90 s instead of 57 s, against 85–1,074 s for upstream. To be confirmed by the
night benchmark.

## Bugs found while building it

- **Rolling copies (fixed here before the first commit):** a copy that failed while the
  other copy still ran was not counted, and a new copy started at once. A range the server
  never answers was then never given up. Here every attempt gets one extra copy at most
  (`TestFastScanAbortsDeadChunk`). The full fork is not affected; nzblnk-turbo is, and is
  noted for a fix.
- **Upstream `TestBasics`** rewrites its global test scripts, so it fails when run more
  than once in a process (`go test -count=2`). This is a small finding for upstream; run
  the nntp tests with `-count=1`.

## Testing

```bash
(cd libs/nntp && GOFLAGS=-mod=mod go test -race -count=1 ./...)
(cd libs/nntpPool && GOFLAGS=-mod=mod go vet ./...)
(cd libs/nntpDirectSearch && GOFLAGS=-mod=mod go test -race ./...)
GOFLAGS=-mod=mod go test -race ./...
```

The library tests run against an in-process fake NNTP server that can delay, stall, fail,
never answer or cut off given requests, skew dates and refuse compression. The app test
plans two groups of different size on a small fake server.

## Taking it upstream

Upstream's [contribution rules](https://github.com/Tensai75/nzb-monkey-go/blob/main/CONTRIBUTION.md)
ask for small pull requests that fix issues seen in real use, one issue each. Commits 1, 2
and 5 fit that as they are. Commits 3, 4, 6, 7 and 8 are an enhancement that belongs
together; it would be best proposed first in an issue with the measurements, and then
sent library by library. AI-assisted pull requests must be reviewed and explained by
their owner, which this split is meant to make possible.
