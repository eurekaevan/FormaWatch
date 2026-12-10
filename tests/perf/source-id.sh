#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname -- "${BASH_SOURCE[0]}")/../.."
git ls-files -co --exclude-standard -z -- cmd internal go.mod go.sum deploy tests/perf | LC_ALL=C sort -zu |
    xargs -0 sha256sum | sha256sum | cut -d ' ' -f 1
