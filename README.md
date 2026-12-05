# llamastats

A lightweight server monitoring dashboard for fleets of Linux servers. It
reads node-exporter metrics from Prometheus and shows them at a glance. Go,
standard library only, single static binary with the web UI embedded.

## Features

- **Overview table**: every node in a sortable, filterable table showing CPU%,
  IOwait%, Steal%, their 7-day averages, RAM, Swap, Disk, Network IO, Disk IO,
  uptime and more
- **Choose and size columns**: hide or show columns, drag header edges (or
  use the arrow keys on them) to resize, Fit columns to their contents, Fit
  to page to fill the window, or Reset widths. Saved per browser, along
  with the sort order and the filter text
- **7-day IOwait and Steal**: each host's average over the time it was up in
  the last week, so new hosts and downtime don't drag it down. Cached for 5
  minutes, since it scans a week of samples
- **Per-node detail pages**: time-series charts (CPU/RAM/Swap/Disk usage,
  Network, Disk IO) over 6 hours to 1 year, with paging back through time
- **Per-disk breakdown**: device, mountpoint, usage bar and capacity per filesystem
- **Offline detection**: red-highlighted rows with "offline since" timestamps
  and live downtime counters
- **Hosts can't impersonate each other**: detail pages are addressed by a
  hash of the Prometheus `instance` label (`/monitor/3f9a2c1b07de`), which
  your scrape config sets, not by the nodename each host reports about
  itself. The hash keeps the scrape domain out of URLs and depends only on
  that label, so a link keeps meaning the same target (and 404s once it is
  gone). The one exception is a 48-bit hash collision: while two targets
  share an id it 404s, and if one later goes, it opens the other. Full
  instance labels from older links are also accepted, unless the label is
  itself 12 lowercase hex digits (it reads as an id). The overview shows
  the nodename, without `HOST_SUFFIX` if set; if two instances report the
  same one, both are listed with their id and a ⚠ marker. During a relabel
  (e.g. IP → FQDN) a host can briefly appear twice this way, until
  Prometheus marks the old series stale
- **Live updates**: overview refreshes every 20s, detail pages every 30s
- **Dark/light mode** following `prefers-color-scheme`
- **Color-coded thresholds** for CPU, RAM, Swap, Disk, IOwait and Steal

## Architecture

```
Browser  -->  llamastats  -->  Prometheus  -->  node-exporter (per host)
```

- **Backend**: queries Prometheus in parallel and shapes the results into a
  small JSON API (`/api/overview`, `/api/detail/<node>/<period>/<back>`).
  The overview is cached for 15 seconds and shared by all viewers.
- **Frontend**: two vanilla HTML/CSS/JS pages, no build step, embedded in the
  binary. Charts use [ApexCharts](https://apexcharts.com/) 3.49.0 (MIT), vendored.

## Requirements

- Prometheus scraping `node-exporter` targets under job name `node`
- Optional: node-exporter `--collector.cpu.info` for the CPU model column
- Optional: a `provider` label on the scrape targets for the provider column

## Flags

| Flag          | Env              | Default                 | Meaning                 |
|---------------|------------------|-------------------------|-------------------------|
| `-prometheus` | `PROMETHEUS_URL` | `http://localhost:9090` | Prometheus base URL     |
| `-addr`       | `LISTEN_ADDR`    | `:8080`                 | HTTP listen address     |
| `-allowed-hosts` | `ALLOWED_HOSTS` | empty (any Host)     | Comma-separated host names the server answers |
| `-host-suffix` | `HOST_SUFFIX`   | empty                   | Domain dropped from displayed host names (e.g. `example.net`) |
| `-version`    |                  |                         | Print version and exit  |

Flags win over environment variables.

Set `ALLOWED_HOSTS` to the name(s) people use to reach the dashboard (for
example `stats.example.com,localhost`). Requests for any other `Host` get
`421`, which stops a malicious web page from using DNS rebinding to read
the dashboard through a visitor's browser. Ports are ignored, and IPv6
addresses are written without brackets or with them (`::1` or `[::1]`).
Include `localhost` if something probes the service locally.

## Build

Requires the Go version named in `go.mod` (the `go` command fetches it automatically).

```bash
make build          # ./llamastats, version stamped from git describe
make build-linux    # llamastats-linux-amd64
make vet test       # gofmt + go vet, tests
make cover          # tests with coverage (what SonarQube imports)
```

## Run locally

```bash
./llamastats -prometheus http://prometheus.example:9090
# open http://localhost:8080
```

## Deploy

### Binary + systemd

Grab a binary from the [releases](https://github.com/AlteredParadox/llamastats/releases)
(check it against `SHA256SUMS`) or `make build-linux`, then on the server:

```bash
install -m 0755 llamastats-linux-amd64 /usr/local/bin/llamastats
install -m 0644 deploy/llamastats.service /etc/systemd/system/
systemctl edit llamastats    # set Environment=PROMETHEUS_URL=...
systemctl enable --now llamastats
```

Run it behind a reverse proxy (Caddy, nginx) for TLS. llamastats has no login
of its own, so restrict access at the proxy or network if the dashboard
shouldn't be public, and set `ALLOWED_HOSTS` (see [Flags](#flags)). The proxy
must pass the visitor's `Host` through: nginx sends the upstream's name by
default, so add `proxy_set_header Host $host;` (Caddy passes it already).

The Prometheus client follows redirects only within the configured
Prometheus origin. Logs show only the origin of `PROMETHEUS_URL`, never
credentials, paths or query strings from it or from a redirect.

### Docker

Images for linux/amd64 and linux/arm64 are published to GHCR on every release:

```bash
docker run -d --name llamastats -p 8080:8080 \
  -e PROMETHEUS_URL=http://prometheus:9090 \
  ghcr.io/alteredparadox/llamastats:latest
```

## CI / Releases

- `ci.yml`: gofmt, vet, license headers, build, tests, race tests on every
  push to `main` and every PR, plus govulncheck and a Docker build + smoke test
- `sonarqube.yml`: SonarQube Cloud analysis with Go coverage (needs the
  `SONAR_TOKEN` secret, and Automatic Analysis turned off in SonarQube Cloud)
- `release.yml`: on a `vX.Y.Z` tag, builds linux amd64/arm64 and windows amd64
  binaries plus `SHA256SUMS`, publishes the GHCR image, and creates the
  GitHub Release

## License

llamastats is free software under the [GNU AGPL-3.0-or-later](LICENSE). The
running server offers its own source at `/source`, its license at `/license`
and the third-party notices at `/third-party-licenses`.

### Attribution

- The UI design and stylesheet are adapted from
  [ltstats](https://github.com/lukastautz/ltstats) by Lukas Tautz, licensed
  under the GNU GPL v3 and combined here under section 13 of that license.
  See [`third_party/ltstats`](third_party/ltstats).
- Charts are drawn with [ApexCharts](https://github.com/apexcharts/apexcharts.js)
  3.49.0, MIT licensed. See [`third_party/apexcharts`](third_party/apexcharts).

The full texts are reproduced in [THIRD_PARTY_LICENSES.md](THIRD_PARTY_LICENSES.md),
which `make notices` regenerates.
