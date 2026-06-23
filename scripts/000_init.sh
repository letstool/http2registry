#!/usr/bin/env bash
# Run once after cloning to initialise the vendor directory.
# If the network allows proxy.golang.org, 'go mod vendor' will fetch missing modules.
# Otherwise the vendor/ directory is already committed and no network access is needed.
set -euo pipefail
cd "$(dirname "$0")/.."
go mod tidy
go mod vendor
echo "Vendor directory initialised."
