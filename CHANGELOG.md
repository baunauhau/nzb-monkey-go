## Change log

#### v0.6.0 (fork of baunauhau)

- the releases of this fork are numbered without "-turbo" from now on; this one follows
  v0.5.0-turbo.2
- merged luni's v0.4.8: its changes were here already
- direct search: large posts are found faster on a fast server. The patterns that take a
  subject apart were prepared again for every segment, one segment at a time: 12 s for a
  post of 250,000 segments. Now they are prepared once, and each file's subject is taken
  apart only once

#### v0.5.0-turbo.2 (fork of baunauhau)

- fast scan: a segment could be missing without any warning when two copies of a range
  were read at the same time and the scan ended at that moment

#### v0.5.0-turbo.1 (fork of baunauhau)

- passwords, API keys, tokens and other credentials are shown as *** in the
  output and in the debug log, there user names and the title too. New option
  show_secrets / --show-secrets shows them
- control characters from links, servers and search engines no longer reach the
  terminal or the log
- NZB_MONKEY_LOG (environment): another log file for this run
- directsearch: a link without a date is searched too: the date is asked for
  (5 s), else the search goes backwards from now (no_date_hours)
- directsearch: nothing found: the fast scan doubles the time window twice
  (widen_window) without reading again what was searched, then asks whether to
  search one four times as wide
- directsearch: a time on the full hour is a placeholder, not the exact time
  of the post: the window is sampled before the scan starts there
- pool: a connection the server ended frees its slot at once; only connections
  cut by us hold it for 5 s
- directsearch: on a slow server a request is sent a second time only after
  twice its usual answer time (at least 4 s, at most 12 s), and a chunk
  waiting behind another one on the same connection no longer counts as
  silent. Fewer connections are cut, so fewer are refused and more stay open:
  on a simulated slow server 45 instead of 270 copies and 58 instead of 73 s
- directsearch: the classic date lookup (fast_scan = false) no longer cuts the
  copies of a request that lost: with few connections they were all gone after
  a few steps and the search stood still for 5 s at a time (21 s for a post
  that takes 1 s)
- web service: SABnzbd is paused for links without a date too, they are
  searched as well; the job list hides the password in a link
- fast scan: a group the server hardly answers, or a large one without the post, no longer
  holds up the others (parallel_groups): connections it has no work for go on to the next
  group, and after 3 seconds up to half of them read samples there
- direct search: a post missing less than 0.5 % of its segments, with enough par2 data to
  repair them, is sent to the targets at once; then you have 10 seconds to let the search go
  on for a complete version (enough_missing_segments_percent)
- fast scan: ranges the server did not answer are read again at the end if they lie near the
  post, and a post found incomplete well inside the window no longer starts a wider search
- binsearch: results older than a month (shown as "1 month") were not found at all
- macOS: --register makes the app the default for nzblnk links. Before, another app that
  held them kept them although success was reported
- SABnzbd's two keys have a setting each, named as in SABnzbd: apikey and nzbkey. An API Key
  in nzbkey (older configurations) is moved to apikey at the next start, the old file is
  kept as config.txt.old. A warning says so if only the NZB Key or a wrong key is set
- SABnzbd is paused while the direct search runs, not only in the web service
  (pause_for_search), if it is downloading and is a target
- merged nzb-monkey-go v0.5.0 (Tensai75) without its scanner: date search at
  the indexers, NZBIndex and Binsearch skipped for posts older than their 400
  days, a choice between several results ([INDEXER] section). With --no-wait
  and in the web service the first result is taken without asking
- a day in a link stays the local day (v0.5.0 reads it as UTC): on 58 links,
  the four posts made between 0:00 and 1:00 German time name the German day

#### v0.4.8


- directsearch: the classic date lookup (fast_scan = false) no longer cuts the
  copies of a request that lost: with few connections they were all gone after
  a few steps and the search stood still for 5 s at a time
- pool: a connection the server ended frees its slot at once; only connections
  cut by us hold it for 5 s
