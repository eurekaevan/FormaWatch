#!/usr/bin/env bash
set -euo pipefail
cd "$(dirname -- "${BASH_SOURCE[0]}")/../.."
report=$(mktemp)
trap 'rm -f -- "$report"' EXIT
source_id=$(bash tests/perf/source-id.sh)

# Synthetic reports for parser checks only. Never write to the release evidence path.
valid=$(jq -n --arg source "$source_id" '{
  Source: $source, Mode: "mixed", CPUMax: "100000 100000",
  MemoryMax: "536870912", SwapMax: "0", OOM: "oom 0\noom_kill 0",
  Final: {
    ElapsedSeconds: 86400, Socket: {Received: 1}, Realtime: {Confirmed: 1},
    Outbox: {Sent: 1}, Analytics: 1, MenuReplies: 2,
    Metrics: {Latency: {scheduled_check: {Count: 2}}}
  }
}')
printf '%s\n' "$valid" > "$report"
bash tests/perf/verify-soak.sh "$report"

for mutation in \
    '.Final.ElapsedSeconds = 86399' \
    '.Final.ElapsedSeconds = "86400"' \
    '.Final.Analytics = "0"' \
    '.Final.Analytics = 0.5' \
    '.Final.Metrics.Latency.scheduled_check.Count = 1' \
    '.OOM = "oom 01\noom_kill 0"' \
    '.OOM += "\noom_kill 1"' \
    '.Source = "mismatch"' \
    '.SwapMax = "max"' \
    '., .'; do
    jq "$mutation" <<< "$valid" > "$report"
    if bash tests/perf/verify-soak.sh "$report" >/dev/null 2>&1; then
        printf 'Unexpectedly accepted soak report after mutation: %s\n' "$mutation" >&2
        exit 1
    fi
done
