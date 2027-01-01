[![Latest Release](https://img.shields.io/github/v/release/baunauhau/nzb-monkey-go?logo=github)](https://github.com/baunauhau/nzb-monkey-go/releases/latest)

<img src="https://raw.githubusercontent.com/Tensai75/nzb-monkey-go/refs/heads/main/resources/nzb-monkey-go.svg" alt="Logo" width="128"/>

# NZB Monkey Go

A completely rewritten version in Golang of the [NZB Monkey](https://github.com/nzblnk/nzb-monkey), the reference implementation written in Python of how to handle a [NZBLNK](https://nzblnk.github.io/)-URI.
NZB Monkey Go also includes the functionality of the [NZBSearcher](https://github.com/Tensai75/nzbsearcher) so besides in the nzb search engines it can also search directly on the news server and create the NZB file from the article headers.

> **This is a fork**, not an official nzb-monkey-go release. It builds on
> [luni's nzb-monkey-go](https://github.com/luni/nzb-monkey-go), itself a fork of
> [Tensai75's original](https://github.com/Tensai75/nzb-monkey-go), and adds a faster
> direct search on the news server.
> Downloads: [releases of this fork](https://github.com/baunauhau/nzb-monkey-go/releases/latest).
> Problems with it: please open an [issue here](https://github.com/baunauhau/nzb-monkey-go/issues), not there.

## Features

- Handles `nzblnk://` URIs - register it as protocol handler and click NZBLNKs in your browser
- Searches NZBIndex, NZBKing (free account required), Binsearch, Easynews and any Newznab-compatible indexer
- Searches article headers directly on your usenet server (directsearch), including an optional subject-first fast scan - no indexer needed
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