- directsearch: on a slow server a request is sent a second time only after
  twice its usual answer time (at least 4 s, at most 12 s), and a chunk
  waiting behind another one on the same connection no longer counts as
  silent. Fewer connections are cut, so fewer are refused and more stay open:
  on a simulated slow server 45 instead of 270 copies and 58 instead of 73 s
- fast scan: a group the server hardly answers, or a large one without the post, no longer
  holds up the others (parallel_groups): connections it has no work for go on to the next
  group, and after 3 seconds up to half of them read samples there
- fast scan: ranges the server did not answer are read again at the end if they lie near
  the post
- fast scan: a segment could be missing without any warning when two copies of a range
  were read at the same time and the scan ended at that moment
- directsearch: the coarse probe grid has 400 probes at most (the finer grids
  stay inside it): on a busy group's two-day window it had ~1,000, and every
  connection probed for 10+ s before the chunks at the start were read

- directsearch: links with a day only are read outward from the afternoon
  (16:00) and the morning (06:00) at once instead of from noon; the first
  hit moves both fronts to it

- directsearch: the fast scan's probe grid has a 2.5-minute spacing (was 5,
  at least 10,000 articles) and finer grids of half the pitch after it, down
  to 5,000 articles, read by a fifth of the connections while the others
  scan: a post spanning fewer articles than the spacing is no longer stepped
  over (a 16,000-article post 3.5 M articles from the link time took 90 s)

- directsearch: fast_scan is the default now (false keeps the classic
  scanner), and max_scan_articles defaults to 1,000,000,000: a busy group
  holds about 500 million articles in two days, a correct window the old
  bound of 100 million skipped

- directsearch: posts without a file counter ("name" yEnc (1/50), no [n/N])
  no longer count as complete after their first file - the subject parser
  reads them as file 1 of 1. The fast scan now stops on such a post once all
  its files are complete and the articles around its hits (a quarter of their
  span on each side, at least 5,000) hold no other file of it

