# Findings for upstream (Tensai75: nntp, nntpPool, nntpDirectSearch, nzb-monkey-go)

Found while speeding up the NZB direct search (fork branch `turbo`, commits `620de4d` and
`049fc0e`). Line numbers refer to the upstream versions this fork is based on:
nntp `7281384`, nntpPool `5df6e01`, nntpDirectSearch `37e5ecf`.
All measurements: a large European provider, 40 connections, December 2026.

| # | Where | Kind | Severity |
|---|---|---|---|
| 1 | nntp `date.go` | wrong dates for `-0800 (UTC)` style Date headers | bug |
| 2 | nntpPool `NNTPConn.Close` + nntpDirectSearch timeout path | data race on the read buffer | bug |
| 3 | Provider server, relevant once compression is used | compressed answers truncated | server bug, client workaround |
| 4 | nntp `nntp_test.go` | `TestBasics` fails | test bug |
| 5 | nntp / nntpPool / nntpDirectSearch | 3 extra round trips per overview request | performance |
| 6 | nntpDirectSearch `MessageScanner` | full XOVER, no compression, no early stop | performance |
| 7 | nzb-monkey-go `http.go` | 30 s for a whole NZB download | bug |
| 8 | nzb-monkey-go `nntp.go` | `skip_check` in [DIRECTSEARCH] is read but never used | bug |
| 9 | nzb-monkey-go `main.go`, `logger.go` | debug log holds the extraction password, the NZBLNK and all credentials | privacy |

**Status in v0.4.0 (checked 2026-12-28):** 1, 2, 4, 5, 6, 7, 8 and 9 are still open
upstream (nntp v0.1.6, nntpPool v0.1.4, nntpDirectSearch v0.2.3). 3 only matters once
compression is used, which upstream does not do. All nine are fixed or worked around in
`turbo`.

---

## 1. `parseDate` ignores the numeric offset when a zone comment follows (bug)

**File:** `nntp/date.go`, `parseDate` (line 40).

**Symptom:** many Usenet posts carry Date headers like `Fri, 04 Dec 2026 13:53:30 -0800 (UTC)`.
`parseDate` returns `2026-12-04 13:53:30 +0000 UTC`, which is 8 hours off. The correct
value is `21:53:30 UTC`.

**Cause:** the layouts include `"-0700 (MST)"`. When the comment contains a known zone
abbreviation such as `UTC`, `time.Parse` takes the zone from the abbreviation and drops
the offset. The offset is the authoritative part of RFC 5322; the comment is free text.

**Impact:** wrong file dates in generated NZBs, and boundary scans (date to article
number) that are pulled hours away by such posts.

**Reproduce:**
```go
t, _ := parseDate("Fri, 04 Dec 2026 13:53:30 -0800 (UTC)")
fmt.Println(t.UTC()) // 2026-12-04 13:53:30 +0000 UTC   (expected 21:53:30)
```

**Fix** (`049fc0e`): drop a trailing ` (...)` comment before trying the layouts.
```go
func parseDate(date string) (time.Time, error) {
	if i := strings.LastIndex(date, " ("); i > 0 && strings.HasSuffix(date, ")") {
		date = date[:i]
	}
	for _, layout := range dateLayouts {
		...
```

---

## 2. `NNTPConn.Close()` races with a running read (bug)

**Files:** `nntpPool/nntpPool.go` `NNTPConn.Close` (line 449) → `nntp/nntp.go` `Quit`
(line 709). Triggered by `nntpDirectSearch/messageScanner.go` `overviewReader` on a line
timeout.

**Cause:** on a timeout, `overviewReader` calls `conn.Close()` while its reader goroutine is
still blocked in `r.ReadString('\n')` on the same `bufio.Reader`. `Close` starts
`go c.Conn.Quit()`, and `Quit` runs `c.r.Discard(c.r.Buffered())` and then reads the QUIT
answer through the **same** `bufio.Reader`. Two goroutines are now using one
`bufio.Reader`, which is a data race. (Found by code reading; I have not run the race
detector against the upstream timeout path.) Also, the socket is only
closed after the QUIT answer arrives, and that answer sits behind the large pending
overview response. So the stuck reader is not actually unblocked quickly.

