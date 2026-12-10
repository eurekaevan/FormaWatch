#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ $# == 1 ]] || { echo 'usage: bash tests/perf/prepare-baseline.sh NEW_SOURCE_DIR' >&2; exit 2; }
out=$(realpath -m -- "$1")
cd "$(dirname -- "${BASH_SOURCE[0]}")/../.."
mkdir -- "$out"
git archive 7ede1752c570802fcc8e3ca14dc6c38c4502ff7e | tar -xf - -C "$out"
# Overlay only workload fixtures. Production Go and SQL come from the release.
python3 - "$out" <<'PY'
from pathlib import Path
import re
import sys

baseline = Path(sys.argv[1])
for name, funcs, replacements in [
    ("internal/domain/advanced_test.go", ["BenchmarkReplayWorkloads"], []),
    ("internal/storage/strategy_test.go", ["BenchmarkWriteDuringHistory", "BenchmarkHistoryRanges"], [
        ('\t"errors"\n', '\t"errors"\n\t"fmt"\n'),
    ]),
    ("internal/storage/trading_test.go", ["BenchmarkLedgerHistoricalChanges"], [
        ("[]int{10, 100, 1000}", "[]int{10, 100, 1000, 10000}"),
        ('\t"database/sql"\n', '\t"database/sql"\n\t"encoding/json"\n'),
    ]),
    ("internal/bot/interaction_v3_test.go", ["BenchmarkLocalScreenerMixedQuality"], [("[]int{10, 100}", "[]int{10, 50, 100}")]),
]:
    current = Path(name).read_text()
    target = baseline / name
    text = target.read_text()
    for original, revised in replacements:
        assert text.count(original) == 1, (name, original)
        text = text.replace(original, revised, 1)
    for func in funcs:
        match = re.search(r"(?ms)^func " + re.escape(func) + r"\(b \*testing\.B\) \{.*?^\}", current)
        assert match is not None, (name, func)
        text += "\n" + match.group() + "\n"
    target.write_text(text)
PY
