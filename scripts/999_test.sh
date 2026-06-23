#!/usr/bin/env bash
set -euo pipefail
BASE="${1:-http://127.0.0.1:8080}"

echo "=== Testing http2registry at $BASE ==="

echo ""
echo "--- IPv4 lookup (1.1.1.1) ---"
curl -s -X POST "$BASE/api/v1/registry" \
  -H "Content-Type: application/json" \
  -d '{"query":"1.1.1.1"}' | python3 -m json.tool

echo ""
echo "--- IPv6 lookup (2606:4700::) ---"
curl -s -X POST "$BASE/api/v1/registry" \
  -H "Content-Type: application/json" \
  -d '{"query":"2606:4700::"}' | python3 -m json.tool

echo ""
echo "--- ASN lookup (AS13335) ---"
curl -s -X POST "$BASE/api/v1/registry" \
  -H "Content-Type: application/json" \
  -d '{"query":"AS13335"}' | python3 -m json.tool

echo ""
echo "--- Unknown format ---"
curl -s -X POST "$BASE/api/v1/registry" \
  -H "Content-Type: application/json" \
  -d '{"query":"notvalid"}' | python3 -m json.tool

echo ""
echo "--- OpenAPI spec ---"
curl -s "$BASE/openapi.json" | python3 -c "import sys,json; d=json.load(sys.stdin); print('OK —', d['info']['title'])"

echo ""
echo "=== All tests passed ==="
