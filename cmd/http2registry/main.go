package main

import (
	_ "embed"
	"compress/gzip"
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	_ "github.com/breml/rootcerts" // embed Mozilla CA bundle as fallback for scratch containers

	"github.com/maxmind/mmdbwriter"
	"github.com/maxmind/mmdbwriter/mmdbtype"
	"github.com/oschwald/maxminddb-golang"
)

//go:embed static/index.html
var indexHTML []byte

//go:embed static/favicon.png
var faviconPNG []byte

//go:embed static/openapi.json
var openapiJSON []byte

/* ---------- IPv6 MMDB keyspace for ASN → Registry ---------- */

// asnIPv6Prefix is the fixed 12-byte ULA prefix for the synthetic ASN→IPv6 keyspace.
// The full 16-byte IPv6 MMDB key layout:
//
//	bytes  0–11 : fda5:db00:0000:0000:0000:0000   (this prefix, 96 bits)
//	bytes 12–15 : ASN as big-endian uint32
//	mask         : /128 (one unique address per ASN, no subnet)
//
// Example: AS 13335 (0x00003417) → fda5:db00::3417 /128
//
// fda5:db00::/32 is within the ULA range (fc00::/7) and never routes publicly.
var asnIPv6Prefix = [12]byte{0xfd, 0xa5, 0xdb, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00, 0x00}

// asnToIPv6Net converts an ASN to a synthetic /128 IPv6 network used as the
// asn2reg MMDB lookup key. The IPv6 address is internal and never stored in
// the record data — consumers retrieve the ASN from the "asn" field.
func asnToIPv6Net(asn uint32) *net.IPNet {
	ip := make(net.IP, 16)
	copy(ip[0:12], asnIPv6Prefix[:])
	ip[12] = byte(asn >> 24)
	ip[13] = byte(asn >> 16)
	ip[14] = byte(asn >> 8)
	ip[15] = byte(asn)
	return &net.IPNet{IP: ip, Mask: net.CIDRMask(128, 128)}
}

// asnToIPv6 returns the raw IPv6 lookup key (without mask) for an ASN.
func asnToIPv6(asn uint32) net.IP {
	return asnToIPv6Net(asn).IP
}

/* ---------- MMDB record types ---------- */

// PrefixRegRecord is the data stored per IP prefix in the prefix2reg MMDB.
type PrefixRegRecord struct {
	Prefix     string `maxminddb:"prefix"`
	Registry   string `maxminddb:"registry"`
	RegCountry string `maxminddb:"reg_country"`
	Status     string `maxminddb:"status"`
	Since      uint32 `maxminddb:"since"`
	IPVersion  uint32 `maxminddb:"ip_version"`
}

// ASNRegRecord is the data stored per AS number in the asn2reg MMDB.
type ASNRegRecord struct {
	ASN          uint32 `maxminddb:"asn"`
	Registry     string `maxminddb:"registry"`
	RegCountry   string `maxminddb:"reg_country"`
	Status       string `maxminddb:"status"`
	Since        uint32 `maxminddb:"since"`
	AbuseEmail   string `maxminddb:"abuse_email"`
	Organization string `maxminddb:"organization"`
	LastUpdate   uint32 `maxminddb:"last_update"`
}

/* ---------- API types ---------- */

// LookupRequest is the JSON body expected by the /api/v1/registry endpoint.
type LookupRequest struct {
	Query *string `json:"query"` // IP address or ASNUM (e.g. "AS65000")
}

// PrefixRegAnswer is the answer for an IP address lookup (prefix2reg).
type PrefixRegAnswer struct {
	IP         string `json:"ip"`
	Prefix     string `json:"prefix,omitempty"`
	Size       string `json:"size,omitempty"` // address count in the matched prefix
	Registry   string `json:"registry,omitempty"`
	RegCountry string `json:"reg_country,omitempty"`
	Status     string `json:"status,omitempty"`
	Since      uint32 `json:"since,omitempty"`
	IPVersion  uint32 `json:"ip_version,omitempty"`
}

// ASNRegAnswer is the answer for an ASN lookup (asn2reg).
type ASNRegAnswer struct {
	ASNum        uint32 `json:"asnum"`
	Registry     string `json:"registry,omitempty"`
	RegCountry   string `json:"reg_country,omitempty"`
	Status       string `json:"status,omitempty"`
	Since        uint32 `json:"since,omitempty"`
	AbuseEmail   string `json:"abuse_email,omitempty"`
	Organization string `json:"organization,omitempty"`
	LastUpdate   uint32 `json:"last_update,omitempty"`
}

// LookupResponse is the JSON body returned by the /api/v1/registry endpoint.
type LookupResponse struct {
	Status    string      `json:"status"`     // SUCCESS, NOTFOUND, ERROR
	QueryType string      `json:"query_type"` // "ip" or "asnum"
	Query     string      `json:"query"`
	Answer    interface{} `json:"answer,omitempty"`
}

/* ---------- Configuration ---------- */

var (
	dbDir      string
	dbURL      string // base URL of a peer instance; empty = build from CDN CSV
	licenseKey string // LICENSE_KEY token for the CDN; may be empty (anonymous)
	listenAddr string

	prefix2regDB atomic.Value // *maxminddb.Reader
	asn2regDB    atomic.Value // *maxminddb.Reader
)

