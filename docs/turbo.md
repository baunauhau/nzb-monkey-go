# NZB Monkey Go – turbo direct search

This fork speeds up the **direct search** of NZB Monkey Go: finding a post on the news
server itself and building the NZB from the article headers. Everything else (search
engines, targets, NZBLNK handling) is unchanged.

The upstream direct search reads the full overview (`XOVER`) of every article in the time
window, uncompressed, oldest first, and always to the end. In a busy binary group, that's
millions of lines and several GB per search. The turbo search reads far less data and stops
as soon as it has the complete post.

> **Status:** works in daily use on one provider (40 connections). Other providers have not
> been tested yet. Reports are welcome.
> The classic scanners of upstream (full overview of the whole window, boundary search over
> overview windows) are removed in this version; the last version with both is branch
> `turbo`.

---

## Contents

1. [Results](#results)
2. [How it works](#how-it-works)
3. [Configuration](#configuration)
4. [Building and testing](#building-and-testing)
5. [Findings for upstream](#findings-for-upstream)
6. [Tuning: what we measured, what is next](#tuning-what-we-measured-what-is-next)
7. [Ideas that could be adopted separately](#ideas-that-could-be-adopted-separately)

---

## Results

Measured 18–20 December 2026 on one large provider, 40 connections, 100 Mbit/s line. Upstream
and turbo searched the **same window** (the day in the link ±12 h, the upstream default) and
built identical NZBs (same segments). Shown is the **best run** of each side (upstream: 1–2
runs per post, turbo: 2–6 runs with the current version):

| Post | Upstream | **Turbo** | Faster |
|---|---|---|---|
| ~107 MB, 3 crossposted groups, posted the day before | 60 s, ~721 MB | **9 s**, ~2 MB | 7× |
| ~140 MB, 3 crossposted groups, 11 months old | 102 s, ~977 MB | **11 s**, ~3 MB | 9× |
| ~16 GB, 4 crossposted groups, one file never posted (all groups searched) | 451 s, ~5.2 GB | **59 s**, ~75 MB | 8× |
| ~100 GB (252,321 segments), 2 crossposted groups | 884 s, ~9.2 GB | **43 s**, ~49 MB | 21× |

The provider answers about half as fast in the afternoon and evening as at night; typical
turbo times in the evening were 9–12 s, 14–25 s, 77–122 s and 46–63 s.
MB are received bytes of the whole machine, approximate. All times include a fixed 3 s
countdown at the end.

Earlier measurements (5 December 2026, earlier turbo version):

| Case | Upstream | Turbo |
|---|---|---|
| Small post (2 segments) in a group with ~12 M articles/day, 1.5 h away from the date in the link | 309 s, ~3.3 GB of overview data | 11–22 s, ~1.9 M subjects (compressed) |
| Large post (3,173 segments), 43.5 M articles away from the start point | not measured | 20 s (without probing: 3 m 52 s) |
| Subject posted with the umlaut dropped and the dash turned into a double space | not found | found (all 154 files) |

The NZBs are identical to the ones the upstream scanner builds. To measure yourself:
`./bench.sh <binary> <header> <group> <unix-timestamp>` (uses `test.conf`, writes the NZB
to `test-nzb/` only).

---

## How it works

The search runs in two phases:

```
NZBLNK (header h, groups g, date d)
  │
  ├─ plan:  per group, date → article number (FastBoundaries); smallest group first
  │
  ├─ phase 1 (FastMessageScanner): read only Subject headers (XHDR), gzip-compressed,
  │          outward from the article at date d, with probing and hedging;
  │          stop as soon as the hits form a complete post
  │
  └─ phase 2: full XOVER only for the matching articles → existing line scanner → NZB
```

Phase 2 uses the upstream line scanner unchanged, so the NZB is identical to what the
upstream search produces.

### 1. Compressed headers (`libs/nntp/fastread.go`)

Many providers can compress multi-line answers (`XFEATURE COMPRESS GZIP`). Measured: XHDR
Subject for 20,000 articles takes 0.64 s compressed instead of 7.85 s.

- **Preferred mode: `XFEATURE COMPRESS GZIP TERMINATOR`.** The terminating `.` line is
  *inside* the compressed stream, and the stream is always finished. The answer ends
  exactly where the zlib stream ends.
- **Fallback: plain `COMPRESS GZIP`.** At least one large provider sometimes truncates these
  answers: the stream is flushed but never finished, so the last lines are missing. As a
  workaround, every compressible command is followed by a `DATE` command (a sentinel). The
  client knows the answer is over when the `DATE` reply arrives. Missing lines are
  re-requested uncompressed (continuation).
- **Second fallback: `XZHDR` / `XZVER`.** Some servers refuse `XFEATURE` but list these
  compressed variants of XHDR and XOVER in `CAPABILITIES` (`libs/nntp/xz.go`). Two
  formats exist: a zlib stream with the `.` inside (as with TERMINATOR), or raw deflate,
  yEnc encoded between `=ybegin` and `=yend` (with a CRC), then a plain `.`. A large answer
  may come in several such blocks (seen: one per 10,000 articles). Every XZ request is
  followed by its own `DATE`, also when pipelined, so an answer the server never finishes
  is recognised at once and the rest is requested again; a block with a wrong CRC is
  requested again, too. Measured on such a server: 1.6× faster than plain XHDR on one
  connection (30,000 subjects), 2.2× with 40 connections (1 M subjects); the same lines.
- Servers without compression work as before.

### 2. Subjects only (`XHDR Subject`)

Matching a post only needs the subject (~80 bytes per article), not the whole overview line
(~270 bytes). Full overview lines are fetched in phase 2, and only for the hits.

**How the overviews are fetched (phase 2).** The NZB needs the full overview line of every
segment found (message ID, size, date), e.g. 252,321 lines for a ~100 GB post. They are
requested in ranges on all connections at once. The phase is only as fast as its slowest
range: in one measurement 127 of 128 ranges were done after about 2 s each, and one range
of 5,000 articles took 39 s, so the whole download waited 39 s for it. Two changes:

- **Smaller ranges** (at most 2,000 articles): more, shorter requests spread the work more
  evenly over the connections, and small requests stall less often.
- **Stragglers are taken over from where they stopped.** When no range is left to start
  and a running range has received nothing for 1 s, an idle connection asks for the rest
  of it, starting after the last line that arrived (the server sends `XOVER` lines in
  ascending order, so everything before it is complete). Whichever copy finishes first
  wins, the other is cancelled; a line that arrives twice is used once. Up to three copies
  per range; copies that receive nothing for 20 s are aborted and retried.

Result on the ~100 GB post: overviews 39–66 s → 12–22 s, the whole search 100–134 s →
43–67 s, same NZB. The takeovers cost 1–2 % extra lines.

### 3. Start at the date, scan outward

`FastBoundaries` (`libs/nntpDirectSearch/fastBoundaries.go`) turns dates into article
numbers without rounds: every connection runs one probe at a time, and each answer places
the next probe at once.

- **First probes:** both ends of the group, then galloping from the newest article (1k,
  4k, 16k, … back), which brackets a date without knowing the group's posting rate. For a
  date older than a year the other connections also spread evenly over the group.
- **Next probes:** in the open bracket with the most room per probe in flight, at the
  position the date is expected at (linear interpolation), or in the middle of the widest
  gap. A probe reads the `Date` of one article: about 40 % faster than 20 articles, with a
  quarter of the slow answers.
- **Checks:** a single date can be wrong (a repost, a wrong clock), so the ends of every
  bracket are read again as the median of 5 dates before the bracket counts.
- **Nothing waits for a slow probe:** after 1.5 s it no longer holds its place, so the next
  free connection probes next to it or sends it again (up to three copies).
- A bracket of one scan chunk (2,500 articles) counts as found.
- With several groups in the link, all groups are looked up at the same time; the search
  starts in the smallest as soon as all others are known to be larger (see 9).

The scanner then reads 2,500-article chunks **ordered by distance to that article**. A post
near the date in the link is found within seconds instead of after the whole window.

**A day without a time** (`DD.MM.YYYY`): the scan starts at 16:00 and at 06:00 of that day
at once, both fronts moving outward at the same pace in time. Of 59 such links examined
in nzblnk-turbo, none was posted after the day (the forum post follows the upload), most
in the afternoon and evening, 11 between 6 and 8:20 in the morning; on 20 links the two
starts took 416 s in all instead of 585 s from 16:00 alone. The 06:00 article is taken from
the dates the lookup already read, without a lookup of its own.

### 4. Early stop

The subjects carry `[file/files]` and `(segment/segments)` counters (parsed with
`subjectparser`). As soon as the hits form a complete post (all files, all segments), the
scan stops. `stop_when_complete = false` always scans the whole window, for example to find
reposts.

### 5. "Battleship" probing

Large posts span tens of thousands of articles. Instead of waiting until the outward scan
reaches them, the scanner fires small probes (100 subjects each) on a grid around the
start point:

1. **Coarse grid:** all connections probe a coarse grid (~2.5 minutes of the group's
   volume per cell, at least 10,000 articles).
2. **Finer grids, while scanning:** afterwards, 80 % of the connections scan outward, while
   the rest (20 %, at least 4) probe ever finer grids.
3. **Re-centre on a hit:** when a probe hits, the scan jumps to that spot and continues
   outward from there.

A large post far from the start point is then hit after a few seconds. A small post that
the probes can't hit is found only about one coarse grid (~8 s) later than without probing.

### 6. Hedging and stuck requests

A chunk the server hasn't answered for more than 4 s is requested again on an idle
connection, before any new chunk. The first answer wins, and the slower request is
cancelled with `Conn.Abort()`, which closes only the network connection, safely.

Some answers never come at all (see [FIXME.md](../FIXME.md) #3: for certain exact ranges
the server stops in the middle of its compressed answer and keeps the connection open).
Sending the same request again does not help, the server cuts it off at the same byte.
So:

- **Copies ask in parts.** The second copy of a chunk asks for it in two parts, the third
  in three, and so on (up to four copies). Other bounds give other compressed bytes, and
  the server answers them.
- **Idle connections help sooner.** When there is no new chunk left to hand out, an idle
  connection takes over a chunk without an answer after 1 s instead of 4 s. At the end of
  a scan, 39 connections would otherwise wait for one straggler.
- **Nothing waits forever.** When every copy of a chunk has hung for 8 s, they are aborted
  and the chunk is sent again, then given up with a warning. On a slow server the limit
  grows to three times the 90th percentile of the chunk times. Date and subject probes are
  aborted after the same time.

### 7. Header normalisation (`NormalizeHeader`)

Posters' tools mangle non-ASCII characters: an umlaut may be dropped, and a typographic dash
may become a double space. Both the search term and the subjects are normalised (ASCII lower
case, non-ASCII bytes dropped, runs of whitespace collapsed to one space, trimmed). A header
like `Hörbuch-Sammlung – 2023` then matches the posted `Hrbuch-Sammlung  2023`: both become
`hrbuch-sammlung 2023`.

### 8. Fewer round trips per request (`libs/nntpPool`)

- **No `DATE` health ping on every checkout:** only connections idle for more than 5 s are
  pinged.
- **No redundant `GROUP`:** it isn't sent again if the connection is already in that group.
- **`OVER` is tried only once per connection:** if the server rejects it, later requests use
  `XOVER` right away.
- **Larger read buffer:** 256 KB instead of 4 KB.
- **Busy server = wait:** `502`/`482` ("too many connections") means wait and retry, not
  fail.

### 9. Search planning and prompts

- **Groups:** with several groups in the link, the smallest group (fewest articles in the
  window) is searched first, as soon as every group still being looked up is known to be
  larger; meanwhile those lookups use fewer connections. If the post found there is incomplete, the further groups are
  searched only around its time span (±1 h) instead of the whole window.
- **Failing ranges:** a chunk the server keeps refusing is skipped with a warning instead of
  aborting the group (the search only fails if more than half of the chunks fail).
- **Default window:** 30 h back and 12 h forward; for a day without a time, the day and at
  most 4 h after it. The forum post follows the upload, and a wider window is reached by
  itself when needed (below).
- **No date in the link:** upstream skips the direct search. Turbo asks for an
  approximate date (5 s timeout). Without input, it searches backwards from now over
  `no_date_hours`.
- **Nothing found:** the window is doubled twice without asking (60/24 h, then 120/48 h);
  a group read completely before is not read again. Then you are asked once (10 s) whether
  to widen it four times more.
- **Logs:** the debug log masks everything secret: the extraction password and a title of
  its own (`t=`) from the NZBLNK, also inside the URI and the NZB file name; all
  credentials of the configuration (user names and passwords of SABnzbd, NZBGet,
  Synology, Easynews and the Usenet server, the SABnzbd API key, also as a Basic auth
  header); the Synology session id; and `user:password@` or `apikey=`, `passwd=` and the
  like in any URL. Header, groups, date and host names stay, as they are what a report
  needs. A title that is part of the header stays too. The console still shows the
  password and the title.
  `NZB_MONKEY_LOG` sets a per-run log file.

### 10. Date cache (`datecache.go`)

Every date lookup learns "article number → date" points as a side effect. They are kept
in the user's cache directory, **one point per day, per server and group**
(`~/.cache/nzb-monkey-go/dates/<server>/<group>.txt` on Linux, a few KB per group).
Article numbers never change on a server, so a point stays valid; nothing is deleted
automatically.

- **Next search:** the first round of the date lookup probes the cached points next to
  the date in the link (and positions interpolated between them) instead of galloping in
  from the newest article. Typically 1–3 rounds instead of 4–8.
- **Search order without the server:** if the cache can estimate the window of every group,
  the groups are ordered at once (smallest first) and each is planned only when it is
  searched.
- **Safe:** cached points only decide where to probe; every point used is read from the
  server again. A wrong or stale entry costs a round, never a wrong result.
- `date_cache = false` switches it off; `NZB_MONKEY_NO_DATE_CACHE=1` for one run.
- **Fill it on request:** `nzb-monkey-go --build-date-cache -g <groups> [--cache-days 365]`
  probes a coarse grid first, then the widest gaps first, until there is a point for every
  day. Each round is saved at once; Ctrl+C stops, a later run goes on (and costs one probe
  per group when nothing is missing). One year took 12–56 s per group (370–900 probes).
  It saves little: the 16 GB post planned in 7–8 s afterwards, 6–12 s before (its groups
  already had points near the date from earlier searches). It helps most for the first
  search in a group or month never searched before.

### 11. What you see while it runs

```
Step 1/3: finding the search window in 3 groups at the same time (29.01.2026 12:00 to 31.01.2026 12:00) ...
  alt.binaries.third: from cache -> too early -> fits (3'440'201 articles, 3.9s)
  alt.binaries.second: from server -> too late -> too late -> too early -> fits (704'026 articles, 8.2s)
Step 2/3: searching for the header in 'alt.binaries.second' ...
   Searching (35 probes: miss) ...  [progress bar]
Hit! Found the header - collecting the whole post (its start and end) ...
   Collecting: 9/14 files ...       [progress bar]
Found the complete post: 14/14 files
Step 3/3: downloading the full headers of 359 articles ...
```

"too early / too late" is the probe closest to the date in that round; "from cache" means
the lookup started from the date cache.

---

### 12. Header index (`headerindex.go`)

Every search reads subjects anyway. The header index remembers what it saw, so the next
search for one of those posts can start right at the right place.

- **What is stored:** for every **base name** (the file name without `.part01.rar`,
  `.7z.001`, `.vol03+04.par2` …, and the post's own text before the file name) one article
  position (the middle of the articles it was seen in, so a scan from there reaches both
  ends of the post soonest; a newer observation replaces it), per server and group: **6 bytes per name**, in files sorted for a binary search
  (4 bytes of the name's hash, 2 bytes for the position in steps of 256 articles inside a
  file of 10 M article numbers). A wrong hit from a hash collision (about 0.4 % of the
  lookups for a year of a busy group) only costs a normal search.
  Names seen only once are skipped: in obfuscated groups most articles carry a random
  subject of their own, which no header search can find anyway.
- **How it is used:** before the date lookup the header from the link is looked up. On a
  hit the scan starts at the remembered article (±3 M articles), without the date lookup.
  If the post is not there, the group is searched normally. The result is always checked
  like any other, so a wrong entry costs a few seconds, never a wrong NZB.
- **How it is filled:** by every search (the ranges it reads), and on request for a chosen
  span: `nzb-monkey-go --build-header-index -g <groups> --from DD.MM.YYYY [--to DD.MM.YYYY]`.
  It reads the span in blocks of 2 M articles; Ctrl+C stops, a later run goes on with the
  blocks not read yet. Use it for a span other indexers don't cover.
- **Limit:** `header_index_max_mb` (default 500); when reached, nothing new is stored.
  `header_index = false` switches it off, `NZB_MONKEY_NO_HEADER_INDEX=1` for one run.

Measured (20 December 2026):

| Case | Without index | With index |
|---|---|---|
| ~137 MB post, the date in the link 38.5 h off, window ±12 h | **not found** after 169 s | **found in 4–5 s** |
| ~107 MB post, date in the link right | 5–9 s | 4–11 s (saves the date lookup; the scan depends on the server) |
| Two posts from the same day and group (~20,000 and ~11,000 segments); the second was already in the index after searching the first | 25–28 s and 15 s | **6.8 s and 6.1 s** |
| Filling one day of a group with 3.8 M articles/day | – | 37–43 s, ~45,000–51,000 names, 0.27 MB |

So the index pays off when the same groups are searched again in the same period, and
above all when the date in a link is wrong or missing. Size: about 0.27 MB per day for a
busy readable group, **~100 MB per year** (a first format with 16 bytes per entry took
~370 MB). gzip saves only 5 % more (hashes are random), delta coding of the sorted hashes
~20–28 % at the price of the binary search; storing only the file name, without the
post's own text, would halve it.

## Configuration

New keys in `[DIRECTSEARCH]` (all optional; defaults shown):

```ini
compression = true          # XFEATURE COMPRESS GZIP (TERMINATOR preferred), else XZHDR/XZVER; ignored if unsupported
stop_when_complete = true   # stop at the first complete post
probe_connections = 0       # connections on the coarse grid (0 = all)
probe_delay = 0             # seconds without a hit before probing starts
no_date_hours = 72          # window backwards from now when the link has no date
hours = 30                  # window backwards from the date (upstream default: 12)
forward_hours = 12          # window forwards from the date (day only: at most 4 h after the day)
```

`date_cache = true` (see 10), `header_index = true` and `header_index_max_mb = 500` (see 12)
are further keys.

Environment overrides for testing:

| Variable | Effect |
|---|---|
| `NZB_MONKEY_HOURS=<n>` | overrides `hours` and `forward_hours` |
| `NZB_MONKEY_PROBE_CONNS=<n>` | overrides `probe_connections` |
| `NZB_MONKEY_PROBE_DELAY=<s>` | overrides `probe_delay` |
| `NZB_MONKEY_LOG=<file>` | log file for this run |
| `NZB_MONKEY_CHUNK=<n>` | articles per `XHDR` request (default 2,500) |
| `NZB_MONKEY_DEPTH=<n>` | requests pipelined per connection |
| `NZB_MONKEY_HEDGE_MS=<ms>` | re-request a chunk after this time |
| `NZB_MONKEY_CONNS=<n>` | use fewer connections than configured |
| `NZB_MONKEY_INNER_CHUNK=<n>`, `NZB_MONKEY_OUTER_CHUNK=<n>` | two lanes: chunk size near the date / further out (tests only) |
| `NZB_MONKEY_NO_DATE_CACHE=1` | ignore the date cache for this run |
| `NZB_MONKEY_NO_HEADER_INDEX=1` | ignore the header index for this run |
| `NZB_MONKEY_OV_CHUNK=<n>` | articles per `XOVER` request for the hits (default 2,000) |
| `NZB_MONKEY_DUMP_SUBJECTS=<file>` | write every subject read (for statistics); stops at `NZB_MONKEY_DUMP_MAX_MB` (default 500) or a write error |

Mind your provider's connection limit: `connections` should not exceed your plan, and two
searches must not run at the same time.

---

## Building and testing

```bash
GOFLAGS=-mod=mod go build -o nzb-monkey-go-turbo .
(cd libs/nntpDirectSearch && GOFLAGS=-mod=mod go test -race ./...)
(cd libs/nntp && GOFLAGS=-mod=mod go test -race ./...)   # TestBasics fails upstream, passes here
```

The vendored libraries (`libs/nntp`, `libs/nntpPool`, `libs/nntpDirectSearch`) were first
committed unchanged ("Vendor upstream search libraries unchanged"), so
`git diff <that commit>` shows every turbo change. The scanner tests run against an
in-process fake NNTP server and need no network.

---

## Findings for upstream

[`FIXME.md`](../FIXME.md) lists the bugs found along the way, each with cause, reproduction
and fix:

| # | Finding |
|---|---|
| 1 | `parseDate` ignores the numeric offset when a zone comment follows (`-0800 (UTC)`) |
| 2 | Data race: `NNTPConn.Close()` / `Quit` while a read is still running (crash) |
| 3 | Truncated compressed answers from one provider (client workaround + TERMINATOR) |
| 4 | `TestBasics` fails |
| 5 | Three avoidable round trips per overview request |
| 6 | The direct search reads far more data than needed |
| 7 | A whole NZB download from a search engine gets 30 s |

---

## Tuning: what we measured, what is next

Short notes so the decisions can be followed later. Measured on one provider, 40
connections, 100 Mbit/s line.

**What limits the speed**
- **Not the CPU:** at most 74 % of one core, usually 10–30 %.
- **Not the line:** it is full only in short peaks (13 MB/s with large chunks on recently
  read ranges). Compressed subjects are small (15–50 bytes each), so few MB/s can still
  mean 50,000+ subjects/s.
- **The server's waiting time per request:** often seconds, almost independent of the
  request size. Old ranges the server has not cached are slower (1–3 MB/s whatever the
  settings), and everything is about half as fast around midday as at night.
- **After the speed-ups, the date lookup was the largest part** (9–40 s of a 20–60 s
  search). Hence the faster lookup (shared, interpolated, hedged probes) and the date cache.

**Chunk size (articles per `XHDR`), 50 s bursts on a recent range**

| Chunk / pipelined per connection | Subjects/s | MB/s average / peak |
|---|---|---|
| 5,000 / 2 (default) | 27,800 | 1.3 / 3.8 |
| 20,000 / 4 | 52,600–88,300 | 3.0–4.4 / 11.5–13.3 |
| 50,000 / 2 | 100,000 | 5.0 / 13.2 |

Larger chunks spread the server's waiting time over more articles, but the early stop then
throws away more work, and on old ranges the gain disappears. Since 2026-12-28 the default
is 2,500: in nzblnk-turbo's simulation of real cases a smaller chunk ends a straggler
sooner (worst case 22.9 → 11.9 s), which counted more than the throughput.

**How reliably does the server answer?** (diagnosis tool, 18 December, 940 chunks of
5,000 subjects in three groups, each requested compressed and uncompressed)

- **When an answer arrives, it is complete:** no missing lines in any of the 1,880 answers.
- **Stalls longer than 8 s:** 1–4 % of requests on recent ranges, 27–29 % on an old range the
  server has not cached, **compressed and uncompressed alike**: compression is not the cause.
- **Repeated three times with 20 s patience,** almost all stalls were random: the next try
  answered in 0.1–5 s, a few only after 10–17 s. Only **2 of 940 chunks** were
  deterministic: compressed, they stop at exactly the same line every time; uncompressed,
  they arrive in under 1 s. That is the server bug in FIXME.md #3; asking in parts avoids it.
- **Answer times of complete requests** (5,000 subjects, compressed): median 0.5–0.9 s,
  90 % within 3.4–5.2 s, 99 % within 9.4 s, slowest 11.2 s. Hence a copy after 4 s (about
  the 90 % mark) and giving up only 20 s after the last copy.
- **Request size:** stalls per request grow with the size (compressed, two groups, 1 M
  articles each):

| Chunk | Requests | Stalled > 8 s |
|---|---|---|
| 1,000 | 2,000 | 0.1 % |
| 2,500 | 800 | 0.6 % |
| 5,000 | 400 | 4 % |
| 10,000 | 200 | 4.5 % |
| 20,000 | 100 | 13 % |

  Small requests are reliable, large ones carry more subjects per round trip.

**Two lanes, tried and dropped.** The idea was small chunks near the date (reliable, fast
first hit) and large ones further out (throughput). Live, alternating runs on five posts,
same results and no stalls in any run:

| Post | 5,000 everywhere (default) | 2,500 inside / 10,000 outside | 5,000 inside / 20,000 outside |
|---|---|---|---|
| ~107 MB, 3 groups | subjects 1.2 s, total 9.9 s | 3.0 s, 11.8 s | – |
| ~140 MB, 3 groups | 7.1 s, 16.1 s | 13.7 s, 23.4 s | – |
| ~2.6 GB from 2019, 3 groups | 3.3 s, 13.7 s | 7.8 s, 18.8 s | – |
| ~10 GB from 2020, 1 group | 9.8–10.7 s, 33.8–40.4 s | 17.4 s, 38.3 s | 15.1 s, 32.8 s |
| ~16 GB, 4 groups | 34.9–51.0 s, 59.3–70.0 s | 59.8 s, 83.6 s | 39.8 s, 60.5 s |

Small requests each cost a server round trip (median 0.5 s whatever the size), and the
copies already catch the rare stalls; large requests waste more work when the scan stops
early (the 10 GB post: 2.1 M subjects read instead of 1.0 M). So 5,000 stays the default;
`NZB_MONKEY_INNER_CHUNK` / `NZB_MONKEY_OUTER_CHUNK` keep the lanes for further tests.
(Totals vary with the server load and the overview download; compare the subject times.)

**Done (December 2026), with the measurement that motivated or confirmed it**

| Change | Measured on | Before | After |
|---|---|---|---|
| Plan crossposted groups in parallel | ~100 GB post, 2 groups | date lookup 41 s | 13.6 s |
| Further groups only around an incomplete post (±1 h) | ~16 GB post, 4 groups, one file never posted | 576 s | 61 s |
| Date lookup: shared + interpolated probes, stop at one chunk, hedged probes | ~140 MB post, 3 groups, 11 months old | date lookup 39 s, total 52 s | 21 s, total 31 s |
| Date cache (2nd search vs. the same search without cache, server equally warm) | ~107 MB, 3 groups | date lookup 7–9 s, total 15.9 s | 4–6 s, total 9.6 s |
| | ~140 MB, 3 groups | 11–17 s, total 25.5 s | 4–5 s, total 16.2 s |
| | ~16 GB, 4 groups | 10 s | 4 s |
| | ~100 GB, 2 groups | 11 s | 6 s |
| | ~10 GB post from 2020, 1 group (first run fills the cache) | 14 s | 6 s |
| | ~2.6 GB post from 2019, 3 groups (first run fills the cache) | 23 s | 8 s |
| Stuck chunk: copies in parts, abort after 20 s | ~16 GB post, the server cut off one chunk | hung for over 10 minutes | 73–93 s, nothing given up |
| A chunk counts as hanging from its last received line, not from when it was sent | test suite, large chunks streaming slowly | aborted after 20 s in 1 of 5 runs | never (6 of 6 runs) |
| Idle connections take over stragglers after 1 s | test suite, chunks that fail / hang / are cut off | 3.5 / 2.2–2.6 / 3.0 s | 1.6 / 1.6 / 2.3 s |
| Overviews: ranges of 2,000, an idle connection takes over a straggler from its last line after 1 s | ~100 GB post, 252,321 overviews | overviews 39–66 s (one range of 5,000 took 39 s alone), total 100–134 s | overviews 12–22 s, total 43–67 s |
| Progress output per phase | – | technical numbers only | steps 1–3 in plain words |
| Date cache on request (`--build-date-cache`, one year) | ~16 GB post, 4 groups | planning 6–12 s | 7–8 s (little gain, see 10) |
| Header index (see 12) | ~137 MB post, link date 38.5 h off, ±12 h | not found after 169 s | found in 4–5 s |

Total times include a fixed 3 s countdown at the end of the program.

**Ideas, not done yet**
- **Share the date cache:** a year of one group is ~370 lines (~8 KB), so a ready-made file
  per server and group could be downloaded. Article numbers differ per server, so it would
  only help users of that server; and downloading files at start is a decision of its own.
- **Activity plot:** the date cache already gives articles per day per group.
- **Header index:** built (see 12). Open: which span to fill (e.g. the years before other
  indexers' coverage), and whether to store only the file base name (half the size).

## Ideas that could be adopted separately

The changes build on each other, but several are useful on their own and small enough for
a focused pull request. [ideas.md](ideas.md) describes each one in detail: the problem,
the approach, where it is in the code, what it brought and its commits.

| Idea | Size | Benefit |
|---|---|---|
| `parseDate` fix, `Close` race fix | tiny | correctness |
| `XFEATURE COMPRESS GZIP TERMINATOR` + truncation workaround | medium | complete answers when compressing |
| Skip `DATE` ping / redundant `GROUP` / repeated `OVER` | small | 3 fewer round trips per request |
| `XHDR Subject` + outward scan + early stop | large | the main speed-up |
| Battleship probing + hedging | medium | large or far-away posts |
| `NormalizeHeader` | small | finds posts with mangled umlauts and dashes |
| Date lookup with interpolation + date cache | medium | search window in 1–3 round trips |
| Re-request a stuck chunk in parts, abort after a timeout | small | no endless wait on the test provider's cut-off answers |
