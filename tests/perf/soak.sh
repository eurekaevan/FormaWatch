#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ $# == 3 ]] || { echo 'usage: bash tests/perf/soak.sh {baseline|mixed} DURATION NEW_RESULT_DIR' >&2; exit 2; }
mode=$1 duration=$2
[[ $mode == baseline || $mode == mixed ]]
dir=$(realpath -m -- "$3")
mkdir -- "$dir"
cd "$(dirname -- "${BASH_SOURCE[0]}")/../.."
source_id=$(bash tests/perf/source-id.sh)
go test -mod=readonly -c -o "$dir/soak.test" ./internal/app
: > "$dir/test.log"
unit="formawatch-soak-$(basename -- "$dir")"
systemd-run --user --no-block --unit "$unit" --collect \
    -p WorkingDirectory="$dir" -p UMask=0077 -p CPUQuota=100% -p MemoryMax=512M -p MemorySwapMax=0 \
    -p "StandardOutput=append:$dir/test.log" -p "StandardError=inherit" \
    -E GOMAXPROCS=1 -E FW_SOAK_DIRECTORY="$dir" -E FW_SOAK_DURATION="$duration" \
    -E FW_SOAK_MODE="$mode" -E FW_SOAK_SOURCE="$source_id" \
    "$dir/soak.test" -test.v -test.run '^TestConstrainedSoak$' -test.timeout=0