const (
	// prefix2reg DB
	prefix2regUpdateFile   = ".last_update_prefix2reg"
	prefix2regModifiedFile = ".last_modified_prefix2reg"
	prefix2regDBFileName   = "prefix2reg.mmdb"
	cdnPrefix2regURL       = "https://cdn.letstool.net/prefix2reg/csv"

	// asn2reg DB
	asn2regUpdateFile   = ".last_update_asn2reg"
	asn2regModifiedFile = ".last_modified_asn2reg"
	asn2regDBFileName   = "asn2reg.mmdb"
	cdnAsn2regURL       = "https://cdn.letstool.net/asn2reg/csv"
)

// asnumRe matches AS numbers in any case: AS123, as123, As123
var asnumRe = regexp.MustCompile(`(?i)^as([0-9]+)$`)

/* ---------- Query detection ---------- */

// parseASNum parses "AS12345" (case-insensitive) and returns the numeric ASN.
func parseASNum(s string) (uint32, bool) {
	m := asnumRe.FindStringSubmatch(strings.TrimSpace(s))
	if m == nil {
		return 0, false
	}
	n, err := strconv.ParseUint(m[1], 10, 32)
	if err != nil {
		return 0, false
	}
	return uint32(n), true
}

// detectQueryType returns "ip", "asnum", or "" for unknown.
func detectQueryType(q string) string {
	q = strings.TrimSpace(q)
	if ip := net.ParseIP(q); ip != nil {
		return "ip"
	}
	if _, ok := parseASNum(q); ok {
		return "asnum"
	}
	return ""
}

/* ---------- Helpers ---------- */

func writeTimestamp(file string) {
	p := filepath.Join(dbDir, file)
	if err := os.WriteFile(p, []byte(strconv.FormatInt(time.Now().Unix(), 10)), 0644); err != nil {
		log.Printf("Warning: could not write %s: %v", file, err)
	}
}

func readLastUpdate(file string) time.Time {
	data, err := os.ReadFile(filepath.Join(dbDir, file))
	if err != nil {
		return time.Time{}
	}
	ts, err := strconv.ParseInt(strings.TrimSpace(string(data)), 10, 64)
	if err != nil {
		return time.Time{}
	}
	return time.Unix(ts, 0)
}

// lastCDNSlot returns the most recent 12:30:00 UTC that has already passed.
// The CDN publishes updated data once per day at 12:30 UTC.
func lastCDNSlot(now time.Time) time.Time {
	now = now.UTC()
	slot := time.Date(now.Year(), now.Month(), now.Day(), 12, 30, 0, 0, time.UTC)
	if now.Before(slot) {
		slot = slot.AddDate(0, 0, -1)
	}
	return slot
}

// nextCDNSlot returns the next 12:30:00 UTC strictly after now.
func nextCDNSlot(now time.Time) time.Time {
	now = now.UTC()
	slot := time.Date(now.Year(), now.Month(), now.Day(), 12, 30, 0, 0, time.UTC)
	if !now.Before(slot) {
		slot = slot.AddDate(0, 0, 1)
	}
	return slot
}

// nextCDNSlotDuration returns the duration until the next CDN publication slot (12:30 UTC).
func nextCDNSlotDuration() time.Duration {
	return time.Until(nextCDNSlot(time.Now()))
}

// wasUpdatedSinceLastCDNSlot returns true if the local DB was updated at or after the last CDN slot.
func wasUpdatedSinceLastCDNSlot(file string) bool {
	t := readLastUpdate(file)
	if t.IsZero() {
		return false
	}
	return !t.Before(lastCDNSlot(time.Now()))
}

