# CLAUDE.md — http2registry

This file provides context for AI-assisted development on the `http2registry` project.

---

## Project overview

`http2registry` is a single-binary HTTP gateway that exposes RIR (Regional Internet Registry)
and NIR (National Internet Registry) allocation data as a JSON REST API.
It is written entirely in Go and embeds all static assets (web UI, favicon, OpenAPI spec) at compile
time using `//go:embed` directives, so the resulting binary has zero runtime file dependencies.

The server accepts `POST /api/v1/registry` requests containing either an IP address or an AS number
and auto-detects which of its two internal databases to query:

- **IP address** → queries the **prefix2reg** MMDB (maps IP prefixes to RIR registry data)
- **AS number** (`AS<n>`, case-insensitive) → queries the **asn2reg** MMDB (maps AS numbers to RIR registration records)

Both databases are **built automatically** from gzipped CSVs fetched from the **letstool CDN**
and refreshed once per day at **12:30 UTC**. An optional `LICENSE_KEY` enables licensed
(higher-quota) CDN access; the server works anonymously without one.

---

## Repository layout

```
.
├── api/
│   └── swagger.yaml              # OpenAPI 3.1 source (human-editable)
├── build/
│   └── Dockerfile                # Two-stage Docker build (builder + scratch runtime)
├── cmd/
│   └── http2registry/
│       ├── main.go               # Entire application — single file
│       └── static/
│           ├── favicon.png       # Embedded at build time
│           ├── index.html        # Embedded web UI (dark/light, 15 languages, RTL support)
│           └── openapi.json      # Embedded OpenAPI spec (generated from swagger.yaml)
├── scripts/
│   ├── 000_init.sh               # go mod tidy + go mod vendor
│   ├── 999_test.sh               # Integration smoke tests (curl)
│   ├── linux_build.sh            # Native static binary build
│   ├── linux_run.sh              # Run binary on Linux
│   ├── docker_build.sh           # Build Docker image
│   └── docker_run.sh             # Run Docker container
├── vendor/                       # Vendored dependencies (committed; no network needed to build)
├── go.mod
├── go.sum
├── LICENSE
├── README.md
└── CLAUDE.md                     # This file
```

---

## Key design decisions

- **Single `main.go`**: the entire server logic lives in `cmd/http2registry/main.go`. There are no internal packages.
- **Embedded assets**: `favicon.png`, `index.html`, and `openapi.json` are embedded with `//go:embed`. Any change to these files is picked up at the next `go build`.
- **Static binary**: the build uses `CGO_ENABLED=0` and `-ldflags "-extldflags -static"`. Do not introduce `cgo` dependencies.
- **No framework**: the HTTP layer uses only the standard library (`net/http`). Do not add a router or web framework.
- **Two MMDB databases**: managed via two `sync/atomic.Value` stores (`prefix2regDB`, `asn2regDB`). Hot-swap on refresh via `swapDB()`.
- **Custom mmdb**: built with `github.com/maxmind/mmdbwriter` and read with `github.com/oschwald/maxminddb-golang`. **Important**: in `mmdbwriter v1.0.0` the insertion method is `writer.Insert(network, record)` — not `InsertNetwork`.
- **Two update modes** controlled by `DB_URL`:
  - **CDN CSV mode** (default): fetches gzipped CSVs from `https://cdn.letstool.net/{prefix2reg|asn2reg}/csv`, decompresses on the fly, parses with `encoding/csv`, and compiles fresh MMDB files.
  - **Peer mode** (`DB_URL` set): downloads both MMDBs from `/db/prefix2reg` and `/db/as2reg` of another `http2registry` instance.
- **CDN slot at 12:30 UTC**: updates fire once per day at 12:30 UTC. `lastCDNSlot` and `nextCDNSlot` use `time.Date(..., 12, 30, 0, 0, time.UTC)`.
- **CDN protocol**: `fetchCSVFromCDN` sends `If-Modified-Since` on every request. The switch on the CDN status code handles five cases: 304 Not Modified, 429 Too Many Requests, 410 Gone, 401 Unauthorized, and 200 OK.

---

## CDN CSV formats

### prefix2reg CSV
URL: `https://cdn.letstool.net/prefix2reg/csv`

```
prefix,mask,size,registry,reg_country,ip_version,status,since
1.0.0.0,24,256,apnic,AU,4,assigned,1313020800
```

| Column       | Type   | Description                                      |
|--------------|--------|--------------------------------------------------|
| prefix       | string | Network address (e.g. `1.0.0.0`)               |
| mask         | int    | Prefix length (e.g. `24`)                        |
| size         | int    | Address count (ignored; computed from prefix)    |
| registry     | string | RIR name: `arin`, `apnic`, `ripe`, `lacnic`, `afrinic` |
| reg_country  | string | ISO 3166-1 alpha-2 country code                  |
| ip_version   | int    | IP protocol version: `4` or `6`                  |
| status       | string | `assigned` or `allocated`                        |
| since        | int    | Unix timestamp of allocation (0 = unknown)       |

