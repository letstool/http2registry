# http2registry

[![License](https://img.shields.io/badge/License-Apache%202.0-blue.svg)](https://opensource.org/licenses/Apache-2.0)
[![Docker Pulls](https://img.shields.io/docker/pulls/letstool/http2registry)](https://hub.docker.com/r/letstool/http2registry)

> **Registry-over-HTTP** — Fast & lightweight HTTP gateway that serves RIR/NIR Internet registry allocation data as a JSON REST API.

Given an IP address or an AS number, **http2registry** returns the matching Internet registry record — the originating RIR (ARIN, APNIC, RIPE NCC, LACNIC, AFRINIC), the country, the allocation status and date, and, for AS numbers, the organization and abuse contact — served from two in-memory MMDB databases that are refreshed automatically from a CDN.

---

## Screenshot

![http2registry Web UI](docs/screenshot.png)

> The embedded web UI (served at `/`) provides an interactive form to look up IP addresses and AS numbers against the Internet registry databases. It supports **dark and light themes** and is fully translated into **15 languages**.

---

## Releases

Provided binaries are fully functional natively on Linux (amd64 or arm64), Windows (amd64), macOS (amd64 or arm64), and also via Docker (amd64 or arm64), with no additional dependencies required. For download and installation, please refer to the [Releases](https://github.com/letstool/http2registry/releases) page.

---

## Disclaimer

This project is released **as-is**, for demonstration or reference purposes.
It is **not maintained**: no bug fixes, dependency updates, or new features are planned. Issues and pull requests will not be addressed.

---

## License

This project is licensed under the **Apache License, Version 2.0** — see the [`LICENSE`](LICENSE) file for details.

```
Copyright (c) 2026 letstool.net
```

---

## Why CDN

Rather than having every instance poll the RIR statistics sources directly at its own schedule — placing unnecessary load on those services — `http2registry` fetches its data from a personal CDN (`cdn.letstool.net`) that I maintain and fund myself. The data originates from the public RIR delegated statistics; the CDN acts as a buffer, absorbing traffic so that upstream sources don't have to.

**The data itself is free.** Anyone can run `http2registry` without a `LICENSE_KEY` and get the same registry databases, with no registration required.

---

## Features

- Single static binary — no external runtime dependencies
- Embedded web UI and OpenAPI 3.1 specification (`/openapi.json`)
- **Self-builds two MMDBs** from gzipped CSVs fetched from the **letstool CDN** — no account required:
  - `prefix2reg` — `https://cdn.letstool.net/prefix2reg/csv`
  - `asn2reg` — `https://cdn.letstool.net/asn2reg/csv`
- **CDN-efficient**: uses `If-Modified-Since` / `304 Not Modified` to avoid redundant downloads when data has not changed
- **Auto-detection** — a single endpoint distinguishes IP addresses from AS numbers and routes to the appropriate database
- **Five-RIR coverage** — ARIN, APNIC, RIPE NCC, LACNIC and AFRINIC records in a single lookup
- **IPv4 and IPv6** — both address families are fully supported in queries and results
- **Prefix size** — each IP result includes the number of IP addresses in the matched prefix (decimal for IPv4, power-of-two notation for IPv6)
- **Rich AS records** — AS lookups return registry, country, status, allocation date, organization, abuse contact and last-update timestamp
- Automatic database refresh **once per day at 12:30** (UTC time); scheduler adapts to CDN signals:
  - **304** — current DB kept, timestamp updated, no CDN quota consumed
  - **429** — deferred to the CDN `Retry-After` timestamp
  - **410** — retried after 24 h, 48 h, 72 h, 96 h, then stopped permanently
  - **401** — update process stopped immediately with the server's error message logged
- **`/db/prefix2reg` and `/db/as2reg` endpoints**: serve the current MMDBs for peer sync
- Configurable listen address, database directory, peer URL, and license key
- Web UI available in **dark and light mode**, switchable at runtime
- Web UI fully translated into **15 languages**: Arabic (`ar`), Bengali (`bn`), German (`de`), English (`en`), Spanish (`es`), French (`fr`), Hindi (`hi`), Indonesian (`id`), Japanese (`ja`), Korean (`ko`), Portuguese (`pt-BR`), Russian (`ru`), Urdu (`ur`), Vietnamese (`vi`), Chinese (`zh-CN`)
- Right-to-left (RTL) layout for Arabic and Urdu, with automatic direction detection
- Docker image built on `scratch` — minimal attack surface

---

## How it works

```
Startup / Periodic update (once per day at 12:30 UTC, or adjusted on CDN signal)
       │
       ├── GET https://cdn.letstool.net/prefix2reg/csv
       │     If-Modified-Since: <last seen>
       │     Authorization: Basic <LICENSE_KEY>  (if configured)
       │
       └── GET https://cdn.letstool.net/asn2reg/csv
             If-Modified-Since: <last seen>
             Authorization: Basic <LICENSE_KEY>  (if configured)
       │
       ├─ 304 Not Modified  → keep current DB, update timestamp, resume daily cycle
       ├─ 429 Too Many Requests → log Retry-After, defer next attempt to that timestamp
       ├─ 410 Gone          → product disabled; retry in 24h → 48h → 72h → 96h → STOP
       ├─ 401 Unauthorized  → log server message, stop update process permanently
       └─ 200 OK → gzip-decompress → parse CSV → reset 410 counter
       │
       ▼
Parse CSV rows
  prefix2reg: prefix,mask,size,registry,reg_country,ip_version,status,since
              → build CIDR as prefix+"/"+mask
              → sort prefixes by length ascending (parents first)
  asn2reg:    asn,registry,reg_country,status,since,abuse_email,organization,last_update
              → quoted fields tolerated (LazyQuotes), e.g. "Level 3 Parent, LLC"
       │
       ▼
Build prefix2reg.mmdb and asn2reg.mmdb via mmdbwriter (MaxMind-compatible format)
       │
       ▼
Atomic swap: serve new DBs while in-flight requests finish
       │
       ▼
POST /api/v1/registry
  query is IP address  → prefix2reg lookup → matched prefix + registry record
  query is AS number   → asn2reg lookup   → AS registry record
```

On startup, if a cached MMDB file exists on disk and was last updated after the most recent 12:30 UTC slot, it is **loaded into memory immediately** — before any CDN check — so the server is never left unresponsive while waiting for a network response. If the CDN returns 304, the already-loaded database continues to serve traffic with no interruption.

---

## Prerequisites

- [Go](https://go.dev/dl/) **1.24+**
- Outbound HTTPS access to `cdn.letstool.net` at startup and once per day at 12:30 UTC

---

## Build

### Native binary (Linux)

```bash
bash scripts/linux_build.sh
```

The binary is output to `./out/http2registry`.

The script produces a **fully static binary** (no libc dependency):

```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build \
    -trimpath \
    -ldflags "-s -w -extldflags -static" \
    -o ./out/http2registry ./cmd/http2registry
```

### Windows

```cmd
scripts\windows_build.cmd
```

### Docker image

```bash
bash scripts/docker_build.sh
```

Two-stage Docker build:
1. **Builder** — `golang:1.24-alpine` compiles a static binary
2. **Runtime** — `scratch` image, containing only the binary and the CA certificate bundle

The resulting image is tagged `letstool/http2registry:latest`.

---

## Run

### Native (Linux)

```bash
bash scripts/linux_run.sh
```

### Windows

```cmd
scripts\windows_run.cmd
```

### Docker

```bash
bash scripts/docker_run.sh
```

Equivalent to:

```bash
docker run --rm \
  -p 8080:8080 \
  -v http2registry-data:/data \
  letstool/http2registry:latest
```

On first run, the server fetches both gzipped CSVs from the CDN, builds the MMDBs, and starts serving. This takes a few seconds. Once running, the service is available at [http://localhost:8080](http://localhost:8080).

---

## Configuration

Each setting can be provided as a CLI flag or an environment variable. The CLI flag always takes priority. Resolution order: **CLI flag → environment variable → default**.

The database refresh fires **once per day at 12:30** (UTC time) and is not configurable. The scheduler adapts to CDN signals: a `429` defers the next attempt to the `Retry-After` unix timestamp; a `410` triggers a progressive backoff (24 h → 48 h → 72 h → 96 h) then a permanent stop; a `401` stops the update process immediately.

| Environment variable | CLI flag | Default | Description |
|---|---|---|---|
| `LISTEN_ADDR` | `-listen-addr` | `127.0.0.1:8080` | TCP address to listen on |
| `DB_DIR` | `-db-dir` | `/data` | Directory where `prefix2reg.mmdb` and `asn2reg.mmdb` are stored |
| `DB_URL` | `-db-url` | *(none)* | Base URL of a peer http2registry instance — enables peer mode |

**Proxy environment variables** (no CLI flag — standard curl-compatible convention):

| Variable | Description |
|---|---|
| `HTTPS_PROXY` / `https_proxy` | Proxy URL for HTTPS requests (CDN and peer downloads). E.g. `http://proxy.corp:3128` or `socks5://proxy.corp:1080`. |
| `HTTP_PROXY` / `http_proxy`   | Proxy URL for plain HTTP requests. |
| `NO_PROXY` / `no_proxy`       | Comma-separated list of hosts or CIDRs to bypass the proxy (e.g. `localhost,10.0.0.0/8`). |

The proxy is configured using Go's standard `http.ProxyFromEnvironment` — identical behaviour to curl. The effective proxy URL is logged at startup.

**Examples:**

```bash
# Default mode: fetch from CDN anonymously, refresh daily at 12:30 UTC
./out/http2registry -listen-addr 0.0.0.0:8080

# CDN mode with a license key for higher quota
./out/http2registry -license-key <token>

# CDN mode through a corporate HTTP proxy
HTTPS_PROXY=http://proxy.corp:3128 ./out/http2registry

# CDN mode through a SOCKS5 proxy
HTTPS_PROXY=socks5://proxy.corp:1080 ./out/http2registry

# Peer mode: sync both MMDBs from an upstream instance
./out/http2registry -db-url http://upstream-host:8080

# Using environment variables (peer mode)
DB_URL=http://upstream-host:8080 ./out/http2registry

# Custom database directory
./out/http2registry -db-dir /opt/regdb
```

---

## Database management

On startup, the server checks whether cached MMDB files exist in `DB_DIR`. If a file exists **and** was last updated at or after the most recent 12:30 UTC slot, it is **loaded into memory immediately** and no CDN call is made. Otherwise, a CDN check runs straight away to refresh stale data.

The update strategy depends on whether `DB_URL` is set:

### Mode 1 — CDN CSV build (default, `DB_URL` unset)

The server fetches gzipped CSVs from the letstool CDN for each database independently:

```
GET https://cdn.letstool.net/prefix2reg/csv
GET https://cdn.letstool.net/asn2reg/csv
If-Modified-Since: <previous Last-Modified>
```

The CDN responds with:
- **200 OK** — gzipped CSV; parsed, sorted, and compiled into the corresponding MMDB. The 410 retry counter is reset.
- **304 Not Modified** — data unchanged; the in-memory DB keeps serving, timestamp updated, no CDN quota consumed
- **429 Too Many Requests** — rate-limited; the `Retry-After` header (unix timestamp) is logged; next update deferred to that timestamp
- **410 Gone** — the product is currently disabled on the CDN; the scheduler retries after 24 h, 48 h, 72 h, 96 h. If the 5th consecutive attempt still returns 410, the update process is stopped permanently. A successful 200 at any point resets the retry counter.
- **401 Unauthorized** — the `LICENSE_KEY` does not grant access to this product; the server message is logged and the update process is stopped permanently.

The `Last-Modified` value from each 200 response is stored in `.last_modified_prefix2reg` / `.last_modified_asn2reg` and sent as `If-Modified-Since` on subsequent requests. The build timestamp is stored in `.last_update_prefix2reg` / `.last_update_asn2reg`.

### Mode 2 — Peer sync (`DB_URL` set)

The server downloads both MMDBs directly from the `/db/prefix2reg` and `/db/as2reg` endpoints of another running `http2registry` instance. No CDN access is needed. Useful for:
- Air-gapped or restricted environments
- High-availability clusters where only one node fetches from the CDN
- Reducing CDN quota consumption

```bash
./out/http2registry -db-url http://upstream-host:8080
```

In both modes, databases are refreshed **once per day at 12:30 UTC**. Atomic hot-swap guarantees zero downtime during updates.

---

## API Reference

### `POST /api/v1/registry`

Resolves an IP address to its matched prefix and Internet registry record, or an AS number to its registry record.

The query type is auto-detected:
- A valid **IPv4 or IPv6 address** → `prefix2reg` database lookup
- An **AS number** in the format `AS<number>` (case-insensitive: `AS13335`, `as13335`, `As13335`) → `asn2reg` database lookup

#### IP address lookup

```bash
curl -s -X POST http://localhost:8080/api/v1/registry \
  -H 'Content-Type: application/json' \
  -d '{"query":"1.1.1.1"}'
```

```json
{
  "status": "SUCCESS",
  "query_type": "ip",
  "query": "1.1.1.1",
  "answer": {
    "ip": "1.1.1.1",
    "prefix": "1.1.1.0/24",
    "size": "256",
    "registry": "apnic",
    "reg_country": "AU",
    "status": "assigned",
    "since": 1313020800,
    "ip_version": 4
  }
}
```

#### IPv6 lookup

```bash
curl -s -X POST http://localhost:8080/api/v1/registry \
  -H 'Content-Type: application/json' \
  -d '{"query":"2606:4700::"}'
```

```json
{
  "status": "SUCCESS",
  "query_type": "ip",
  "query": "2606:4700::",
  "answer": {
    "ip": "2606:4700::",
    "prefix": "2606:4700::/32",
    "size": "2^96",
    "registry": "arin",
    "reg_country": "US",
    "status": "assigned",
    "since": 1290470400,
    "ip_version": 6
  }
}
```

#### AS number lookup

```bash
curl -s -X POST http://localhost:8080/api/v1/registry \
  -H 'Content-Type: application/json' \
  -d '{"query":"AS13335"}'
```

```json
{
  "status": "SUCCESS",
  "query_type": "asnum",
  "query": "AS13335",
  "answer": {
    "asnum": 13335,
    "registry": "arin",
    "reg_country": "US",
    "status": "assigned",
    "since": 1055721600,
    "abuse_email": "abuse@cloudflare.com",
    "organization": "Cloudflare, Inc.",
    "last_update": 1718740034
  }
}
```

#### Status values

| `status` | Meaning |
|---|---|
| `SUCCESS` | Query matched a record in the database |
| `NOTFOUND` | Query was valid but no record was found |
| `ERROR` | Malformed query, unknown format, or database not yet initialised |

#### `query_type` values

| `query_type` | Meaning |
|---|---|
| `ip` | Input was detected as an IP address; prefix2reg database was queried |
| `asnum` | Input was detected as an AS number; asn2reg database was queried |
| `unknown` | Input could not be interpreted as an IP address or AS number |

### `GET /db/prefix2reg`

Streams the raw `prefix2reg.mmdb` binary. Used by peer instances (`DB_URL`).

### `GET /db/as2reg`

Streams the raw `asn2reg.mmdb` binary. Used by peer instances (`DB_URL`).

---

## Response Fields

### IP address answer (`query_type: "ip"`)

| Field | Type | Description |
|---|---|---|
| `ip` | string | Input IP address in canonical form |
| `prefix` | string | Matched registry prefix in CIDR notation |
| `size` | string | Number of addresses in the prefix — decimal for IPv4 (e.g. `"256"`), power-of-two for IPv6 (e.g. `"2^96"`) |
| `registry` | string | Originating RIR — `arin`, `apnic`, `ripe`, `lacnic`, or `afrinic` |
| `reg_country` | string | ISO 3166-1 alpha-2 country code recorded by the RIR |
| `status` | string | Allocation status — `assigned` or `allocated` |
| `since` | uint32 | Unix timestamp of the allocation (omitted if unknown) |
| `ip_version` | uint32 | IP protocol version — `4` or `6` |

### AS number answer (`query_type: "asnum"`)

| Field | Type | Description |
|---|---|---|
| `asnum` | uint32 | The AS number |
| `registry` | string | Originating RIR |
| `reg_country` | string | ISO 3166-1 alpha-2 country code |
| `status` | string | Allocation status — `assigned` or `allocated` |
| `since` | uint32 | Unix timestamp of the ASN assignment (omitted if unknown) |
| `abuse_email` | string | Abuse contact email (omitted if none) |
| `organization` | string | Organization name (omitted if none) |
| `last_update` | uint32 | Unix timestamp of the last RIR record update (omitted if unknown) |

**Prefix size reference:**

| Prefix length | IPv4 size | IPv6 notation |
|---|---|---|
| /8 | `16777216` | — |
| /16 | `65536` | — |
| /24 | `256` | — |
| /32 | `1` (host) | — |
| /32 (IPv6) | — | `2^96` |
| /48 | — | `2^80` |
| /64 | — | `2^64` |
| /128 | — | `1` (host) |

---

## Databases

### prefix2reg — IP prefix → registry record

Built from `https://cdn.letstool.net/prefix2reg/csv`.

CSV format: `prefix,mask,size,registry,reg_country,ip_version,status,since`. The CIDR is reconstructed as `prefix + "/" + mask` during parsing; the `size` column is ignored and recomputed from the prefix.

Prefixes are sorted by length **ascending** (less-specific first) before insertion into the MMDB trie. This is critical for correct layering: parent prefixes must be inserted before their more-specific children, so that child records correctly override the parent when a more-specific match exists. IPv4 prefixes are inserted in their 4-byte form so that mmdbwriter maps them into the standard `::ffff:0:0/96` subtree.

MMDB fields per prefix entry:

| MMDB key | Type | Description |
|---|---|---|
| `prefix` | string | Canonical CIDR prefix string |
| `registry` | string | RIR name |
| `reg_country` | string | ISO country code |
| `status` | string | Allocation status |
| `since` | uint32 | Unix timestamp of allocation |
| `ip_version` | uint32 | `4` or `6` |

DatabaseType: `http2registry-PREFIX2REG`.

### asn2reg — AS number → registry record

Built from `https://cdn.letstool.net/asn2reg/csv`.

CSV format: `asn,registry,reg_country,status,since,abuse_email,organization,last_update` — one row per AS. The `organization` field may contain commas inside quotes (e.g. `"Level 3 Parent, LLC"`); the parser uses `csv.NewReader` with `LazyQuotes: true` and `FieldsPerRecord: -1` to handle this safely.

ASNs are stored using a synthetic ULA IPv6 keyspace, so that AS records can live inside an MMDB trie alongside ordinary prefixes:

```
Key layout (16 bytes):
  [0-11]  = fd:a5:db:00:00:00:00:00:00:00:00:00   (fixed ULA prefix, 96 bits)
  [12-15] = ASN as big-endian uint32
  mask    = /128  (one exact address per ASN)
```

`fda5:db00::/32` is within the RFC 4193 ULA range (`fc00::/7`) and never routes publicly. For example, AS 13335 (`0x00003417`) maps to `fda5:db00::3417/128`.

MMDB fields per AS entry:

| MMDB key | Type | Description |
|---|---|---|
| `asn` | uint32 | AS number |
| `registry` | string | RIR name |
| `reg_country` | string | ISO country code |
| `status` | string | Allocation status |
| `since` | uint32 | Unix timestamp of ASN assignment |
| `abuse_email` | string | Abuse contact email |
| `organization` | string | Organization name |
| `last_update` | uint32 | Unix timestamp of last record update |

DatabaseType: `http2registry-ASN2REG`.

---

## RIR coverage

| Registry | Region |
|---|---|
| ARIN | North America, parts of the Caribbean |
| APNIC | Asia Pacific |
| RIPE NCC | Europe, Middle East, Central Asia |
| LACNIC | Latin America and the Caribbean |
| AFRINIC | Africa |

---

## Development

```bash
# Tidy dependencies and refresh the vendor directory
bash scripts/000_init.sh

# Build native binary
bash scripts/linux_build.sh

# Run
bash scripts/linux_run.sh

# Smoke tests (server must be running on 127.0.0.1:8080)
bash scripts/999_test.sh
```

See [`CLAUDE.md`](CLAUDE.md) for full architectural details and AI-assisted development context.

---

## AI-Assisted Development

This project was developed with the assistance of **[Claude Sonnet 4.6](https://www.anthropic.com/claude)** by Anthropic.

---

## Attribution

Internet registry data sourced from the public RIR delegated statistics via the letstool CDN. This project is not affiliated with any RIR or registry data provider.

The five Regional Internet Registries — ARIN, APNIC, RIPE NCC, LACNIC and AFRINIC — publish delegated statistics describing IP address and AS number allocations. These files are the canonical public source of the allocation, country, status and date information exposed by this service.

---

## See also

| Project | GitHub | Docker Hub | Description |
|---|---|---|---|
| `http2dns` | [letstool/http2dns](https://github.com/letstool/http2dns) | [letstool/http2dns](https://hub.docker.com/r/letstool/http2dns) | Fast & lightweight HTTP gateway that serves DNS queries as a JSON REST API |
| `http2whois` | [letstool/http2whois](https://github.com/letstool/http2whois) | [letstool/http2whois](https://hub.docker.com/r/letstool/http2whois) | Fast & lightweight HTTP gateway that serves WHOIS queries as a JSON REST API |
| `http2rdap` | [letstool/http2rdap](https://github.com/letstool/http2rdap) | [letstool/http2rdap](https://hub.docker.com/r/letstool/http2rdap) | Fast & lightweight HTTP gateway that serves RDAP queries as a JSON REST API |
| `http2geoip` | [letstool/http2geoip](https://github.com/letstool/http2geoip) | [letstool/http2geoip](https://hub.docker.com/r/letstool/http2geoip) | Fast & lightweight HTTP gateway that serves IP geolocation database as a JSON REST API |
| `http2cert` | [letstool/http2cert](https://github.com/letstool/http2cert) | [letstool/http2cert](https://hub.docker.com/r/letstool/http2cert) | Fast & lightweight HTTP gateway that serves X.509 certificate inspection as a JSON REST API |
| `http2tor` | [letstool/http2tor](https://github.com/letstool/http2tor) | [letstool/http2tor](https://hub.docker.com/r/letstool/http2tor) | Fast & lightweight HTTP gateway that serves Tor IP database as a JSON REST API |
| `http2sun` | [letstool/http2sun](https://github.com/letstool/http2sun) | [letstool/http2sun](https://hub.docker.com/r/letstool/http2sun) | Fast & lightweight HTTP gateway that serves solar position algorithm as a JSON REST API |
| `http2mac` | [letstool/http2mac](https://github.com/letstool/http2mac) | [letstool/http2mac](https://hub.docker.com/r/letstool/http2mac) | Fast & lightweight HTTP gateway that serves MAC address OUI database as a JSON REST API |
| `http2country` | [letstool/http2country](https://github.com/letstool/http2country) | [letstool/http2country](https://hub.docker.com/r/letstool/http2country) | Fast & lightweight HTTP gateway that serves country database as a JSON REST API |
| `http2prefix` | [letstool/http2prefix](https://github.com/letstool/http2prefix) | [letstool/http2prefix](https://hub.docker.com/r/letstool/http2prefix) | Fast & lightweight HTTP gateway that serves Internet BGP routing database as a JSON REST API |
| `http2registry` | [letstool/http2registry](https://github.com/letstool/http2registry) | [letstool/http2registry](https://hub.docker.com/r/letstool/http2registry) | Fast & lightweight HTTP gateway that serves RIR/NIR Internet registry database as a JSON REST API |
