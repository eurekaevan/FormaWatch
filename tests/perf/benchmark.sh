#!/usr/bin/env bash
set -euo pipefail
umask 077
[[ $# -ge 1 && $# -le 2 ]] || { echo 'usage: bash tests/perf/benchmark.sh NEW_RESULT_DIR [SOURCE_DIR]' >&2; exit 2; }
out=$(realpath -m -- "$1")
source_dir=${2:-$(dirname -- "${BASH_SOURCE[0]}")/../..}
mkdir -- "$out"
cd "$source_dir"
export GOMAXPROCS=${GOMAXPROCS:-1}
repetitions=${FW_BENCH_COUNT:-5}
sample_time=${FW_BENCH_TIME:-500ms}
{
    printf 'commit=%s\n' "${FW_BENCH_COMMIT:-$(git rev-parse HEAD 2>/dev/null || printf unknown)}"
    go version
    uname -srm
    if command -v lscpu >/dev/null; then LC_ALL=C lscpu | awk '/^Model name:/'; fi
    printf 'available_cpus=%s\nGOMAXPROCS=%s\nbenchtime=%s\ncount=%s\n' "$(nproc)" "$GOMAXPROCS" "$sample_time" "$repetitions"
    awk '/^MemTotal:/{print}' /proc/meminfo
    awk '/^Cpus_allowed_list:/{print}' /proc/self/status
    scope=$(sed -n 's/^0:://p' /proc/self/cgroup)
    for file in cpu.max memory.max memory.swap.max; do
        if [[ -r /sys/fs/cgroup$scope/$file ]]; then
            printf '%s=%s\n' "$file" "$(cat "/sys/fs/cgroup$scope/$file")"
        fi
    done
    go list -m modernc.org/sqlite
} > "$out/environment.txt"
status=0
go test -mod=readonly -run '^$' -bench '^Benchmark(Replay|ReadSeries|HistoryRanges|WriteDuringHistory|Ledger(ReadAndRebuild|HistoricalChanges)|LocalScreener|RealtimeUnrelatedEvents|Render90Days)' \
    -benchmem -benchtime="$sample_time" -count="$repetitions" \
    ./internal/domain ./internal/storage ./internal/bot ./internal/scheduler ./internal/chart > "$out/benchmark.txt" || status=$?
if ((status != 0)); then
    cat "$out/benchmark.txt" >&2
    exit "$status"
fi
if [[ ${FW_BENCH_PROFILES:-1} == 1 ]]; then
    go test -mod=readonly -c -o "$out/domain.test" ./internal/domain
    "$out/domain.test" -test.run '^$' -test.bench 'BenchmarkReplay90Days/smart-30d' -test.benchtime=2s \
        -test.cpuprofile="$out/cpu.pprof" -test.memprofile="$out/memory.pprof" \
        -test.blockprofile="$out/block.pprof" -test.mutexprofile="$out/mutex.pprof" \
        -test.blockprofilerate=1 -test.mutexprofilefraction=1 -test.trace="$out/goroutines.trace" > "$out/profile-run.txt" || status=$?
    if ((status != 0)); then
        cat "$out/profile-run.txt" >&2
        exit "$status"
    fi
fi