func readLastModified(file string) string {
	data, err := os.ReadFile(filepath.Join(dbDir, file))
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func writeLastModified(file, value string) {
	if value == "" {
		return
	}
	if err := os.WriteFile(filepath.Join(dbDir, file), []byte(value), 0644); err != nil {
		log.Printf("Warning: could not write %s: %v", file, err)
	}
}

func swapDB(store *atomic.Value, newDB *maxminddb.Reader) {
	old := store.Swap(newDB)
	if old != nil {
		if r, ok := old.(*maxminddb.Reader); ok {
			r.Close()
		}
	}
}

func installFile(src, dst string) error {
	_ = os.Remove(dst)
	if err := os.Rename(src, dst); err != nil {
		return copyFile(src, dst)
	}
	return nil
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.Create(dst)
	if err != nil {
		return err
	}
	defer out.Close()
	if _, err := io.Copy(out, in); err != nil {
		return err
	}
	return out.Close()
}

/* ---------- HTTP client ---------- */

func newHTTPClient(timeout time.Duration) *http.Client {
	return &http.Client{
		Timeout: timeout,
		Transport: &http.Transport{
			Proxy:                 http.ProxyFromEnvironment,
			DialContext:           (&net.Dialer{Timeout: 30 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
			ForceAttemptHTTP2:     true,
			MaxIdleConns:          10,
			IdleConnTimeout:       90 * time.Second,
			TLSHandshakeTimeout:   10 * time.Second,
			ExpectContinueTimeout: 1 * time.Second,
		},
	}
}

func logProxyConfig(targetURL string) {
	u, err := url.Parse(targetURL)
	if err != nil {
		return
	}
	req := &http.Request{URL: u}
	proxyURL, err := http.ProxyFromEnvironment(req)
	if err != nil || proxyURL == nil {
		log.Printf("Proxy: none (direct connection to %s)", u.Host)
		return
	}
	safe := *proxyURL
	if safe.User != nil {
		if _, hasPwd := safe.User.Password(); hasPwd {
			safe.User = url.UserPassword(safe.User.Username(), "***")
		}
	}
	log.Printf("Proxy: %s (for %s)", safe.String(), u.Host)
}

/* ---------- CDN error types ---------- */

var errNotModified = errors.New("CSV not modified (304)")

type errRateLimited struct {
	RetryAfter int64
}

func (e *errRateLimited) Error() string {
	return fmt.Sprintf("CDN rate-limited (429) — retry after unix timestamp %d (%s)",
		e.RetryAfter,
		time.Unix(e.RetryAfter, 0).UTC().Format(time.RFC3339))
}

type errProductGone struct {
	Body string
}

func (e *errProductGone) Error() string {
	return fmt.Sprintf("CDN product gone (410): %s", e.Body)
}

type errUnauthorized struct {
	Message string
}

func (e *errUnauthorized) Error() string {
	return fmt.Sprintf("CDN unauthorized (401): %s", e.Message)
}

func extractJSONMessage(body []byte) string {
	var obj struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &obj); err == nil && obj.Message != "" {
		return obj.Message
	}
	return strings.TrimSpace(string(body))
}

// gzipReadCloser wraps a gzip.Reader and its underlying HTTP response body.
type gzipReadCloser struct {
	gz   *gzip.Reader
	body io.ReadCloser
}

func (g *gzipReadCloser) Read(p []byte) (int, error) { return g.gz.Read(p) }
func (g *gzipReadCloser) Close() error {
	err1 := g.gz.Close()
	err2 := g.body.Close()
	if err1 != nil {
		return err1
	}
	return err2
}

/* ---------- CDN fetch helper ---------- */

// fetchCSVFromCDN fetches the gzipped CSV from the given CDN URL.
func fetchCSVFromCDN(ctx context.Context, cdnURL, modifiedFile string) (io.ReadCloser, string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cdnURL, nil)
	if err != nil {
		return nil, "", fmt.Errorf("create CDN request: %w", err)
	}

	req.Header.Set("User-Agent", "http2registry/1.0 (+https://github.com/letstool/http2registry)")

	if licenseKey != "" {
		req.Header.Set("Authorization", "Basic "+licenseKey)
	}

	if lm := readLastModified(modifiedFile); lm != "" {
		req.Header.Set("If-Modified-Since", lm)
		log.Printf("[%s] CDN request with If-Modified-Since: %s", cdnURL, lm)
	}

	client := newHTTPClient(180 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return nil, "", fmt.Errorf("CDN GET %s: %w", cdnURL, err)
	}

	switch resp.StatusCode {
	case http.StatusNotModified:
		resp.Body.Close()
		log.Printf("[%s] CDN: CSV not modified (304) — current DB is up to date", cdnURL)
		return nil, "", errNotModified

	case http.StatusTooManyRequests:
		ra := resp.Header.Get("Retry-After")
		resp.Body.Close()
		ts, _ := strconv.ParseInt(strings.TrimSpace(ra), 10, 64)
		return nil, "", &errRateLimited{RetryAfter: ts}

	case http.StatusGone:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, "", &errProductGone{Body: strings.TrimSpace(string(body))}

	case http.StatusUnauthorized:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 512))
		resp.Body.Close()
		return nil, "", &errUnauthorized{Message: extractJSONMessage(body)}

	case http.StatusOK:

	default:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 256))
		resp.Body.Close()
		return nil, "", fmt.Errorf("CDN returned %s: %s", resp.Status, body)
	}

	lastModified := resp.Header.Get("Last-Modified")

	gz, err := gzip.NewReader(resp.Body)
	if err != nil {
		resp.Body.Close()
		return nil, "", fmt.Errorf("CDN gzip reader: %w", err)
	}

	return &gzipReadCloser{gz: gz, body: resp.Body}, lastModified, nil
}

/* ---------- prefix2reg DB build ---------- */

// prefixRegRow holds a parsed row from the prefix2reg CSV, ready for insertion.
type prefixRegRow struct {
	network    *net.IPNet
	prefix     string // canonical CIDR string
	registry   string
	regCountry string
	status     string
	since      uint32
	ipVersion  uint32
	prefixBits int // used for sorting (shorter = more general = insert first)
	isIPv4     bool
}

// prefixSize returns a human-readable address count for a CIDR prefix.
// IPv4 prefixes: exact decimal number.
// IPv6 prefixes: power-of-two notation ("2^N") since block sizes can exceed uint64.
func prefixSize(cidr string) string {
	_, ipnet, err := net.ParseCIDR(cidr)
	if err != nil {
		return ""
	}
	ones, bits := ipnet.Mask.Size()
	hostBits := bits - ones
	if hostBits == 0 {
		return "1"
	}
	if bits == 32 {
		return strconv.FormatUint(uint64(1)<<uint(hostBits), 10)
	}
	return fmt.Sprintf("2^%d", hostBits)
}

