[![Latest Release](https://img.shields.io/github/v/release/baunauhau/nzb-monkey-go?logo=github)](https://github.com/baunauhau/nzb-monkey-go/releases/latest)

<img src="https://raw.githubusercontent.com/Tensai75/nzb-monkey-go/refs/heads/main/resources/nzb-monkey-go.svg" alt="Logo" width="128"/>

# NZB Monkey Go

A completely rewritten version in Golang of the [NZB Monkey](https://github.com/nzblnk/nzb-monkey), the reference implementation written in Python of how to handle a [NZBLNK](https://nzblnk.github.io/)-URI.
NZB Monkey Go also includes the functionality of the [NZBSearcher](https://github.com/Tensai75/nzbsearcher) so besides in the nzb search engines it can also search directly on the news server and create the NZB file from the article headers.

> **This is a fork**, not an official nzb-monkey-go release. It builds on
> [luni's nzb-monkey-go](https://github.com/luni/nzb-monkey-go), itself a fork of
> [Tensai75's original](https://github.com/Tensai75/nzb-monkey-go), and takes over what is new in both.
> Its own focus is a fast direct search on the news server.
> Downloads: [releases of this fork](https://github.com/baunauhau/nzb-monkey-go/releases/latest).
> Problems with it: please open an [issue here](https://github.com/baunauhau/nzb-monkey-go/issues), not there.

## What is different here

The direct search finds a post on your news server without any indexer. The classic way is to read
every article header in a time window, often tens of millions. This fork reads as few as it can:

- **Only subjects, compressed**, starting at the time in the link and going outwards. It stops as soon as the post is complete.
- **Small samples first.** 100 articles here and there, spread over the whole window: one hit shows where the post is, and only that part is read.
- **Several groups at the same time**, so a large group without the post, or one that hardly answers, does not hold up the others.
- **No waiting for a slow answer.** It is asked for again on another connection, and the first answer counts.
- **Good enough is enough.** A post missing less than 0.5 % of its segments, with enough par2 data to repair it, is sent at once. You have 10 seconds to let the search go on.
- **SABnzbd is paused** while the search runs, if it is downloading, so that both do not fight for the connections.

### How fast is it?

Seconds until the NZB is complete, and data read, for posts that are hard to find. January 2027, 100 Mbit/s line, empty cache:

| Post | What is known | Fast provider, 40 connections | Slower provider, 50 connections |
|---|---|---:|---:|
| 100 GB, 252,000 segments | exact time, 2 groups | 9.0 s / 38 MB | 28.7 s / 43 MB |
| 10 GB from 2020 | day, 1 group | – | 8.6 s / 29 MB |
| 19,000 segments from 2017 | day, 1 group | – | 11.8 s / 18 MB |
| 11,000 segments from 2022, uploaded in under two minutes | day, 1 group | – | 4.1 s / 6 MB |
| 12,000 segments, one group hardly answers | day, 4 groups | 5.3 s / 3 MB | 26.6 s / 6 MB |
| 0.9 GB in a group with 12 million articles an hour | exact time, 1 group | 11.0 s / 87 MB | 15.8 s / 83 MB |
| 140 MB, uploaded the day before | day, 3 groups | 6.1 s / 6 MB | 8.0 s / 6 MB |

"–" = not measured there. In the same round 43 of 46 test links were found on the fast provider, in 6.3 seconds
on average, and 18 of 19 on the slower one, in 13.1 seconds. These are single runs: the same link can take
a few seconds more or less. A small post in a very busy group can take much longer, or stay
unfound, if only its day is known.

Much of the fast scan is in [luni's version](https://github.com/luni/nzb-monkey-go) too.

## Features

- Handles `nzblnk://` URIs - register it as protocol handler and click NZBLNKs in your browser
- Searches NZBIndex, NZBKing (free account required), Binsearch, Easynews and any Newznab-compatible indexer
- Searches article headers directly on your usenet server (directsearch), no indexer needed
- Verifies NZB completeness (missing files/segments) and picks the best result
- Sends the NZB to SABnzbd, NZBGet or Synology DownloadStation - or just saves it to disk
- Optional web service mode (`--serve`) with browser UI and JSON API
- Optional Violentmonkey userscript for sending NZBLNKs to the web service via right-click

## Quick start

1. Download a binary for your platform from the [release page](https://github.com/baunauhau/nzb-monkey-go/releases/latest).
2. Run it once - it creates a default configuration file and opens it for editing.
3. Edit the configuration (at minimum choose a target and enable search engines). For NZBKing, create a free account and set the credentials in `[NZBKING]`.
4. Run `nzb-monkey-go --register` to register the `nzblnk://` protocol handler.
5. Click a NZBLNK - or pass one on the command line:

```bash
nzb-monkey-go "nzblnk://?h=Some.Release&p=secret&g=alt.binaries.example&d=01.02.2026"
```

## Documentation

- [Installation](docs/installation.md) - download, setup and protocol registration per OS
- [Configuration](docs/configuration.md) - complete reference of the configuration file
- [Usage](docs/usage.md) - CLI arguments and the NZBLNK URI format
- [Direct search](docs/directsearch.md) - searching article headers on the news server, incl. the overview cache
- [Web service mode](docs/web-service.md) - the `--serve` mode, JSON API and systemd deployment
- [Development](docs/development.md) - building, testing and CI

![Monkey-Gif](https://github.com/Tensai75/nzb-monkey-go/raw/main/resources/nzbmonkey-go.gif)

## Windows and Linux binaries

The binaries are available on the [release page](https://github.com/baunauhau/nzb-monkey-go/releases/latest).

For Arch Linux / Manjaro users an AUR package of the original (not of this fork) is kindly provided by [nzb-tuxxx](https://github.com/nzb-tuxxx): https://aur.archlinux.org/packages/nzb-monkey-go-bin

### macOS Support

For links from the browser take the file ending in `.app.zip` on the [release page](https://github.com/baunauhau/nzb-monkey-go/releases/latest): `arm64` for Apple silicon, `amd64` for Intel. The setup steps are in the release notes.
Feedback and error reports are welcome!

The app bundle receives `nzblnk://` links from macOS and forwards them to the bundled
command-line tool. Configuration migration, local-network permission and logging notes are
covered in [Installation](docs/installation.md#macos-notes).

## Contribution

Please refer to [CONTRIBUTION.md](CONTRIBUTION.md).