**Fix** (`620de4d`): add `Conn.Abort()`, which only closes the network connection. Closing
a `net.Conn` while another goroutine reads from it is safe in Go: the read returns an
error. The goroutine that owns the connection then discards it as usual (`Close` + `Put`).
```go
// Abort closes the network connection immediately. It is safe to call from another
// goroutine while a read is in progress (the read then fails).
func (c *Conn) Abort() { c.conn.Close() }
```
Use `Abort()` wherever a connection has to be cancelled from another goroutine.

---

**Seen crashing (20 December 2026).** The same pattern is in
`nntpDirectSearch/boundariesScanner.go` `boundariesScannerOverview`: when all overview
requests for a range time out, it calls `Close()` on connections whose goroutines are still
reading (and reads the `conns` slice while they write it). Upstream crashed on two old posts
(2019, 2020) about 35 s into the boundary scan, in both runs:

```
panic: runtime error: slice bounds out of range [:6417] with capacity 4096
bufio.(*Reader).ReadSlice … nntp.(*Conn).readStrings … nntp.(*Conn).Overview
nntpDirectSearch.(*DirectSearch).boundariesScannerOverview.func1 (boundariesScanner.go:496)
```

Fix in the fork: the timeout path calls `Abort()` under a mutex, and each reader goroutine
closes its own connection after an error.

**Seen crashing again (25 December 2026), in `Quit` itself.** Upstream crashed on a 16 GB
post after 203 s, while switching to the second group:

```
panic: runtime error: slice bounds out of range [:4453] with capacity 4096
bufio.(*Reader).ReadSlice … bufio.(*Reader).ReadString
nntp.(*Conn).cmd … nntp.(*Conn).Quit (nntp.go:711)
created by nntpPool.(*NNTPConn).Close (nntpPool.go:452)
```

`Quit` runs in its own goroutine (`go c.Conn.Quit()`) and reads the QUIT answer with the
connection's `bufio.Reader`, while another goroutine may still read on it. Fix in the fork
(`a4a3ce6`): `Quit` never reads. It marks the connection closed (atomic flag, so later
commands fail), writes `QUIT` with a 2 s write deadline and closes the socket, which ends
any read still in progress with an error. A test runs `Quit` during a blocked read under
the race detector (`quit_test.go`); the old `Quit` fails it with `DATA RACE`.

## 3. A provider truncates some compressed XHDR/XOVER answers (server bug)

**Not a bug in the current upstream code:** upstream never enables compression. This is
a warning for anyone adding `XFEATURE COMPRESS GZIP`, which cuts the transferred volume
about 3–4× and helps a lot on fast connections (see 6).

**Observed:** for some article ranges, the test provider announces `221 ... [COMPRESS=GZIP]`, sends a
zlib stream and then `.\r\n`, but **the stream is never finished**. There is no final
deflate block and no Adler-32 trailer, and the last lines are missing. Example:
`XHDR Subject 59820233733-59820238732` in `alt.binaries.busy` returned 86,843 compressed
bytes. They decode to only 4,437 of the 5,000 lines, and the last one is cut off in the
middle. This is **deterministic** for the range, so retrying returns the same broken
answer. The server apparently does not flush its compressor before appending the
terminator.

**Effect on a naive client:**
- A reader that waits for the end of the zlib stream either blocks (no further data), or,
  with pipelining, reads `.\r\n` and the **next** answer as compressed data and fails with
  `flate: corrupt input before offset ...`.
- Scanning for `.\r\n` in the raw bytes is unreliable, because compressed data can contain
  that sequence.

**Proper fix: `XFEATURE COMPRESS GZIP TERMINATOR`.** The test provider advertises it
(`CAPABILITIES`: `XFEATURE-COMPRESS GZIP TERMINATOR`). In that mode the terminator line is
**inside** the compressed stream, the stream is **always finished**, and nothing follows it.
The known broken range above comes back complete (5,000 lines). The end of the answer is
simply the end of the zlib stream, and Go's decompressors stop exactly there (the
connection's `bufio.Reader` is an `io.ByteReader`). The fork now tries `TERMINATOR` first
(`EnableCompression`, `readTerminatedLines`) and only falls back to plain `COMPRESS GZIP`
with the workaround below.