// buildPrefix2regDBFromCSV fetches the prefix2reg CSV from the CDN and compiles
// a fresh prefix2reg.mmdb.
//
// CSV format (header row required):
//
//	prefix,mask,size,registry,reg_country,ip_version,status,since
//
// Example: "1.0.0.0,24,256,apnic,AU,4,assigned,1313020800"
func buildPrefix2regDBFromCSV(ctx context.Context) error {
	log.Printf("Fetching prefix2reg CSV from CDN: %s", cdnPrefix2regURL)

	csvReader, lastModified, err := fetchCSVFromCDN(ctx, cdnPrefix2regURL, prefix2regModifiedFile)
	if err != nil {
		if err == errNotModified {
			writeTimestamp(prefix2regUpdateFile)
			return nil
		}
		return fmt.Errorf("prefix2reg CDN fetch: %w", err)
	}
	defer csvReader.Close()

	writer, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType:            "http2registry-PREFIX2REG",
		Description:             map[string]string{"en": "IP prefix → RIR registry data (built by http2registry)"},
		RecordSize:              28,
		IPVersion:               6,
		IncludeReservedNetworks: true,
	})
	if err != nil {
		return fmt.Errorf("create prefix2reg mmdb writer: %w", err)
	}

	r := csv.NewReader(csvReader)
	r.ReuseRecord = true
	r.FieldsPerRecord = -1 // variable (some rows may have optional trailing fields)

	header, err := r.Read()
	if err != nil {
		return fmt.Errorf("read prefix2reg CSV header: %w", err)
	}
	colIdx := make(map[string]int)
	for i, h := range header {
		colIdx[strings.ToLower(strings.TrimSpace(h))] = i
	}

	colPrefix, hasPrefix := colIdx["prefix"]
	colMask, hasMask := colIdx["mask"]
	colRegistry, hasRegistry := colIdx["registry"]
	colRegCountry, hasRegCountry := colIdx["reg_country"]
	colIPVersion, hasIPVersion := colIdx["ip_version"]
	colStatus, hasStatus := colIdx["status"]
	colSince, hasSince := colIdx["since"]
	if !hasPrefix || !hasMask || !hasRegistry || !hasRegCountry || !hasIPVersion || !hasStatus || !hasSince {
		return fmt.Errorf("prefix2reg CSV missing required columns (found: %v)", header)
	}

	var rows []prefixRegRow
	lineNum := 1

	for {
		record, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("Warning: prefix2reg CSV parse error at line %d: %v — skipping", lineNum+1, err)
			lineNum++
			continue
		}
		lineNum++

		if len(record) <= colPrefix || len(record) <= colMask {
			continue
		}

		prefixStr := strings.TrimSpace(record[colPrefix])
		maskStr := strings.TrimSpace(record[colMask])
		if prefixStr == "" || maskStr == "" {
			continue
		}

		// Build CIDR from prefix + mask
		cidr := prefixStr + "/" + maskStr
		_, network, err := net.ParseCIDR(cidr)
		if err != nil {
			log.Printf("Warning: prefix2reg invalid prefix %q at line %d — skipping", cidr, lineNum)
			continue
		}

		ipVersionStr := strings.TrimSpace(record[colIPVersion])
		ipVersion64, err := strconv.ParseUint(ipVersionStr, 10, 32)
		if err != nil {
			log.Printf("Warning: prefix2reg invalid ip_version %q at line %d — skipping", ipVersionStr, lineNum)
			continue
		}

		var sinceVal uint32
		if len(record) > colSince {
			sinceStr := strings.TrimSpace(record[colSince])
			if sinceStr != "" && sinceStr != "0" {
				v, err := strconv.ParseUint(sinceStr, 10, 32)
				if err == nil {
					sinceVal = uint32(v)
				}
			}
		}

		var registryVal, regCountryVal, statusVal string
		if len(record) > colRegistry {
			registryVal = strings.ToLower(strings.TrimSpace(record[colRegistry]))
		}
		if len(record) > colRegCountry {
			regCountryVal = strings.ToUpper(strings.TrimSpace(record[colRegCountry]))
		}
		if len(record) > colStatus {
			statusVal = strings.ToLower(strings.TrimSpace(record[colStatus]))
		}

		prefixOnes, _ := network.Mask.Size()
		isV4 := network.IP.To4() != nil

		rows = append(rows, prefixRegRow{
			network:    network,
			prefix:     network.String(), // canonical CIDR
			registry:   registryVal,
			regCountry: regCountryVal,
			status:     statusVal,
			since:      sinceVal,
			ipVersion:  uint32(ipVersion64),
			prefixBits: prefixOnes,
			isIPv4:     isV4,
		})
	}

	// Sort by prefix length ascending: parents (shorter) before children (longer).
	// CRITICAL for correct MMDB trie layering.
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].isIPv4 != rows[j].isIPv4 {
			return rows[i].isIPv4 // v4 before v6 (different subtrees)
		}
		return rows[i].prefixBits < rows[j].prefixBits
	})

	inserted := 0
	for _, row := range rows {
		// Use 4-byte form for IPv4 so mmdbwriter maps it into the standard
		// IPv4-in-IPv6 subtree (::ffff:0:0/96).
		ipNet := row.network
		if ip4 := ipNet.IP.To4(); ip4 != nil {
			ipNet = &net.IPNet{IP: ip4, Mask: ipNet.Mask}
		}
		rec := mmdbtype.Map{
			"prefix":      mmdbtype.String(row.prefix),
			"registry":    mmdbtype.String(row.registry),
			"reg_country": mmdbtype.String(row.regCountry),
			"status":      mmdbtype.String(row.status),
			"since":       mmdbtype.Uint32(row.since),
			"ip_version":  mmdbtype.Uint32(row.ipVersion),
		}
		if err := writer.Insert(ipNet, rec); err != nil {
			log.Printf("Warning: prefix2reg failed to insert %s (line ~%d): %v", row.prefix, inserted+2, err)
			continue
		}
		inserted++
	}
	log.Printf("prefix2reg: inserted %d prefix records from CDN CSV", inserted)

	return finalizeMmdb(writer, prefix2regDBFileName, prefix2regUpdateFile, prefix2regModifiedFile, lastModified, &prefix2regDB)
}