The CIDR is constructed as `prefix + "/" + mask` during parsing.

### asn2reg CSV
URL: `https://cdn.letstool.net/asn2reg/csv`

```
asn,registry,reg_country,status,since,abuse_email,organization,last_update
1,arin,US,assigned,1000944000,abuse@level3.com,"Level 3 Parent, LLC",1718740034
```

| Column       | Type   | Description                                      |
|--------------|--------|--------------------------------------------------|
| asn          | int    | AS number                                        |
| registry     | string | RIR name                                         |
| reg_country  | string | ISO 3166-1 alpha-2 country code                  |
| status       | string | `assigned` or `allocated`                        |
| since        | int    | Unix timestamp of ASN assignment (0 = unknown)   |
| abuse_email  | string | Abuse contact email (may be empty)               |
| organization | string | Organization name (may contain commas in quotes) |
| last_update  | int    | Unix timestamp of last RIR record update         |

**Note**: `organization` may contain commas in quoted CSV fields (e.g. `"Level 3 Parent, LLC"`). The parser uses `csv.NewReader` with `LazyQuotes: true` and `FieldsPerRecord: -1` to handle this safely.

---

## MMDB designs

### prefix2reg MMDB

- **DatabaseType**: `http2registry-PREFIX2REG`
- **IPVersion**: 6, `IncludeReservedNetworks: true`
- **Insertion order**: prefix length ascending (parents/shorter prefixes before children). **CRITICAL** for correct MMDB trie layering.
- **IPv4 prefixes**: inserted using 4-byte `.To4()` form so mmdbwriter maps them into the standard `::ffff:0:0/96` subtree.
- **Lookup**: `net.ParseIP(ipStr).To16()` gives the 16-byte key for both IPv4 and IPv6 queries.

#### Record schema (`PrefixRegRecord`)

| mmdb key    | Go type | Description                              |
|-------------|---------|------------------------------------------|
| `prefix`    | string  | Canonical CIDR (e.g. `1.0.0.0/24`)      |
| `registry`  | string  | RIR name                                 |
| `reg_country`| string | ISO country code                         |
| `status`    | string  | Allocation status                        |
| `since`     | uint32  | Unix timestamp of allocation             |
| `ip_version`| uint32  | 4 or 6                                   |

### asn2reg MMDB — synthetic ULA IPv6 keyspace

ASNs are stored using a synthetic ULA IPv6 keyspace. The 12-byte prefix is:
```
fda5:db00:0000:0000:0000:0000  (bytes 0-11, fixed)
```

Key layout (16 bytes):
```
[0-11]  = fd:a5:db:00:00:00:00:00:00:00:00:00  (fixed prefix, 96 bits)
[12-15] = ASN as big-endian uint32
mask    = /128  (one exact address per ASN)
```

`fda5:db00::/32` is within the ULA range (`fc00::/7`) and never routes publicly.

**Example**: AS 13335 (0x00003417) → `fda5:db00::3417` /128

#### Record schema (`ASNRegRecord`)

| mmdb key      | Go type | Description                          |
|---------------|---------|--------------------------------------|
| `asn`         | uint32  | AS number                            |
| `registry`    | string  | RIR name                             |
| `reg_country` | string  | ISO country code                     |
| `status`      | string  | Allocation status                    |
| `since`       | uint32  | Unix timestamp of ASN assignment     |
| `abuse_email` | string  | Abuse contact email                  |
| `organization`| string  | Organization name                    |
| `last_update` | uint32  | Unix timestamp of last record update |

---

## API contract

### Endpoint

```
POST /api/v1/registry
Content-Type: application/json
```

**Request body**:
```json
{ "query": "<IP address or AS number>" }
```

**Query type auto-detection**:
- `net.ParseIP(query) != nil` → IP query → prefix2reg DB
- `(?i)^AS[0-9]+$` → AS number query → asn2reg DB
- Otherwise → `status: "ERROR"`, `query_type: "unknown"`

### Response status values

| Value      | Meaning                                                                  |
|------------|--------------------------------------------------------------------------|
| `SUCCESS`  | Record found; `answer` is fully populated                                |
| `NOTFOUND` | Valid query, no matching record; `answer` may contain partial data        |
| `ERROR`    | Malformed query, unknown type, or database not yet initialised           |

### Other endpoints

