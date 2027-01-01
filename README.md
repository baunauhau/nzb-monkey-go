> **This branch is retired.** Development goes on in the branch
> [`monkey-turbo`](https://github.com/baunauhau/nzb-monkey-go/tree/monkey-turbo), on a new base.
> Please use the [latest release](https://github.com/baunauhau/nzb-monkey-go/releases/latest).

[![Release Workflow](https://github.com/Tensai75/nzb-monkey-go/actions/workflows/build_and_publish.yml/badge.svg?event=release)](https://github.com/Tensai75/nzb-monkey-go/actions/workflows/build_and_publish.yml)
[![Latest Release)](https://img.shields.io/github/v/release/Tensai75/nzb-monkey-go?logo=github)](https://github.com/Tensai75/nzb-monkey-go/releases/latest)

<img src="https://raw.githubusercontent.com/Tensai75/nzb-monkey-go/refs/heads/main/resources/nzb-monkey-go.svg" alt="Logo" width="128"/>

# NZB Monkey Go

A completely rewritten version in Golang of the [NZB Monkey](https://github.com/nzblnk/nzb-monkey), the reference implementation written in Python of how to handle a [NZBLNK](https://nzblnk.github.io/)-URI.
NZB Monkey Go also includes the functionality of the [NZBSearcher](https://github.com/Tensai75/nzbsearcher) so besides in the nzb search engines it can also search directly on the news server and create the NZB file from the article headers.

## Turbo fork

> **This is a fork** of [Tensai75/nzb-monkey-go](https://github.com/Tensai75/nzb-monkey-go)
> with a much faster **direct search**. All other features are unchanged; the badges and
> release links above point to upstream.

The turbo direct search reads only the subject headers (gzip-compressed where the server
supports it), starts at the article of the date in the link, scans outward and stops at the
first complete post. Probes on a grid around the start point find large posts that are far
away, and slow requests are re-sent on idle connections. The NZB is built by the upstream
code, so the result is the same.

Measured on one large provider (40 connections), same search window, identical NZBs:

| Post | Upstream | Turbo | Faster |
|---|---|---|---|
| ~107 MB, 3 groups, posted the day before | 60 s, ~721 MB | **9 s**, ~2 MB | 7× |
| ~140 MB, 3 groups, 11 months old | 102 s, ~977 MB | **11 s**, ~3 MB | 9× |
| ~16 GB, 4 groups | 451 s, ~5.2 GB | **59 s**, ~75 MB | 8× |
| ~100 GB, 2 groups | 884 s, ~9.2 GB | **43 s**, ~49 MB | 21× |

Best run of each side. Details: [docs/turbo.md#results](docs/turbo.md#results).

The main tricks:

1. **Read only the subjects, compressed**, instead of the full overview of every article:
   about 1/100 of the data.
2. **Start where the post is:** look up the article number of the date in the link (from a
   small local date cache when possible), scan outward from there and **stop** at the first
   complete post.
3. **Probe first:** all connections sample a coarse grid around the start, so a large post
   far away is hit within seconds.
4. **Keep every connection busy:** pipelined requests on all connections; a slow or stuck
   request is sent again on an idle connection, in parts, and never waited for forever.
5. **Crossposts:** plan all groups at once, search the smallest first, the others only
   around a post that is still incomplete.

- How it works, configuration, results: [docs/turbo.md](docs/turbo.md)
- Each idea on its own (problem, approach, code, effect, commits), for taking parts over:
  [docs/ideas.md](docs/ideas.md)
- Bugs found in the upstream libraries, with fixes: [FIXME.md](FIXME.md)

Branches: this one is the full turbo search. `turbo-minimal` carries only the core
speed-ups as a small series of commits on current upstream, for merging into other forks
(about 1,500 instead of 4,900 lines; see `docs/turbo-minimal.md` there). `turbo-history`
keeps the way here, with the classic scanners side by side.

A standalone successor, rebuilt from scratch around this search and reduced to the nzblnk
handling: [nzblnk-turbo](https://github.com/baunauhau/nzblnk-turbo). This fork stays the
option for everyone who wants nzb-monkey-go with all its features.

Ideas and code from this fork are free to be taken over upstream or into other forks.
Feedback via issues is welcome.

## Running the Monkey

Running the NZB Monkey Go is virtually identical to running the original NZB Monkey.

Differences are that in the configuration file, 'directsearch' can be enabled as an additional search engine in the section 'SEARCHENGINES' and an additional section 'DIRECTSEARCH' is included, with additional configuration options required for the direct search on the news server to work.

See the [NZB Monkey Go Wiki](https://github.com/Tensai75/nzb-monkey-go/wiki) for further information regarding installation and configuration.

Note that directsearch requires the NZBLNK to include the news groups (parameter 'g') and an additional parameter for the date ('d') when the post was uploaded to the Usenet.
Parameter 'd' can be provided either in the format 'DD.MM.YYYY' or as an unix timestamp.

![Monkey-Gif](https://github.com/Tensai75/nzb-monkey-go/raw/main/resources/nzbmonkey-go.gif)

## Windows and Linux binaries

The binaries are available on the [release page](https://github.com/Tensai75/nzb-monkey-go/releases).

For Arch Linux / Manjao user a AUR package is kindly provided by [nzb-tuxxx](https://github.com/nzb-tuxxx): https://aur.archlinux.org/packages/nzb-monkey-go-bin

### macOS Support

Please see the beta app bundle release here: [NZB Monkey Go v0.4.0-beta1 (darwin only)](https://github.com/Tensai75/nzb-monkey-go/releases/tag/v0.4.0-beta1).
Feedback and error reports are welcome!

The app bundle receives `nzblnk://` links from macOS and forwards them to the bundled
command-line tool. Its configuration is stored at
`~/Library/Application Support/nzb-monkey-go/config.txt`, keeping mutable settings
outside the signed application bundle.

**Before replacing an older app bundle**, preserve its settings:

1. Copy `NZBMonkeyGo.app/Contents/MacOS/config.txt` (if present) to a safe backup
   location. In Finder, use **Show Package Contents** to access the old app's files.
2. Create `~/Library/Application Support/nzb-monkey-go` if needed and copy the
   backed-up file there as `config.txt`. If a configuration already exists there,
   keep it unless you explicitly want to restore the old settings.
3. Replace the old `.app` only after preserving the configuration.

A legacy configuration beside the executable is migrated automatically only while
that file is still present, no configuration exists at the new location, and no
explicit `--config` path is provided. After copying the file, the app attempts to
delete the legacy file. If deletion fails, migration still succeeds and a warning
asks you to delete the legacy file manually.

Replacing the old `.app` first removes its embedded configuration, so the new app
cannot recover it.

The macOS URL handler does not write a separate log. Enable `debug = true` in
`config.txt` to write the debug log to `~/Library/Logs/nzb-monkey-go.log`.

If a push to a SABnzbd or NZBGet server on the local network fails with
`no route to host`, allow NZB Monkey Go in macOS System Settings >
Privacy & Security > Local Network, then retry the NZBLNK link. The app
includes `NSLocalNetworkUsageDescription` to explain this permission.

When the `EXECUTE` target is enabled, a missing configured `nzbsavepath` is created
automatically. This is required for links opened from a browser, where no terminal
is available to answer an interactive directory-creation prompt.

## Logging

If debug logging is enabled, the log file is written to the following locations:

- Windows: `logfile.txt` in the same directory as the executable
- Linux: `/tmp/nzb-monkey-go.log`
- macOS: `~/Library/Logs/nzb-monkey-go.log`

**In this fork** the debug log masks passwords, a title of its own, user names, API keys
and other credentials (also inside URLs) with `***`; header, groups, date and host names
stay (details: [docs/turbo.md](docs/turbo.md)). Still have a look at the log before you
share it with third parties.

## Contribution

Please refer to [CONTRIBUTION.md](CONTRIBUTION.md).