/* ---------- asn2reg DB build ---------- */

// buildAsn2regDBFromCSV fetches the asn2reg CSV from the CDN and compiles
// a fresh asn2reg.mmdb using a synthetic ULA IPv6 keyspace.
//
// CSV format (header row required):
//
//	asn,registry,reg_country,status,since,abuse_email,organization,last_update
//
// Example: "1,arin,US,assigned,1000944000,abuse@level3.com,"Level 3 Parent, LLC",1718740034"
func buildAsn2regDBFromCSV(ctx context.Context) error {
	log.Printf("Fetching asn2reg CSV from CDN: %s", cdnAsn2regURL)

	csvReader, lastModified, err := fetchCSVFromCDN(ctx, cdnAsn2regURL, asn2regModifiedFile)
	if err != nil {
		if err == errNotModified {
			writeTimestamp(asn2regUpdateFile)
			return nil
		}
		return fmt.Errorf("asn2reg CDN fetch: %w", err)
	}
	defer csvReader.Close()

	r := csv.NewReader(csvReader)
	r.ReuseRecord = true
	r.FieldsPerRecord = -1 // variable (organization may contain commas in quoted fields)
	r.LazyQuotes = true

	header, err := r.Read()
	if err != nil {
		return fmt.Errorf("read asn2reg CSV header: %w", err)
	}
	colIdx := make(map[string]int)
	for i, h := range header {
		colIdx[strings.ToLower(strings.TrimSpace(h))] = i
	}

	colASN, hasASN := colIdx["asn"]
	colRegistry, hasRegistry := colIdx["registry"]
	colRegCountry, hasRegCountry := colIdx["reg_country"]
	colStatus, hasStatus := colIdx["status"]
	colSince, hasSince := colIdx["since"]
	colAbuseEmail := colIdx["abuse_email"]
	colOrganization, hasOrg := colIdx["organization"]
	colLastUpdate, hasLastUpdate := colIdx["last_update"]
	if !hasASN || !hasRegistry || !hasRegCountry || !hasStatus || !hasSince || !hasOrg || !hasLastUpdate {
		return fmt.Errorf("asn2reg CSV missing required columns (found: %v)", header)
	}

	writer, err := mmdbwriter.New(mmdbwriter.Options{
		DatabaseType:            "http2registry-ASN2REG",
		Description:             map[string]string{"en": "ASN → RIR registry data (built by http2registry)"},
		RecordSize:              28,
		IPVersion:               6,
		IncludeReservedNetworks: true, // fda5:db00::/32 is ULA
	})
	if err != nil {
		return fmt.Errorf("create asn2reg mmdb writer: %w", err)
	}

	inserted := 0
	lineNum := 1

	for {
		record, err := r.Read()
		if err == io.EOF {
			break
		}
		if err != nil {
			log.Printf("Warning: asn2reg CSV parse error at line %d: %v — skipping", lineNum+1, err)
			lineNum++
			continue
		}
		lineNum++

		if len(record) <= colASN {
			continue
		}

		// Parse ASN.
		asnStr := strings.TrimPrefix(strings.ToUpper(strings.TrimSpace(record[colASN])), "AS")
		asnVal, err := strconv.ParseUint(asnStr, 10, 32)
		if err != nil {
			log.Printf("Warning: asn2reg invalid ASN %q at line %d — skipping", record[colASN], lineNum)
			continue
		}
		asn := uint32(asnVal)

		var registryVal, regCountryVal, statusVal, abuseEmailVal, organizationVal string
		var sinceVal, lastUpdateVal uint32

		if len(record) > colRegistry {
			registryVal = strings.ToLower(strings.TrimSpace(record[colRegistry]))
		}
		if len(record) > colRegCountry {
			regCountryVal = strings.ToUpper(strings.TrimSpace(record[colRegCountry]))
		}
		if len(record) > colStatus {
			statusVal = strings.ToLower(strings.TrimSpace(record[colStatus]))
		}
		if len(record) > colSince {
			sinceStr := strings.TrimSpace(record[colSince])
			if sinceStr != "" {
				v, err := strconv.ParseUint(sinceStr, 10, 32)
				if err == nil {
					sinceVal = uint32(v)
				}
			}
		}
		if colAbuseEmail >= 0 && len(record) > colAbuseEmail {
			abuseEmailVal = strings.TrimSpace(record[colAbuseEmail])
		}
		if len(record) > colOrganization {
			organizationVal = strings.TrimSpace(record[colOrganization])
		}
		if len(record) > colLastUpdate {
			luStr := strings.TrimSpace(record[colLastUpdate])
			if luStr != "" {
				v, err := strconv.ParseUint(luStr, 10, 32)
				if err == nil {
					lastUpdateVal = uint32(v)
				}
			}
		}

		network := asnToIPv6Net(asn)
		rec := mmdbtype.Map{
			"asn":          mmdbtype.Uint32(asn),
			"registry":     mmdbtype.String(registryVal),
			"reg_country":  mmdbtype.String(regCountryVal),
			"status":       mmdbtype.String(statusVal),
			"since":        mmdbtype.Uint32(sinceVal),
			"abuse_email":  mmdbtype.String(abuseEmailVal),
			"organization": mmdbtype.String(organizationVal),
			"last_update":  mmdbtype.Uint32(lastUpdateVal),
		}
		if err := writer.Insert(network, rec); err != nil {
			log.Printf("Warning: asn2reg failed to insert AS%d: %v", asn, err)
			continue
		}
		inserted++
	}
	log.Printf("asn2reg: inserted %d ASN records from CDN CSV", inserted)

	return finalizeMmdb(writer, asn2regDBFileName, asn2regUpdateFile, asn2regModifiedFile, lastModified, &asn2regDB)
}

