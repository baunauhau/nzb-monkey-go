# The ideas behind the turbo direct search

This page is for people who want to take over parts of this fork: into upstream
nzb-monkey-go, into another fork, or into a program of their own. Each idea is described
on its own, in the same pattern:

- **Problem:** what costs time or goes wrong without it.
- **Idea:** the approach, in a few sentences.
- **How it is built:** files, functions and the key decisions, enough to find your way
  in the code.
- **Effect:** what it brought, measured where a number is given.
- **Depends on / commits:** what it needs, and where to find it in the history.

All measurements: one large provider, 40 connections, 100 Mbit/s line, December 2026,
unless said otherwise. The provider answers up to twice as slowly at busy times, so only
times measured close together are compared.

The upstream search libraries were committed unchanged first (`3c93edb`), so
`git diff 3c93edb` shows every change of this fork. Branch `turbo` keeps the classic
scanners of upstream next to the new ones (`fast_scan = false`); branch `turbo-cleanup`
removes them, one step per commit, so each idea can be taken over with or without them.

---

## Overview

| # | Idea | Effect | Size | Depends on |
|---|---|---|---|---|
| 1 | [Compressed headers](#1-compressed-headers) | 12× less time per request | medium | – |
| 2 | [Subjects only](#2-subjects-only) | ~3× less data before compression | small | – |
| 3 | [Date → article number without rounds](#3-date--article-number-without-rounds) | the search window in seconds | large | – |
| 4 | [Start at the date, scan outward](#4-start-at-the-date-scan-outward) | a post near the date in seconds | medium | 2, 3 |
| 5 | [Early stop](#5-early-stop) | saves everything after the post | small | 4 |
| 6 | ["Battleship" probing](#6-battleship-probing) | large posts far from the date | medium | 4 |
| 7 | [Hedging stuck requests](#7-hedging-stuck-requests) | no waiting for the slowest request | medium | 4 |
| 8 | [Overviews only for the hits](#8-overviews-only-for-the-hits) | the NZB from a few thousand lines | medium | 2 |
| 9 | [Fewer round trips per request](#9-fewer-round-trips-per-request) | up to 3 round trips saved per request | small | – |
| 10 | [Header normalisation](#10-header-normalisation) | finds posts with mangled characters | small | – |
| 11 | [Planning several groups](#11-planning-several-groups) | crossposts: one group instead of all | medium | 3 |
| 12 | [Date cache](#12-date-cache) | the date lookup in fewer probes | medium | 3 |
| 13 | [Header index](#13-header-index) | finds posts with a wrong date | medium | 4 |
| 14 | [Prompts and defaults](#14-prompts-and-defaults) | links without date, wider window | small | 4, 5 |
| 15 | [Robustness fixes](#15-robustness-fixes) | no crashes, no lost downloads | small | – |

---

## 1. Compressed headers

**Problem.** Header answers are plain text, several MB per request. The time goes into
waiting for the bytes.

**Idea.** Many providers compress multi-line answers on request
(`XFEATURE COMPRESS GZIP`). Ask for it on every connection and decompress on the fly.

**How it is built.** `libs/nntp/fastread.go`:
- `EnableCompression()` asks for `XFEATURE COMPRESS GZIP TERMINATOR` first, then for
  `XFEATURE COMPRESS GZIP`. If the server refuses both, the connection stays plain: every
  read path works with and without compression (tested against a server that rejects
  `XFEATURE`, `TestFastSearchWithoutCompression`).
- **TERMINATOR mode** (preferred): the terminating `.` line is inside the compressed
  stream and the stream is always finished, so the answer ends exactly where the zlib
  stream ends (`readTerminatedLines`).
- **Plain GZIP mode** (fallback): one large provider sometimes cuts these answers off
  (flushed, never finished; [FIXME.md](../FIXME.md) #3). Every compressible command is
  followed by a `DATE` command as a sentinel; when its answer arrives, the compressed
  answer is over. Lines that are missing are requested again uncompressed.
- The pool enables it per connection (`libs/nntpPool`, setting `compression`).

**Effect.** `XHDR Subject` for 20,000 articles: 0.64 s instead of 7.85 s. Compressed
subjects are 15–50 bytes each.

**Commits.** `620de4d`, `049fc0e`, `b7e7bab`, `83bf59b` (cause of the cut-off answers).

---

## 2. Subjects only

**Problem.** Upstream reads the full overview line (`XOVER`, ~270 bytes) of every article
in the window, but only the subject decides whether an article belongs to the post.

**Idea.** Read only the subject (`XHDR Subject`, ~80 bytes); fetch the full overview line
only for the articles that match (idea 8).

**How it is built.** `libs/nntp/fastread.go`: `HeaderLines` and `HeaderLinesPipelined`
(several ranges sent at once, answers read in order). `libs/nntpDirectSearch/fastScanner.go`
calls them per chunk and matches each subject with `headerMatcher` (idea 10).

**Effect.** About a third of the data before compression; together with idea 1 about
1/100 of what upstream reads.

**Commits.** `620de4d`.

---

## 3. Date → article number without rounds

**Problem.** The search window is given as dates, the server works with article numbers.
Upstream finds them with a binary search over overview windows, one step after the other.
A first parallel version of this fork worked in rounds: a round waits for its slowest
probe, and a probe into a range the server has not cached can take seconds. In old groups
that made the date lookup the largest part of the search (9–40 s of 20–60 s).

**Idea.** Every connection runs one small probe at a time (the `Date` header of one
article). Each answer updates the brackets around the dates at once, and the free
connection gets the next probe where it narrows a bracket most. Nobody waits for a slow
probe.

**How it is built.** `libs/nntpDirectSearch/fastBoundaries.go`, `fastBoundaries` and the
type `dateSearch`:
- **First probes:** both ends of the group (5 articles each), then galloping from the
  newest article (1k, 4k, 16k, … articles back), which brackets a date without knowing the
  posting rate. For a date older than a year the remaining connections also spread evenly
  over the group (old ranges answer slowly, so the galloping alone would take long).
- **Next probe** (`fill`): first a check of the ends of a nearly finished bracket (the
  median of 5 dates, because a single date can be wrong: a repost, a wrong clock); then,
  in the open bracket with the most room per probe in flight, the interpolated position of
  the date, or the middle of the widest gap between known points and probes in flight.
- **Slow probes** (`fresh`, `fastProbeHedge` = 1.5 s): after that time a probe no longer
  holds its place, so the next free connection may probe next to it or send it again (up
  to 3 copies). Probes still running at the end are left to finish; their dates go to the
  date cache (idea 12).
- **Done** when every bracket spans at most one scan chunk (5,000 articles) or the
  tolerance in time, and its ends are checked.
- Hooks for idea 11: `BoundaryHooks.Window` reports bounds of the window as they narrow,
  `BoundaryHooks.Cap` lowers the connections used while another group is searched.

**Effect.** One article answers about 40 % faster than 20 and gives a quarter of the slow
answers (> 3 s): median 0.31–0.39 s against 0.56–0.70 s, measured on 250 positions in
each of two large groups. In a standalone rewrite with the same algorithm, against rounds:
2017 post 41.7 s → 4.6 s, 2021 post 14.5 s → 5.3 s, ~16 GB post 19.3 s → 12.8 s, ~107 MB
post 13.2 s → 7.0 s (empty date cache, best of two). A simulation over the real date curves
of 9 groups gave 4–14× less waiting time without rounds.

**Depends on / commits.** `049fc0e` (parallel), `f365d96` (shared, interpolated, hedged
probes), `c491437` (without rounds), tests `TestFastBoundaries*`.

---

## 4. Start at the date, scan outward

**Problem.** Upstream reads the window from the oldest article to the newest. A post near
the date in the link is found only after half the window on average.

**Idea.** Start at the article of the date in the link and read chunks in the order of
their distance to it.

**How it is built.** `FastMessageScanner` in `fastScanner.go`: the window is cut into
chunks of 5,000 articles, sorted by distance to `Center`; 2 requests are pipelined per
connection. The centre comes from the date lookup (idea 3) or the header index (idea 13).

**Effect.** A small post 1.5 h from the date in a group with ~12 M articles a day: 309 s
upstream, 11–22 s.

**Commits.** `620de4d`, `049fc0e` (measured start point).

---

## 5. Early stop

**Problem.** Upstream always reads the whole window.

**Idea.** Subjects carry counters: `[3/13]` for the file, `(12/40)` for the segment. As
soon as the hits form a complete post, the search is over.

**How it is built.** `fastScanner.go` collects hits per post with `subjectparser` and
stops when all files and all segments are there (`StopWhenComplete`, setting
`stop_when_complete`, off to find reposts).

**Effect.** Everything after the post is saved: the ~107 MB post was complete in the
first chunks around the date.

**Commits.** `620de4d`.

---

## 6. "Battleship" probing

**Problem.** Large posts span tens of thousands of articles. If one starts far from the
date in the link, the outward scan reaches it only late.

**Idea.** Fire small probes (100 subjects each) on a grid around the start, first coarse,
then finer. A probe that hits moves the scan to that spot.

**How it is built.** `fastScanner.go`: all connections probe a coarse grid first (one cell
≈ 5 minutes of the group's volume, `probeSpacing` in `nzbdirectsearch.go`); afterwards 20 %
(at least 4) go on with finer grids while the others scan. Only for ranges of 250,000
articles and more. Settings `probe_connections`, `probe_delay`.

**Effect.** A post with 3,173 segments 43.5 M articles from the start: 20 s instead of
3 m 52 s. A small post the probes cannot hit costs about one coarse grid (~8 s) more.

**Commits.** `f9c8b7e`, `1c71a14`, `744fa0a` (a late probe hit was lost).

---

## 7. Hedging stuck requests

**Problem.** A search is only as fast as its slowest request. 1–4 % of the requests on
recent ranges stall for more than 8 s (27–29 % on old ranges), compressed and uncompressed
alike; a few answers never come (FIXME.md #3).

**Idea.** Send a request again on an idle connection when it is slow, take the first
answer, and never wait forever.

**How it is built.** `fastScanner.go`:
- A chunk without an answer after 4 s (`HedgeAfter`) is requested again before any new
  chunk; the first answer wins and the slower request is cancelled with `Conn.Abort()`
  (closes only the socket, safe while another goroutine reads).
- The second copy asks for the chunk in two parts, the third in three (up to four copies):
  the cut-off answers of FIXME.md #3 always break at the same byte, other bounds avoid it.
- When there is no new chunk left, an idle connection takes over a straggler after 1 s.
- A chunk counts as stuck from its last received line, not from when it was sent; after
  20 s without data every copy is aborted and the chunk is given up with a warning.

**Effect.** A cut-off chunk on a ~16 GB post: hung for over 10 minutes before, 73–93 s
with nothing given up after. In the test suite: stragglers done in 1.6 s instead of
2.2–3.5 s.

**Commits.** `049fc0e`, `1f07b02`, `785486a`, `67a8f18`.

---

## 8. Overviews only for the hits

**Problem.** The NZB needs the message ID, size and date of every segment, which only the
overview line has.

**Idea.** After the subject phase, fetch overview lines only for the articles of the post,
in parallel, and build the NZB with the upstream line scanner (so the NZB is the same).

**How it is built.** `fastScanner.go`, phase 2: ranges of at most 2,000 articles on all
connections (`OverviewLines`). When no range is left and a running one has received
nothing for 1 s, an idle connection asks for the rest of it, from after its last line
(the server sends lines in ascending order); a line that arrives twice is used once. The
lines go to `lineScanner` (from upstream; in `messageScanner.go` on branch `turbo`, in
`lineScanner.go` on `turbo-cleanup`).

**Effect.** ~100 GB post (252,321 overview lines): overviews 39–66 s → 12–22 s (one range
of 5,000 had taken 39 s alone), the whole search 100–134 s → 43–67 s; the takeovers cost
1–2 % extra lines.

**Commits.** `620de4d`, `99cba83`, `6e26e26`.

---

## 9. Fewer round trips per request

**Problem.** Each request cost up to four round trips instead of one (FIXME.md #5).

**Idea and how it is built.**
- `libs/nntpPool`: the `DATE` health ping only for connections idle for more than 5 s;
  `502`/`482` ("too many connections") means wait and retry, not fail.
- `libs/nntpDirectSearch/helper.go` `getConnIn`: no `GROUP` if the connection is already
  in the group (`Conn.CurrentGroup()`).
- `libs/nntp`: `OVER` is tried once per connection, then `XOVER` directly; read buffer
  256 KB instead of 4 KB.

**Effect.** With a median waiting time of 0.5 s per request on the server, each saved
round trip counts.

**Commits.** `620de4d`, `8b42c50` (502 = wait).

---

## 10. Header normalisation

**Problem.** Posting tools mangle non-ASCII characters: an umlaut may be dropped, a
typographic dash may become a double space. The header in the link then does not match.

**Idea.** Normalise both sides: ASCII lower case, non-ASCII bytes dropped, runs of
whitespace collapsed, trimmed.

**How it is built.** `NormalizeHeader` and `headerMatcher` in
`libs/nntpDirectSearch/helper.go`, without allocations per subject.

**Effect.** A post whose subject lost its umlaut and dash: not found before, all 154
files after.

**Commits.** `8b42c50`.

---

## 11. Planning several groups

**Problem.** A crossposted post is in several groups with the same articles. Searching
each group in turn reads the post several times, and the groups differ a lot in size.

**Idea.** Look up the window of all groups at the same time, search the smallest first;
stop when the post is complete there; otherwise search the other groups only around the
time span of what was found.

**How it is built.** `nzbdirectsearch.go`:
- `livePlanner` runs the date lookups of all groups in parallel (they share the pool). A
  group is handed out as soon as its window is known to be the smallest: every group still
  being looked up has a lower bound for its window (from `BoundaryHooks.Window`) above that
  size. While it is searched, the remaining lookups use a quarter of the connections (at
  least 4 each, `BoundaryHooks.Cap`). Test: `TestLivePlannerEarlyStart`.
- `narrowPlan`: a post found incomplete limits the next groups to its file dates ±1 h.
- With a date cache the order is known without asking the server (`orderFromDateCache`,
  idea 12).

**Effect.** Planning in parallel: the ~100 GB post's date lookup 41 s → 13.6 s. Only around
an incomplete post: a ~16 GB post with one file never posted 576 s → 61 s. Starting before
all lookups are done (standalone rewrite): the date phase 1–5 s shorter, the same NZBs.

**Commits.** `244ebfc`, `431de78`, `9da6b97`.

---

## 12. Date cache

**Problem.** Every search looks up the same groups' dates again.

**Idea.** Keep the "article number → date" points every lookup learns anyway, one per
day, server and group, and start the next lookup next to them.

**How it is built.** `datecache.go` (file per server and group in the user's cache
directory, a few KB), `libs/nntpDirectSearch/dateCache.go` (interface). The lookup takes
cached points as provisional and checks every point a bracket ends on, so a stale entry
costs a few probes, never a wrong result; a group used again gets a coarse map of about
30 points. `nzb-monkey-go --build-date-cache -g <groups>` fills it on request
(`dateCacheBuild.go`, coarse grid first, widest gaps first, resumable).

**Effect.** Date lookup on the second search: 7–9 s → 4–6 s (~107 MB post), 11–17 s → 4–5 s
(~140 MB post), 23 s → 8 s (a 2019 post).

**Commits.** `0f2e95d`, `4b0b2aa`, `dc484f7`, `659db01`.

---

## 13. Header index

**Problem.** When the date in a link is wrong (days off) or missing, the post is outside
the window or far from the start.

**Idea.** Every search reads subjects anyway: remember where each post name was seen and
start there next time.

**How it is built.** `headerindex.go`: per base name (the file name without
`.part01.rar`, `.vol03+04.par2` …) the middle of the articles it was seen in, 6 bytes per
name (4 bytes hash, 2 bytes position), files sorted for a binary search. Names seen only
once are skipped. A hit is checked like any other result. `--build-header-index` fills a
chosen span.

**Effect.** A ~137 MB post with the link date 38.5 h off: not found in 169 s before, found
in 4–5 s after. Size about 100 MB per year for a busy group.

**Commits.** `87fa506`, `45e902f`, `e0cda7f`.

---

## 14. Prompts and defaults

- **No date in the link:** upstream skips the direct search; here you are asked for an
  approximate date (5 s), otherwise the search goes backwards from now over
  `no_date_hours` (`dateprompt.go`). Commit `a2f95c1`.
- **Nothing found:** you are asked (30 s) whether to widen the window. Commit `1c71a14`.
- **Default window 72 h back and forward** (upstream 12 h): forum dates are often days
  after the upload, and with the early stop a wide window costs little. Commit `f9c8b7e`.
- **Progress in plain words** (steps 1–3, "from cache -> too early -> fits"). Commit
  `b01077b`.

---

## 15. Robustness fixes

Each is small and useful on its own; details in [FIXME.md](../FIXME.md).

| Fix | Problem | Commit |
|---|---|---|
| `parseDate` honours the numeric offset | `-0800 (UTC)` style dates were 8 h off | `049fc0e` |
| `Conn.Abort()` instead of `Close()` from another goroutine | data race, crash `slice bounds out of range` | `620de4d`, `97f845f` |
| `Quit` never reads from the connection | the same crash while closing (seen again 25 December) | `a4a3ce6` |
| Web requests: a limit on silence, not on the whole download | a large NZB from a search engine failed after 30 s on a slow line, and the slow direct search ran instead | `057873e` |
| Skip a range the server keeps failing | one bad range aborted the whole group | `320b160` |
| Mask the extraction password in logs | the password from the link was in the debug log | `7e57606` |

---

## Testing

The scanner and date lookup tests run against an in-process fake NNTP server
(`fastScanner_test.go`): it can stall, cut off, fail or delay given requests, send skewed
dates and refuse compression. Several tests were checked by breaking the code on purpose
(for example: hedging switched off makes `TestFastBoundariesSlowProbes` fail, the old
`Quit` makes `TestQuitDuringRead` report a data race).

```bash
(cd libs/nntp && GOFLAGS=-mod=mod go test -race ./...)
(cd libs/nntpDirectSearch && GOFLAGS=-mod=mod go test -race ./...)
GOFLAGS=-mod=mod go test -race .
```