| Method | Path              | Description                                                    |
|--------|-------------------|----------------------------------------------------------------|
| `GET`  | `/`               | Embedded interactive web UI                                    |
| `GET`  | `/openapi.json`   | OpenAPI 3.1 specification                                      |
| `GET`  | `/favicon.png`    | Application icon                                               |
| `GET`  | `/db/prefix2reg`  | Serves `prefix2reg.mmdb` for peer download                    |
| `GET`  | `/db/as2reg`      | Serves `asn2reg.mmdb` for peer download                       |

---

## Environment variables & CLI flags

| Environment variable | CLI flag        | Default          | Description                                                      |
|----------------------|-----------------|------------------|------------------------------------------------------------------|
| `LISTEN_ADDR`        | `-listen-addr`  | `127.0.0.1:8080` | Listen address and port.                                         |
| `DB_DIR`             | `-db-dir`       | `/data`          | Directory for the `.mmdb` files and marker files.                |
| `DB_URL`             | `-db-url`       | *(none)*         | Base URL of a peer http2registry instance. When set, enables peer mode. |
| `LICENSE_KEY`        | `-license-key`  | *(none)*         | CDN license token. Sent as `Authorization: Basic <token>`.       |

**Proxy variables** (curl-compatible convention):

| Variable                     | Description                          |
|------------------------------|--------------------------------------|
| `HTTPS_PROXY` / `https_proxy` | Proxy URL for HTTPS traffic.        |
| `HTTP_PROXY` / `http_proxy`   | Proxy URL for plain HTTP traffic.   |
| `NO_PROXY` / `no_proxy`       | Comma-separated bypass list.        |

---

## Scheduler

Updates fire once per day at **12:30 UTC**. `lastCDNSlot` and `nextCDNSlot` use `time.Date(..., 12, 30, 0, 0, time.UTC)`.

`loadOrBuild()` is called at startup for each DB:
- If the `.mmdb` file exists AND was last updated after the last 12:30 UTC slot → load from disk (no CDN call).
- Otherwise → call `updatePrefix2reg()` or `updateAsn2reg()` immediately.

After startup, `schedulePeriodicUpdate()` fires at the next 12:30 UTC, then every 24 hours.

Marker files in `DB_DIR`:
- `.last_update_prefix2reg` — Unix timestamp of the last successful prefix2reg build/download.
- `.last_modified_prefix2reg` — `Last-Modified` HTTP header from the last CDN 200 response for prefix2reg.
- `.last_update_asn2reg` — Same for asn2reg.
- `.last_modified_asn2reg` — Same for asn2reg.

---

## Peer mode

When `DB_URL` is set, both DBs are downloaded from the peer instead of built from CDN:
- `/db/prefix2reg` → downloads `prefix2reg.mmdb`
- `/db/as2reg` → downloads `asn2reg.mmdb`

---

## Web UI

The UI is a self-contained single-file HTML/JS/CSS application embedded in the binary.

- **Themes**: dark and light, switchable via toggle. Persisted in `localStorage`.
- **Languages**: 15 locales — Arabic, Bengali, German, English, Spanish, French, Hindi, Indonesian, Japanese, Korean, Portuguese (BR), Russian, Urdu, Vietnamese, Chinese (Simplified).
- **RTL support**: Arabic and Urdu switch layout to right-to-left.
- **For IP lookups**: displays prefix, registry badge (color-coded per RIR), country, status, allocation date, IP version.
- **For ASN lookups**: displays AS number, organization, registry badge, country, status, allocation date, abuse email (clickable `mailto:`), last update date.
- **Dates**: Unix timestamps formatted as `YYYY-MM-DD` via `formatDate(ts)`.

---

## Constraints & conventions

- Go version: **1.24+**
- No `cgo`. Keep `CGO_ENABLED=0`.
- No additional HTTP frameworks or routers.
- All logic stays in `cmd/http2registry/main.go`.
- Error responses always return a `LookupResponse` JSON body — never plain-text.
- The server never logs request bodies; avoid logging queried IPs or AS numbers.
- All code, identifiers, comments, and documentation must be in **English**.
- Every configuration environment variable must have a corresponding CLI flag.

---

## Build & run commands

```bash
# Initialise / regenerate vendor directory (requires network access to proxy.golang.org)
bash scripts/000_init.sh

# Build native static binary -> ./out/http2registry
bash scripts/linux_build.sh

# Run
bash scripts/linux_run.sh

# Build Docker image -> letstool/http2registry:latest
bash scripts/docker_build.sh

# Run Docker container
bash scripts/docker_run.sh

# Smoke tests (server must be running on 127.0.0.1:8080)
bash scripts/999_test.sh
```

---

## AI-assisted development

This project was developed with the assistance of **Claude Sonnet 4.6** by Anthropic.