/* ---------- finalizeMmdb (shared) ---------- */

func finalizeMmdb(
	writer *mmdbwriter.Tree,
	dbFileName, updateFile, modifiedFile, lastModified string,
	store *atomic.Value,
) error {
	tmpFile, err := os.CreateTemp(dbDir, "build-*.mmdb")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)

	if _, err := writer.WriteTo(tmpFile); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write mmdb: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	newDB, err := maxminddb.Open(tmpName)
	if err != nil {
		return fmt.Errorf("open new mmdb: %w", err)
	}

	swapDB(store, newDB)

	finalPath := filepath.Join(dbDir, dbFileName)
	if err := installFile(tmpName, finalPath); err != nil {
		return fmt.Errorf("install mmdb: %w", err)
	}

	writeTimestamp(updateFile)
	writeLastModified(modifiedFile, lastModified)
	log.Printf("%s built and loaded successfully", dbFileName)
	return nil
}

/* ---------- Peer download mode ---------- */

// downloadFromPeer fetches one mmdb file from the given peer endpoint path.
func downloadFromPeer(ctx context.Context, peerEndpointPath, dbFileName, updateFile string, store *atomic.Value) error {
	u, err := url.Parse(dbURL)
	if err != nil {
		return fmt.Errorf("invalid DB_URL %q: %w", dbURL, err)
	}
	u.Path = peerEndpointPath
	peerURL := u.String()
	log.Printf("Downloading %s from peer: %s", dbFileName, peerURL)

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, peerURL, nil)
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	client := newHTTPClient(120 * time.Second)
	resp, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("peer GET %s: %w", peerURL, err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("peer returned %s", resp.Status)
	}

	tmpFile, err := os.CreateTemp(dbDir, "peer-*.mmdb")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmpFile.Name()
	defer os.Remove(tmpName)

	if _, err := io.Copy(tmpFile, resp.Body); err != nil {
		tmpFile.Close()
		return fmt.Errorf("write peer mmdb: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}

	newDB, err := maxminddb.Open(tmpName)
	if err != nil {
		return fmt.Errorf("open peer mmdb: %w", err)
	}

	swapDB(store, newDB)

	finalPath := filepath.Join(dbDir, dbFileName)
	if err := installFile(tmpName, finalPath); err != nil {
		log.Printf("Warning: could not persist peer mmdb %s: %v", dbFileName, err)
	}

	writeTimestamp(updateFile)
	log.Printf("Peer mmdb download complete: %s", dbFileName)
	return nil
}

/* ---------- Update dispatch ---------- */

func updatePrefix2reg(ctx context.Context) error {
	if dbURL != "" {
		return downloadFromPeer(ctx, "/db/prefix2reg", prefix2regDBFileName, prefix2regUpdateFile, &prefix2regDB)
	}
	return buildPrefix2regDBFromCSV(ctx)
}

func updateAsn2reg(ctx context.Context) error {
	if dbURL != "" {
		return downloadFromPeer(ctx, "/db/as2reg", asn2regDBFileName, asn2regUpdateFile, &asn2regDB)
	}
	return buildAsn2regDBFromCSV(ctx)
}

// loadOrBuild checks if a DB file is already on disk and fresh; if so, loads it.
// Otherwise calls the builder.
func loadOrBuild(
	ctx context.Context,
	dbFileName, updateFile string,
	store *atomic.Value,
	builder func(context.Context) error,
) error {
	mmdbPath := filepath.Join(dbDir, dbFileName)
	if _, err := os.Stat(mmdbPath); err == nil {
		if db, openErr := maxminddb.Open(mmdbPath); openErr == nil {
			store.Store(db)
			t := readLastUpdate(updateFile)
			log.Printf("Loaded existing %s into memory (last built: %s)", dbFileName, t.Format(time.RFC3339))
		} else {
			log.Printf("Warning: existing %s is unreadable (%v) — will rebuild", dbFileName, openErr)
		}

		if wasUpdatedSinceLastCDNSlot(updateFile) && store.Load() != nil {
			log.Printf("%s is current (updated since last CDN slot at 12:30 UTC) — skipping CDN check", dbFileName)
			return nil
		}
		log.Printf("%s: checking CDN for updates (existing DB remains active in memory)", dbFileName)
	}

	return builder(ctx)
}

/* ---------- Scheduler ---------- */

var goneRetrySchedule = []time.Duration{
	24 * time.Hour,
	48 * time.Hour,
	72 * time.Hour,
	96 * time.Hour,
}

// schedulePeriodicUpdate fires updateFn at the next CDN publication slot (12:30 UTC),
// then every 24 hours aligned to that slot.
func schedulePeriodicUpdate(ctx context.Context, name string, updateFn func(context.Context) error) {
	go func() {
		goneAttempt := 0

		delay := nextCDNSlotDuration()
		log.Printf("[%s] Next scheduled update in %s (at 12:30 UTC)", name, delay.Round(time.Minute))
		timer := time.NewTimer(delay)
		defer timer.Stop()

		for {
			select {
			case <-timer.C:
				err := updateFn(ctx)

				if err == nil {
					if goneAttempt > 0 {
						log.Printf("[%s] Update succeeded after %d gone-retry attempt(s)", name, goneAttempt)
						goneAttempt = 0
					}
					next := nextCDNSlotDuration()
					log.Printf("[%s] Next update in %s (at 12:30 UTC)", name, next.Round(time.Minute))
					timer.Reset(next)
					continue
				}

				var rl *errRateLimited
				if errors.As(err, &rl) && rl.RetryAfter > 0 {
					wait := time.Until(time.Unix(rl.RetryAfter, 0))
					if wait <= 0 {
						wait = 24 * time.Hour
					}
					log.Printf("[%s] Rate-limited by CDN: next attempt in %s", name, wait.Round(time.Second))
					timer.Reset(wait)
					continue
				}

				var gone *errProductGone
				if errors.As(err, &gone) {
					if goneAttempt >= len(goneRetrySchedule) {
						log.Printf("[%s] CDN [410] All retry attempts exhausted — stopping permanently.", name)
						if gone.Body != "" {
							log.Printf("[%s] CDN [410] Server message: %s", name, gone.Body)
						}
						return
					}
					wait := goneRetrySchedule[goneAttempt]
					log.Printf("[%s] CDN [410] Product gone (attempt %d/%d) — retry in %s", name, goneAttempt+1, len(goneRetrySchedule), wait)
					goneAttempt++
					timer.Reset(wait)
					continue
				}

				var unauth *errUnauthorized
				if errors.As(err, &unauth) {
					log.Printf("[%s] CDN [401] Authorization refused — stopping permanently.", name)
					log.Printf("[%s] CDN [401] Server message: %s", name, unauth.Message)
					return
				}

				next := nextCDNSlotDuration()
				log.Printf("[%s] Update failed: %v — retrying in %s (at 12:30 UTC)", name, err, next.Round(time.Minute))
				timer.Reset(next)

			case <-ctx.Done():
				return
			}
		}
	}()
}

/* ---------- Lookup ---------- */

// lookupIP queries the prefix2reg MMDB for an IP address.
func lookupIP(db *maxminddb.Reader, ipStr string) (*PrefixRegAnswer, bool) {
	ip := net.ParseIP(strings.TrimSpace(ipStr))
	if ip == nil {
		return nil, false
	}

	ip16 := ip.To16()
	if ip16 == nil {
		return nil, false
	}

	var rec PrefixRegRecord
	if err := db.Lookup(ip16, &rec); err != nil {
		log.Printf("prefix2reg lookup error for %s: %v", ipStr, err)
		return nil, false
	}

	ans := &PrefixRegAnswer{IP: ip.String()}
	if rec.Prefix == "" {
		return ans, false
	}
	ans.Prefix = rec.Prefix
	ans.Size = prefixSize(rec.Prefix)
	ans.Registry = rec.Registry
	ans.RegCountry = rec.RegCountry
	ans.Status = rec.Status
	ans.Since = rec.Since
	ans.IPVersion = rec.IPVersion
	return ans, true
}

// lookupASN queries the asn2reg MMDB for an AS number.
func lookupASN(db *maxminddb.Reader, query string) (*ASNRegAnswer, bool) {
	asn, ok := parseASNum(query)
	if !ok {
		return nil, false
	}

	lookupKey := asnToIPv6(asn)

	var rec ASNRegRecord
	if err := db.Lookup(lookupKey, &rec); err != nil {
		log.Printf("asn2reg lookup error for AS%d: %v", asn, err)
		return nil, false
	}

	if rec.ASN == 0 {
		return &ASNRegAnswer{ASNum: asn}, false
	}
	return &ASNRegAnswer{
		ASNum:        rec.ASN,
		Registry:     rec.Registry,
		RegCountry:   rec.RegCountry,
		Status:       rec.Status,
		Since:        rec.Since,
		AbuseEmail:   rec.AbuseEmail,
		Organization: rec.Organization,
		LastUpdate:   rec.LastUpdate,
	}, true
}

/* ---------- HTTP Handlers ---------- */

func indexHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Write(indexHTML)
}

func faviconHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "image/png")
	w.Write(faviconPNG)
}

func openapiHandler(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json")
	w.Write(openapiJSON)
}

func respondLookup(w http.ResponseWriter, resp LookupResponse) {
	w.Header().Set("Content-Type", "application/json")
	json.NewEncoder(w).Encode(resp)
}

func lookupHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "Only POST allowed", http.StatusMethodNotAllowed)
			return
		}

		var req LookupRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil || req.Query == nil {
			respondLookup(w, LookupResponse{Status: "ERROR", Query: ""})
			return
		}
		defer r.Body.Close()

		query := strings.TrimSpace(*req.Query)
		if query == "" {
			respondLookup(w, LookupResponse{Status: "ERROR", Query: query})
			return
		}

		qtype := detectQueryType(query)

		switch qtype {
		case "ip":
			dbVal := prefix2regDB.Load()
			if dbVal == nil {
				respondLookup(w, LookupResponse{Status: "ERROR", QueryType: "ip", Query: query})
				return
			}
			db := dbVal.(*maxminddb.Reader)
			ans, found := lookupIP(db, query)
			if !found {
				respondLookup(w, LookupResponse{Status: "NOTFOUND", QueryType: "ip", Query: query, Answer: ans})
				return
			}
			respondLookup(w, LookupResponse{Status: "SUCCESS", QueryType: "ip", Query: query, Answer: ans})

		case "asnum":
			dbVal := asn2regDB.Load()
			if dbVal == nil {
				respondLookup(w, LookupResponse{Status: "ERROR", QueryType: "asnum", Query: query})
				return
			}
			db := dbVal.(*maxminddb.Reader)
			ans, found := lookupASN(db, query)
			if !found {
				respondLookup(w, LookupResponse{Status: "NOTFOUND", QueryType: "asnum", Query: query, Answer: ans})
				return
			}
			respondLookup(w, LookupResponse{Status: "SUCCESS", QueryType: "asnum", Query: query, Answer: ans})

		default:
			respondLookup(w, LookupResponse{Status: "ERROR", QueryType: "unknown", Query: query})
		}
	}
}