**TERMINATOR does not fix every case (found 18 December 2026).** For some exact ranges the
server stops in the middle of its compressed stream and sends nothing more, but keeps the
connection open: no terminator, no error. Example: `XHDR Subject 4179913832-4179918831` in
`alt.binaries.quiet` (5,000 articles) returns 30,624 compressed bytes that decode to 4,293
lines, cut off in line 4,294, then silence. It is deterministic and happens on a fresh
connection with a single request (no pipelining, no reuse). One article more or less
(`…-4179918830` or `4179913833-…`) comes back complete in 0.1 s, uncompressed `XHDR`/`XOVER`
of the same range is fine, and `XZHDR` returns the identical truncated bytes. The server
does not offer standard `COMPRESS DEFLATE` (RFC 8054). The fork therefore re-requests a
chunk that hangs in parts (different bounds, different compressed bytes) and aborts copies
that hang for 20 s instead of waiting forever.

**Fallback client workaround for servers without TERMINATOR** (`049fc0e`, `nntp/fastread.go`):
1. **Sentinel:** every compressible command (`OVER`, `XOVER`, `XHDR`, `LIST`, …) on a
   compressing connection is followed by a `DATE` command (one per pipelined batch). The
   end of a compressed answer is then exactly `".\r\n"` followed by a status line
   (`\d\d\d `). Pending sentinel answers are consumed lazily before the next command.
2. **Byte-exact decompression:** the zlib/gzip reader gets an `io.ByteReader` wrapper over
   the connection's `bufio.Reader` (Go's flate never reads ahead from a ByteReader). The
   wrapper reports EOF when the next bytes are `.\r\n` plus a status line. This avoids
   wrapping the decompressor in a `bufio.Reader`, which would make flate continue into the
   next answer.
3. **Recovery:** complete lines received so far are delivered and `ErrCompressedTruncated`
   is returned. The ranged helpers then automatically request the rest, from the last
   article number seen + 1 (`HeaderLines`, `OverviewLines`, `HeaderLinesPipelined`; up to 8
   continuations, stopping when there is no progress).

Test: `TestCompressedTruncation` simulates the server behavior (sync-flushed, unfinished
stream) for plain, pipelined and overview requests, and checks that the connection stays
in sync afterwards.

Worth reporting to the provider as well: a compressed answer must contain the complete stream.

**Cause found (21 December 2026): the bytes handed to the compressor are an exact multiple
of 4,096.** The server compresses the answer in blocks of 4 KiB and finishes the stream only
after a short last block. When the answer is an exact multiple of 4,096 bytes, the stream
is never finished and the compressed output of the last block is lost. The server then
considers the answer done: the next command is answered at once, the connection stays usable.

- With `TERMINATOR` the compressed bytes are the lines **including** the final `.\r\n`;
  without it, the lines **without** it (the plain `.\r\n` follows the unfinished stream).
- The two known ranges: quiet group, `TERMINATOR`: 458,752 bytes = 112 × 4,096; busy group, plain GZIP:
  372,739 − 3 = 372,736 = 91 × 4,096.
- Predicted and checked: **37 of 37** ranges behave as the rule says (XHDR and XOVER, with
  and without `TERMINATOR`, 4 KiB to 448 KiB). Ranges one article shorter or longer come
  back complete. Uncompressed answers are never affected.
- Smallest reproducer: 45 articles whose `XHDR Subject` answer is exactly 4,096 bytes. The
  server sends only the 2-byte zlib header `78 01`, then nothing; a following `DATE` is
  answered normally.
- About 1 in 4,096 compressed answers is affected, which matches "2 of 940 chunks".

**Workaround (to do in a new client):** pipeline a `DATE` after every compressed request
also in `TERMINATOR` mode. A `111 ` line arriving while the stream is unfinished is this
bug, recognised at once instead of after a stall timeout. Then request the missing rest.
If nothing was decoded (the whole answer was one block), the same range would fail again:
split it in two halves instead. The current continuation stops in that case ("no progress").

**Suggested fix for the server:** after the last input block, always finish the stream
(`deflate(..., Z_FINISH)`, or the equivalent flush and end of the gzip/zlib writer),
whatever the size of that last block; do not make finishing depend on a block being shorter
than the buffer.

---

## 4. `TestBasics` fails on a clean checkout (test bug)

`go test ./...` in nntp `7281384`:
```
nntp_test.go:178: Quit shouldn't error: EOF
```
The test's fake connection ends before the QUIT answer, so `Quit` returns `EOF`. Either the
fake should answer `205`, or the test should accept `io.EOF` from `Quit`. In the fork the
test passes since `Quit` no longer waits for the answer (see 2).

---

## 5. Three avoidable round trips per overview request (performance)

Every chunk of the direct search costs up to four request/answer round trips instead of
one:

| Extra round trip | Where | Fix in the fork |
|---|---|---|
| `DATE` health ping on **every** `pool.Get` | nntpPool `checkConnIsHealthy` (line 418) → `ping` (line 460) | ping only connections idle for more than 5 s (`healthCheckGrace`) |
| `GROUP` on **every** connection checkout | nntpDirectSearch `getConn` (helper.go line 33) | `Conn.CurrentGroup()`; skip `GROUP` if the connection is already in the group |
| `OVER` sent first, rejected with `400` by the test provider (and others, as the code comment notes), then `XOVER` — on **every** request | nntp `Overview`/`OverviewReader` (lines 372, 444) | remember the rejection per connection, send `XOVER` directly afterwards |

Also: the connection's read buffer is 4 KB (`newConn`, line 194). Overview answers are
several MB, so the fork uses 256 KB.

---

## 6. Direct search reads far more than needed (performance)

`MessageScanner` reads full `XOVER` lines (~270 bytes per article) for the whole window
(−12 h…+12 h by default), uncompressed, oldest first, and always to the end. In big
groups this is several GB and saturates the line.

The fork adds `FastMessageScanner` (and `FastBoundaries`). On branch `turbo` the upstream
scanner is left untouched and selectable via `fast_scan = false`. Same search as the baseline
(`alt.binaries.busy`, a post 1.5 h from the given date, 40 connections, 100 Mbit/s line):

| | upstream | fork |
|---|---|---|
| total | 309 s | 11–15 s |
| headers read | 12.65 M full overview lines, ~3.3 GB | ~1.9 M subjects, compressed (~0.05 GB, estimated) |
| NZB | complete | identical |

How:
- `XHDR Subject` instead of `XOVER` (~80 instead of ~270 bytes per article),
  gzip-compressed (with the workaround from 3);
- start at the article of the provided date (found by `FastBoundaries`: `XHDR Date`
  probes of one article each on separate connections, without rounds: each answer places
  the next probe at once, galloping from the newest article first, then interpolating;
  the ends of every bracket are checked with the median of 5 dates; a probe slower than
  1.5 s gets a second copy) and scan outward;
- stop once the hits form a complete post (`[f/F]`, `(p/P)` via subjectparser);
- 5,000-article chunks, 2 pipelined requests per connection; a chunk that hangs on the
  server for more than 4 s is requested again before any new chunk, and the first answer
  wins (the loser is cancelled with `Abort()`);
- full `XOVER` only for the matching articles; NZBs are built by the existing
  `lineScanner`.

Config (`[DIRECTSEARCH]`, all default on): `compression`, `stop_when_complete` (and
`fast_scan` on branch `turbo`).

---

## 7. A whole NZB download gets 30 s (bug)

**File:** `http.go`, `defaultClient = &http.Client{Timeout: 30 * time.Second}`.

**Symptom:** a search engine finds the post, but downloading its NZB fails with
a `Client.Timeout` error (`... while reading body`) on a slow or busy line, and the (much slower) direct search runs instead.
`http.Client.Timeout` covers the whole request including reading the body, and a large
NZB (tens of MB for a 100 GB post) can take longer than 30 s although data keeps arriving.

**Fix in the fork** (`057873e`): no limit on the whole request but on silence: 30 s until
the answer starts, 30 s without data while it arrives (the timer restarts with every read),
10 minutes in total. Requests to targets with their own configured timeout keep it.

---

## 8. `skip_check` in [DIRECTSEARCH] has no effect (bug)

**File:** `nntp.go`, `initNntpPool`. luni's #57 adds `DirectSearch.SkipCheck` (default
true) and passes it to the pool, but the merge of #58 kept `SkipSSLCheck: true`, so the
certificate is never verified even with `skip_check = false`.

**Fix in the fork:** `SkipSSLCheck: conf.Directsearch.SkipCheck`, and the key is listed in
the generated config.

---

## 9. The debug log holds secrets (privacy)

**Files:** `main.go` (`Log.Info("Password: ...")`, `NZBLNK: ...`), every request URL with an
API key. With `debug = true` the log file keeps the extraction password, the full NZBLNK
(with `p=` and `t=`) and credentials such as the SABnzbd API key, Basic auth headers and
the Synology session id. Users attach such logs to bug reports.

**Fix in the fork:** `maskSecrets` in `logger.go` replaces all of them with `***` in the
log file (plain, URL-, HTML- and `%q`-encoded); the console still shows them.