- directsearch: a range of the classic scan that keeps timing out is skipped
  with a warning instead of cancelling the whole scan ("message scanner
  cancelled" after a few slow first lines on busy servers); ranges also keep
  the connection's group instead of sending GROUP before each one

- directsearch: the classic scanner honours stop_when_complete too - it reads
  its ranges outward from the article at the link's date and stops once the
  matched subjects form a complete post (in 2,500-article ranges then, as the
  fast scanner); the remaining groups are then skipped.
  Posts without file counters never count as complete

- directsearch: an empty overview answer no longer ends the date lookup - of
  the parallel tries the first answer won even without lines, so one backend
  answering a range empty ended the search with "no messages found within
  search range" or turned the binary search the wrong way. The edge probes
  also move inward when a group's first articles are expired

#### v0.4.7

- directsearch: date probes and the legacy boundaries overview now drop
  header lines outside the range asked for - giganews-family servers answer
  an empty range with the next existing articles after it, and their dates
  were being recorded at the probed position (mispositioned window edges and
  poisoned cache points). Scan and fusion reads already dropped them
  (reported by @baunauhau)
- nzblnk: a group with its prefix written twice ("a.b.alt.binaries.x",
  "a.b.a.b.x", "alt.binaries.alt.binaries.x") now reads as the group it
  names instead of a group no server has (issue #35, ported from
  nzblnk-turbo)

#### v0.4.6

- directsearch: a copy cancelled or cut with its answer still buffered no
  longer counts its whole range as read - only what it actually delivered
  counts, the rest is read again. Before, segments behind such a cut copy
  could be missing from the NZB (observed on a 2 GB post: hundreds to
  thousands of missing segments in 3 of 8 runs). And a pipelined copy that
  already read the completed chunk whole and moved on to other open chunks
  is not cut any more (PR #36, thanks @baunauhau)
- directsearch: the fusion scan's end now waits for the overview hits its
  workers still have in flight - before, a hit could be counted after the
  stats were taken, race with phase 2 reading the delivered map, or be sent
  after the line channel closed (PR #37, thanks @baunauhau)
- pool: a cut connection's dial slot is now held for 5 s instead of 3 s -
  measured on Eweka a mid-answer cut counts server-side for up to ~5 s, and
  the longer hold removed the 502 refusal bursts in nzblnk-turbo's busiest
  scan test (309 refusals before, 0 after)
- directsearch: a losing hedge copy is no longer cut mid-answer but read out
  within the drain grace (fastDrain, 2 s): a connection cut in the middle of
  an answer keeps the request counting on the server for seconds after and
  feeds the 502 bursts under load (measured by nzblnk-turbo on Eweka: median
  ~1 s, up to ~5 s). A copy that reads its stream out now returns its
  connection to the pool although cancelled; black-hole chunks and shutdown
  paths still cut at once (issue #33)

- directsearch: the coarse probe grid has 400 probes at most (the finer grids
  stay inside it): on a busy group's two-day window it had ~1,000, and every
  connection probed for 10+ s before the chunks at the start were read

- directsearch: links with a day only are read outward from the afternoon
  (16:00) and the morning (06:00) at once instead of from noon; the first
  hit moves both fronts to it

- directsearch: the fast scan's probe grid has a 2.5-minute spacing (was 5,
  at least 10,000 articles) and finer grids of half the pitch after it, down
  to 5,000 articles, read by a fifth of the connections while the others
  scan: a post spanning fewer articles than the spacing is no longer stepped
  over (a 16,000-article post 3.5 M articles from the link time took 90 s)

- directsearch: fast_scan is the default now (false keeps the classic
  scanner), and max_scan_articles defaults to 1,000,000,000: a busy group
  holds about 500 million articles in two days, a correct window the old
  bound of 100 million skipped

- directsearch: posts without a file counter ("name" yEnc (1/50), no [n/N])
  no longer count as complete after their first file - the subject parser
  reads them as file 1 of 1. The fast scan now stops on such a post once all
  its files are complete and the articles around its hits (a quarter of their
  span on each side, at least 5,000) hold no other file of it

- directsearch: a range of the classic scan that keeps timing out is skipped
  with a warning instead of cancelling the whole scan ("message scanner
  cancelled" after a few slow first lines on busy servers); ranges also keep
  the connection's group instead of sending GROUP before each one

- directsearch: the classic scanner honours stop_when_complete too - it reads
  its ranges outward from the article at the link's date and stops once the
  matched subjects form a complete post (in 2,500-article ranges then, as the
  fast scanner); the remaining groups are then skipped.
  Posts without file counters never count as complete

- directsearch: an empty overview answer no longer ends the date lookup - of
  the parallel tries the first answer won even without lines, so one backend
  answering a range empty ended the search with "no messages found within
  search range" or turned the binary search the wrong way. The edge probes
  also move inward when a group's first articles are expired

#### v0.4.5

- directsearch: servers that share one spool and so the same article numbering
  now share their date cache points - a date lookup that already ran on one
  needs no new positioning on the other. Pairs come from the cached points
  themselves (auto-detected once enough days are recorded on both) or from the
  new dates_as setting in section DIRECTSEARCH, and are kept in
  same-numbering.txt in the date cache (issue #17, ported from nzblnk-turbo)

#### v0.4.4

- directsearch: scan chunks near found hits can be read as overview lines
instead of subject headers (new xover_scan setting: off = never, near = chunks
within 10,000 articles of a hit, all = always; default off, fast_scan only).
Hit lines then feed the NZB build during the scan itself and their ranges need
no second read in phase 2. Fusion only engages once hits are known, so scans
of large posts benefit most while misses never pay the higher per-line cost
of overview lines (issue #31)

- directsearch: new max_scan_articles limit for one group's search window
(default 100,000,000, 0 disables). When date positioning fails to narrow the
window it can span the whole group - billions of articles on big servers -
and the scan would run for hours while blocking everything else; oversized
windows are now skipped with a warning instead (issue #32)

- directsearch: a scan now ends with a machinery summary in the regular log -
how many copies went out, how many of them hedged or retried, how often ranges
were reaped or split and whether the outage detection engaged - so silent-tail
and server-trouble behavior is visible without the debug log; the summary also
counts the articles of the subject scan and the lines of the hit-range overview
read separately plus how long each phase ran, the numbers that decide whether
fusing the two scan phases would pay off

- directsearch: a scan chunk that is still receiving lines, but slowly, is
taken over at the scan tail once it has run twice the median chunk time - the
silence-based doubling never fires for it because it never goes quiet (adapted
from nzblnk-turbo's slow copies)


- nzbking, easynews: strip tildes from the search string - a tilde breaks the
search backends and the query came back empty (ported from upstream v0.4.1)

- directsearch: date positioning can no longer be hijacked by forged repost
dates - reposted articles keep their original Date headers, so a big repost
forms a dense old-dated region inside the group that a beyond-retention
target's bracket could converge onto whenever the group-start end check found
nothing (expired edge articles or a transient failure). The edge probes are
now anchors that march inward geometrically until a checked 5-article median
proves the real timeline edge, and only such a verified anchor may collapse a
target window to the group edge - a scan that ground 6.7 million garbage
articles on this path now ends in under a second (issue #32)

#### v0.4.3

- directsearch: a scan where nothing arrives anywhere no longer burns the ranges' retries on what is really a dead server or line: such failures pause the sends for a moment that grows from 0.5 to 8 s while an alive probe re-reads an article the server delivered before - it answering clears the pause at once - and a scan that still sees nothing after a minute ends as "the server answered nothing" instead of a pile of failed ranges (adapted from nzblnk-turbo's outage detection)

- directsearch: a chunk that stays silent although it was already doubled is declared dead after 8 s (a lone copy: 16 s) - its copies are cancelled, count as failed, and the unread rest is read in pieces at once instead of each copy waiting out its stall timeout. A range the server never answers now costs seconds instead of up to a minute, and the threshold scales with the p90 of the read times seen so far so a slow but healthy server keeps its chunks (adapted from nzblnk-turbo's dead-after reaper)

- directsearch: once a scan has nothing new left to send, a silent chunk is doubled after 1 s instead of the regular hedge time, so the tail no longer waits on its slowest chunk alone (adapted from nzblnk-turbo's idle hedge)

#### v0.4.2

- directsearch: a scan that completes on its own no longer cuts the answers still in flight - the workers read them out in the background while the next phase already starts, so the connections return to the pool clean instead of counting server-side through the abort grace. Measured in the latency harness: an early-stop scan at the production chunk size drops from the 3.6 s grace floor to 1.3 s, and a scan end no longer costs a round of re-dials

- nntp: a pipelined range whose compressed answer was cut no longer counts as read when the pipeline dies before the missing tail could be re-asked - the articles of the tail were silently skipped before, now the scan keeps only what truly arrived


- directsearch: hedged, retried and rescue copies of a scan chunk now continue after the articles the copies before them already delivered instead of reading the whole range again, and every article is delivered exactly once even when overlapping copies race (coverage tracking adapted from nzblnk-turbo). A stalled chunk's extra copy now costs only the unread rest - in the measurement harness 1500 instead of 2500 articles for a chunk whose first copy stopped after 1000 of 2500 lines - and copies making progress are hedged only when they go silent, not merely because they are slow

- pool: a connection cut in the middle of an answer keeps its dial slot for 3 s so the server has time to stop counting it before a replacement is attempted, and a 482/502 refusal within 10 s of an own cut is treated as settling - retried shortly without lowering the connection limit - instead of evidence of a smaller account plan

- directsearch: subject scans that may stop early now read in 2500-article chunks instead of 5000; measurements against a latency model fitted from a real provider show this roughly halves the subject traffic per search (in-flight chunks read past the post dominate the waste), while full scans keep the larger request size that suits them

- security: reject links whose group names carry command-injection characters (a line break in g= could run commands over the logged-in connection), and refuse to send any command holding a line break or NUL at the wire; control characters are dropped from link titles and passwords

- synced with upstream v0.4.0: category resolution now happens per target with strict modes - configured per-target categories only apply with `categorize = "default"` (previously they were silently applied as fallback in any mode), and a category given as argument now applies to all targets including EXECUTE category folders
- nzb validation: NZBs with zero total segments or negative byte sizes are rejected as invalid instead of being processed with tolerance guards
- upstream v0.4.0 also brings macOS App bundle support, per-server connection validation and the merged versions of the pull requests #52-#65 series
- nzbking: add support for authenticated searches after NZBKing became login-only
- nzbking: persist the authenticated session and rate-limit backoff per config so web-service jobs do not sign in repeatedly (`persist_session`, `session_path` in section NZBKING)
- nzbking: honor capped `Retry-After` delays on authenticated searches/downloads and avoid treating NZB content containing the sign-in notice as a login page
- nzbking: make the opt-in live integration test use a stable Big Buck Bunny result instead of the first hit for a generic query
- directsearch: optional subject-first fast scanner (`fast_scan`, `stop_when_complete` in section DIRECTSEARCH) adapted from nzblnk-turbo: date-positioned parallel window lookup, compressed subject scanning outward from the NZBLNK date, early completion detection, duplicated slow requests and full overview fetches only for matching articles
- directsearch: normalized header matching now tolerates whitespace differences and non-ASCII characters dropped or mangled by posting tools, in both fast and cached/classic scan paths
- nntp: support compressed XHDR/XOVER line streaming via XFEATURE COMPRESS GZIP TERMINATOR, larger read buffers, fewer pool health-check round trips, correct parsing of Date headers with trailing zone comments and a read-free idempotent QUIT close path
- nntpPool: fix cancellation of one caller closing the shared connection pool and blocking forever while waiting for a new connection
- directsearch: fast-scan results participate in the exact-result cache when `cache` is enabled; corrupt result objects are treated as misses and decompressed result objects are size-capped
- directsearch: harden fast scanning against cancellation stalls, permanently unavailable connections and probe retries that must not affect scan coverage
- directsearch: ignore implausibly spread or date-inconsistent partial posts when narrowing later groups, and reject impossible file/segment counters during fast-scan completion detection
- directsearch: split repeatedly failing fast-scan ranges into smaller pieces before dropping coverage, so one broken compressed or backend response does not make a post look incomplete
- nntpDirectSearch: bound the initial GROUP selection and discard the connection when it fails, matching the timeout handling of later scan commands
- nntp: drop a duplicated Adler-32 stream checksum that some servers append after compressed answers (would corrupt the next response), and treat a connection closed before the greeting as a refusal - not a failure - when other connections are already open (both quirks documented by nzblnk-turbo)
- nntp: hand-parse the usual overview date form instead of trying 48 layouts per line - about 60x faster on the common forms, ~20x overall on a large read (nzblnk-turbo)
- directsearch: the fast scan orders its remaining chunks around the first hit of the scan itself, not only around probe hits - fewer chunks read until a post completes (nzblnk-turbo)
- directsearch: fast-scan date lookup is now continuous (algorithm adapted from nzblnk-turbo): single-article probes refine the date brackets in place with 5-article median end checks and duplicated slow probes, replacing the round-based boundary scan
- directsearch: scans now overlap pending date lookups - a group's scan starts once its window is verified and provably the smallest, while lookups still running yield connections to the scanner
- directsearch: persistent per-server/group date-point cache for the fast scanner (`date_cache`, `date_cache_path`, `date_cache_size` in section DIRECTSEARCH, on by default); cached points seed probe placement, are re-verified on the server, and groups whose article numbering was reset are detected automatically
- directsearch: narrowing lookups for later groups after an incomplete post now run in the background instead of blocking the scan
- nntp: recover compressed answers the server cuts without finishing the stream (the 4,096-byte fault documented by nzblnk-turbo): every compressed request is followed by a pipelined DATE whose answer ends the stream early when cut - the missing tail is then asked for again at a different size, or the range is halved, instead of stalling and disabling compression for the rest of the scan
- nntpPool: a connection refused by closing before the greeting is retried once a minute instead of every conn_wait_time - the provider answering that way blocks the account for a while, and immediate redials make the block longer (nzblnk-turbo)
- nntp: use the compressed XZHDR/XZVER variants when a server refuses XFEATURE COMPRESS GZIP but lists them in CAPABILITIES - the fast scanner's subject reads and hit-range overview fetches then stay compressed on such servers; a server refusing them anyway falls back to plain requests (nzblnk-turbo)
#### v0.4.1

#### v0.4.0

- categorize: resolve categories per target and add a default categorization mode
- darwin: updated build settings for macOS compatibility creating a proper App bundle (thanks @dailytrap and @Houtek)
- general: several general improvements and fixes (thanks @luni)
- searchengines: add support for authenticated NZBKing search
- directsearch: several improvements and fixes for better handling of overview timeouts and cancellation
- general: update dependencies and Go version to 1.26.0
- service: new `--serve` web service mode with embedded single-page UI and JSON API (SERVE config section): accepts NZBLNK URIs and runs each job as a subprocess through the regular pipeline
- service: SABnzbd integration - the SABnzbd queue is paused while a directsearch job runs (sabnzbd_pause) and the resulting NZB is pushed via the SABnzbd API; authentication reuses the SABnzbd web UI login when available, with an optional static token (sabnzbd_auth, token)
- browser: Violentmonkey userscript for sending NZBLNK links or selected NZBLNK text directly to the web service via a right-click menu, with configurable service URL/access token and manual completion of missing group/date parameters
- config: sabnzbd.ini import (`ini`, `use_server_credentials` in section SABNZBD): credentials of all enabled usenet servers (in priority order) and the SABnzbd API settings fill unset configuration fields
- directsearch: multi-server fallback - when several servers are configured (e.g. all enabled servers imported from sabnzbd.ini), a miss or failure on one server retries the search on the next; each server keeps its own connection limit and cache namespace
- deploy: generic systemd unit template with JoinsNamespaceOf support so the service can run in the same network namespace as SABnzbd
- directsearch: fix missing GROUP selection and pool poisoning on cancellation in the overview cache path, fix `~` expansion for cache_path
- directsearch: new optional local overview cache (`cache`, `cache_path`, `cache_size` in section DIRECTSEARCH): scanned message ranges are stored gzip compressed and skipped on subsequent searches, for any search term and for partially overlapping ranges
- searchengines: generic Newznab support - any Newznab indexer can be registered via the NEWZNAB config section and weighted in SEARCHENGINES
- directsearch: compressed overview fetches via XZVER in the cached scanner (`compression` in section DIRECTSEARCH, default on) - cuts transferred overview data roughly 3-8x on supporting servers, supports the Astraweb yEnc-deflate and Diablo zlib-stream variants, and falls back to plain requests when compression is unsupported or broken
- directsearch: result cache - each finished search stores its outcome (hit lines or miss marker) per server+group+header+date-window; an identical search is answered instantly for 24h, skipping even the boundary scan
- new `--no-wait` flag to skip the end-of-program countdown (used automatically by jobs submitted via the web interface)
- directsearch: fix panic on connection close during in-flight overview reads - vendored nntp/nntpPool now close sockets without reading the QUIT reply (bufio.Reader is unsafe for concurrent use)
- various bug fixes, stability improvements and extended test coverage including full pipeline integration tests
- CI: GitHub Actions workflow running gofmt, go vet, race-enabled tests and cross-platform builds; dependabot enabled

#### v0.3.3

- directsearch: fix: avoid overview reader restart deadlock on simultaneous timeouts during message scan
- directsearch: fix: handled exact-match case during boundary scan with new withinBoundaryTolerance() function

#### v0.3.2

- easynews: new option to use subject search instead of keyword search (may be more accurate but does not find obfuscated uploads)
- easynews: change result sort order to newest (instead of alphabetically) and new option to sort by oldest (instead of newest)
- easynews: group results by Easynews' setID instead of using a custom grouping routine

#### v0.3.1

- fix: update easynews search url to get more than 100 results (unfortunately, API is limited by easynews to 1000 results)
- refactor: consolidate HTTP helpers into http.go with improved error handling for search engines
- fix: minor fixes

### v0.3.0

- directsearch logic moved to a separate package for better modularity and maintainability with the following changes:
  - switch to parallel boundary scan for improved performance in finding first and last message numbers
  - highly improved scanner robustness and boundary date detection using average dates over a range of messages instead of relying on single messages
  - rate measurement and logging for directsearch operations
- new option to limit directsearch to one instance at a time to avoid potential too many connections errors
- new option to make the progress bar counter optional
- reduced line size and switch to ANSI codes for progress bar display for better visual appearance with optional deactivation
- Easynews added as a new search engine option (requires an Easynews account to work)

#### v0.2.1

- fix: fix for nil pointer panic during first and last message search
- fix: fix for additional potential race conditions during first and last message search

### v0.2.0

#### New feature: improved directsearch with streaming overview reading for better reliability and performance

##### Main changes

- Replaced directsearch batch overview processing with streaming line-by-line reading
- Added overviewReader() function that reads individual overview lines from NNTP server
- Decoupled reading lines from processing of matching lines for better concurrency
- Added OverviewTimeout configuration parameter (default: 5 seconds)
- Added OverviewRetries configuration parameter (default: 3 retries)
- Implemented timeout handling with automatic restart of failed overview readers
- Added recovery mechanism for partial failures via maybeRestartOverviewSearch()

##### Additional changes

- Added Debug() function to Logger struct for debug-level logging
- Debug messages only written to log file (not console) when debug mode enabled
- Added debug logging for connection pool status (every 5 seconds)
- Improved warning filtering (502 errors logged as debug instead of warnings)
- Updated Go version from 1.24.0 to 1.25.0
- Updated multiple dependencies (nntp, nntpPool, progressbar, etc.)
- Various transitive dependency updates

#### v0.1.19

- fix: sanitize filenname before writing the NZB file (closes #35)
- refactor: use `Terminal=true` in the linux desktop file to open user's default terminal and run the app executable directly (should fix the issue where nzb-monkey-go does not start on some linux distributions)(closes #34)
- fix: provide NZBLNK argument in single quotes in the linux desktop file in order to avoid problems with special characters in the NZBLNK interpreted by the shell

#### v0.1.18

- refactoring of the search for the first and last message of the NZB direct search (should hopefully help to avoid errors in some strange edge cases)
- fix: remove nzbindex_beta from default config

#### v0.1.17

- fix: update nzbindex and remove nzbindex_beta

#### v0.1.16

- fix: don't panic on null values in json responses
- new feature: zip compression support for NZB file uploads to SABnzbd (thanks @BearsWithPasta)

#### v0.1.15

- adding new search engine nzbindex_beta

#### v0.1.14

- clean search string for NZBKing & url encode search string (should fix some issues with NZBKing)
- use cyan instead of blue
- use nntpPool instead of nntp
- use strings.Contains instead of regexp for directsearch
- update subjectparser to v0.1.1
- fix: actually set defaults as given in config comments (thanks @wilriker)
- complete rewrite of the start and end message search functions

#### v0.1.13

- fix for directsearch not working on some usenet servers which actually return the correct error response for unknown commands
- better color output support for windows
- update of all dependencies
- 32bit builds removed from build script

#### v0.1.12

- new option to have several targets, seperated by commas
- new option for category subfolders when using EXECUTE
- update of cleanup routine for better error handling and taking into account the category subfolders
- fix for success messages not written to the log file

#### v0.1.11

- update of binsearch.info urls (new API)
- removal of binsearch alternative servers (no longer available)
- fix for panic if an NZB file with no file entries is returned
- fix for panic if no searchengine is set in the configuration file
- new behavior: don't exit in case of unknown values for the searchengines

#### v0.1.10

- fix for wrong error "start date of search range is newer than latest message" [fixes https://github.com/Tensai75/nzb-monkey-go/issues/20]
- new behavior: the program stops searching after a 100% complete NZB file has been found if best_nzb = true (Thanks @[wilriker](https://github.com/wilriker)). This makes perfectly sense because the first NZB who was found to be 100% complete would be used anyway also if all further search engines were searched as well.

#### v0.1.9

- fix for Basic Auth not working after code refactoring

#### v0.1.8

- fix for wrong category assignment [fixes https://github.com/Tensai75/nzb-monkey-go/issues/18]
- fix for the "not well-formed (invalid token)" error when the inner XML text contains special HTML characters
- fix for the wrong search interval and other problems when searching for first and last message number
- additional output of information during scanning (first/last found message number and message number scan range)
- addition of the time zone when displaying date and time
- minor changes

#### v0.1.7

- fix for panic upon connection errors and various problems with connection pool (Thanks @[wilriker](https://github.com/wilriker)) [fixes https://github.com/Tensai75/nzb-monkey-go/issues/14]
- minor code refactoring and clean-ups (Thanks @[wilriker](https://github.com/wilriker))
- addition of a GitHub Action for automatic builds for several architectures, including debian packages for linux and darwin builds (Thanks @[reloxx13](https://github.com/reloxx13))

#### v0.1.6

- possible bug fix for the occasional "too many connections" errors
- bug fix for the progress bar not progressing for further groups after first group was scanned
- improved indexing of message subjects (improved hashing of file names for better differentiation)

#### v0.1.5

- Linux version: the config file is moved to `~/.config/nzb-monkey-go.conf` for better compatibility with packed distribution (an existing config.txt file in the application directory will be automatically moved to the new location during the first execution)
- Linux version: if debug is enabled, the log file is now created as `/tmp/nzb-monkey-go.log` for better compatibility with packed distribution
- All versions: the `nzbsavepath` in the `[EXECUTE]` section of the config file must now be an absolute path or a relative path to the user's home directory
- All versions: default path for `nzbsavepath` in the `[EXECUTE]` section of the config file changed to `./Downloads/nzb`.
- some minor bug fixes and typo fixes (thanks @nzb-tuxxx)
- executables are now named `nzb-monkey-go(.exe)` (previously `nzbmonkey-go(.exe)`)

#### v0.1.4

- Fix: progress bar not updating when scanning for messages

#### v0.1.3

- Fix: in some circumstances when more the one group was specified, only the first group was searched
- The user is now informed if a NZB file is skipped due to incompleteness
- NZBLNKs are now checked whether several groups are specified within a single 'g' parameter (to account for malformed NZBLNKs, e.g. where groups are separated by a space or a comma)
- Addition of 'forward_hours' config parameter for direct search (to account for that unix timestamps sometimes are the start time of the upload and not the end time)
- Addition of 'debug' also as a config file parameter (if set to true the cmd line output will be saved to logfile.txt)
- Addition of 'first_group_only' config file parameter to search first group only during direct search (based on how messages are stored on news servers, the chance to get different results in different groups is virtually zero)

#### v0.1.2

- Fix: Move arguments and config functions to main() to avoid blocking of SIGINT
- Graceful handling of manual aborts

#### v0.1.1

- Fix: ignore case if checking for categories (THX @shyper)

### v0.1.0

- New flag '--register' to force registering the NZBLNK

#### v0.1.0-rc1

- Make SSL check skip a configurable option

#### v0.1.0-beta4

- Fix panic on NNTP connection errors and empty connectionGuard channel if no connection was established.

#### v0.1.0-beta3

- directsearch: new configuration parameter "skip" (default true). If set to true directsearch is skipped if a valid NZB file was already found.
- Fix for the message scan getting stuck on errors.
- Fix for incorrect parsing of the configuration file for values containing a "#" character.
- Reduced default threshold for missing files and segments.

#### v0.1.0-beta2

- Waiting time before exiting the programme is now configurable
- directsearch: Change of the configurable time span for the search backwards from days to hours.

  If the parameter date is specified as Unix timestamp, the search starts from date minus the configured number of hours and goes up to date plus 1 hour (as buffer).
  If the parameter date is specified as DD.MM.YYYY, the search will cover the whole day plus the configured number of hours of the previous day.

- Bug fixes and elimination of race conditions

#### v0.1.0-beta1

- first public release