// getDBHandler serves the given mmdb file for peer synchronisation.
func getDBHandler(fileName string) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		mmdbPath := filepath.Join(dbDir, fileName)
		if _, err := os.Stat(mmdbPath); err != nil {
			http.Error(w, "File not found", http.StatusNotFound)
			return
		}
		http.ServeFile(w, r, mmdbPath)
	}
}

/* ---------- Main ---------- */

func main() {
	const sentinel = "\x00"
	flagDBURL      := flag.String("db-url",      sentinel, "Base URL of a peer http2registry instance (e.g. http://host:8080). Overrides DB_URL.")
	flagDBDir      := flag.String("db-dir",      sentinel, "Directory for the mmdb files. Overrides DB_DIR. Default: /data")
	flagListenAddr := flag.String("listen-addr", sentinel, "Listen address. Overrides LISTEN_ADDR. Default: 127.0.0.1:8080")
	flagLicenseKey := flag.String("license-key", sentinel, "CDN license key (Basic auth token). Overrides LICENSE_KEY. Optional.")
	flag.Parse()

	resolve := func(flagVal, envKey, defaultVal string) string {
		if flagVal != sentinel {
			return flagVal
		}
		if v := os.Getenv(envKey); v != "" {
			return v
		}
		return defaultVal
	}

	dbURL      = resolve(*flagDBURL,      "DB_URL",      "")
	dbDir      = resolve(*flagDBDir,      "DB_DIR",      "/data")
	listenAddr = resolve(*flagListenAddr, "LISTEN_ADDR", "127.0.0.1:8080")
	licenseKey = resolve(*flagLicenseKey, "LICENSE_KEY", "")

	switch {
	case dbURL != "":
		log.Printf("Mode: peer sync from %s", dbURL)
		logProxyConfig(dbURL)
	case licenseKey != "":
		log.Printf("Mode: CDN CSV build — licensed")
		logProxyConfig(cdnPrefix2regURL)
	default:
		log.Printf("Mode: CDN CSV build — anonymous")
		logProxyConfig(cdnPrefix2regURL)
	}

	if err := os.MkdirAll(dbDir, 0755); err != nil {
		log.Fatalf("failed to create directory %s: %v", dbDir, err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Load or build both databases.
	log.Println("Initialising prefix2reg database...")
	if err := loadOrBuild(ctx, prefix2regDBFileName, prefix2regUpdateFile, &prefix2regDB, updatePrefix2reg); err != nil {
		log.Fatalf("failed to initialise prefix2reg database: %v", err)
	}

	log.Println("Initialising asn2reg database...")
	if err := loadOrBuild(ctx, asn2regDBFileName, asn2regUpdateFile, &asn2regDB, updateAsn2reg); err != nil {
		log.Fatalf("failed to initialise asn2reg database: %v", err)
	}

	// Schedule periodic updates at 12:30 UTC (CDN publication slot).
	schedulePeriodicUpdate(ctx, "prefix2reg", updatePrefix2reg)
	schedulePeriodicUpdate(ctx, "asn2reg", updateAsn2reg)

	// HTTP routes.
	http.HandleFunc("/", indexHandler)
	http.HandleFunc("/favicon.png", faviconHandler)
	http.HandleFunc("/openapi.json", openapiHandler)
	http.HandleFunc("/api/v1/registry", lookupHandler())
	http.HandleFunc("/db/prefix2reg", getDBHandler(prefix2regDBFileName))
	http.HandleFunc("/db/as2reg", getDBHandler(asn2regDBFileName))

	srv := &http.Server{
		Addr:         listenAddr,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 10 * time.Second,
	}
	log.Printf("http2registry server listening on %s", listenAddr)
	if err := srv.ListenAndServe(); err != nil {
		log.Fatalf("server stopped: %v", err)
	}
}
