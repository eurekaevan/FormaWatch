#!/usr/bin/env bash
set -euo pipefail
[[ $# == 1 && -f $1 ]] || { echo 'A completed soak summary is required before release.' >&2; exit 1; }
source_id=$(bash tests/perf/source-id.sh)
if ! jq -es --arg source "$source_id" '
  length == 1 and (.[0] |
    .Source == $source and .Mode == "mixed" and
    (.Final.ElapsedSeconds | type == "number" and . >= 86400) and
    .CPUMax == "100000 100000" and .MemoryMax == "536870912" and .SwapMax == "0" and
    (.OOM | split("\n") |
      map(select(startswith("oom "))) == ["oom 0"] and
      map(select(startswith("oom_kill "))) == ["oom_kill 0"]) and
    (.Final | [.Socket.Received, .Realtime.Confirmed, .Outbox.Sent, .Analytics] |
      all(type == "number" and . > 0 and floor == .)) and
    (.Final | [.MenuReplies, .Metrics.Latency.scheduled_check.Count] |
      all(type == "number" and . >= 2 and floor == .))
  )
' "$1" >/dev/null; then
    echo 'Soak evidence does not match the source, duration, resource limits, or required workload.' >&2
    exit 1
fi
