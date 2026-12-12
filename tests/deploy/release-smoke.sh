#!/usr/bin/env bash
set -euo pipefail
export LC_ALL=C
umask 022

fail() {
    printf '%s\n' "$*" >&2
    exit 1
}

[[ $# == 2 ]] || fail 'Usage: bash tests/deploy/release-smoke.sh DIST_DIRECTORY VERSION'
dist=$(realpath -e -- "$1")
version=${2#v}
number='(0|[1-9][0-9]*)'
[[ $version =~ ^$number\.$number\.$number$ ]] || fail 'Expected a stable release version.'
case $(uname -m) in
    x86_64) native=amd64 ;;
    aarch64) native=arm64 ;;
    *) fail 'Expected an AMD64 or ARM64 Linux test host.' ;;
esac
[[ $(uname -s) == Linux ]] || fail 'Expected a Linux test host.'

stage=$(mktemp -d)
trap 'rm -rf -- "$stage"' EXIT
cd -- "$dist"
amd64="formawatch_${version}_linux_amd64.tar.gz"
arm64="formawatch_${version}_linux_arm64.tar.gz"
mapfile -t checksums < checksums.txt
[[ ${#checksums[@]} == 3 ]] || fail 'Expected checksums for two archives and the installer.'
for archive in "$amd64" "$arm64" install.sh; do
    matches=0
    for entry in "${checksums[@]}"; do
        if [[ ${entry:0:64} =~ ^[[:xdigit:]]{64}$ && ( ${entry:64} == "  $archive" || ${entry:64} == " *$archive" ) ]]; then
            matches=$((matches + 1))
        fi
    done
    [[ $matches == 1 ]] || fail "Expected exactly one checksum for $archive."
done
sha256sum --strict --check checksums.txt

for arch in amd64 arm64; do
    archive="formawatch_${version}_linux_$arch.tar.gz"
    path="$stage/$arch"
    mkdir -- "$path"
    archive_entries=$(tar --quoting-style=escape -tzf "$archive")
    awk '!/^([[:alnum:]_][[:alnum:]_.-]*\/)*[[:alnum:]_][[:alnum:]_.-]*\/?$/ || seen[$0]++ { exit 1 }' <<< "$archive_entries" ||
        fail "Unsafe or duplicate archive entry in $archive."
    tar --quoting-style=escape -tvzf "$archive" | awk '
        $1 !~ /^[-d]r[-w][-x]r-[-x]r-[-x]$/ { bad = 1 }
        END { exit bad }
    ' || fail "Archive contains unsafe file type or permissions in $archive."
    tar -xzf "$archive" --no-same-owner --no-same-permissions -C "$path"
    for required in \
        README.md LICENSE licenses/golang.org-x-image.txt licenses/golang.org-x-text.txt licenses/github.com-coder-websocket.txt CHANGELOG.md formawatch.example.toml \
        docs/analytics.md docs/market-intelligence.md docs/new-low.md docs/recovery.md docs/realtime.md \
        docs/telegram.md docs/trading.md docs/upgrade.md docs/verification.md docs/performance.md docs/diagnostics.md docs/database.md \
        deploy/formawatch.service deploy/formawatch.sysusers.conf deploy/formawatch.toml \
        tests/deploy/providers.py tests/deploy/schema4-fixture.sql tests/deploy/schema5-fixture.sql \
        tests/deploy/schema6-fixture.sql tests/deploy/schema7-fixture.sql tests/deploy/baselines.tsv; do
        [[ -f "$path/$required" ]] || fail "$archive is missing $required."
        case $(stat -c %a "$path/$required") in
            444|644) ;;
            *) fail "$archive contains unexpected permissions for $required." ;;
        esac
    done
    for executable in formawatch deploy/install.sh tests/deploy/release-smoke.sh tests/deploy/systemd-upgrade.sh; do
        [[ -f "$path/$executable" && $(stat -c %a "$path/$executable") == 755 ]] ||
            fail "$archive is missing an executable: $executable"
    done
    cmp -- install.sh "$path/deploy/install.sh"
    for script in "$path"/deploy/*.sh "$path"/tests/deploy/*.sh; do
        bash -n "$script"
    done
    machine=$(readelf -h "$path/formawatch" | awk -F ': *' '/Machine:/ { print $2 }')
    headers=$(readelf -lW "$path/formawatch")
    [[ $headers != *' INTERP '* ]] || fail "$archive's binary needs a dynamic interpreter."
    case $arch in
        amd64) [[ $machine == 'Advanced Micro Devices X86-64' ]] ;;
        arm64) [[ $machine == AArch64 ]] ;;
    esac || fail "Unexpected ELF machine for $archive: $machine"

    if [[ $arch == "$native" ]]; then
        version_info=$("$path/formawatch" version)
        [[ $version_info == "FormaWatch $version "* && $version_info == *" target=linux/$arch" ]] ||
            fail "Unexpected binary version: $version_info"
        printf '%s\n' "$version_info"
        "$path/formawatch" validate --config "$path/formawatch.example.toml"
        "$path/formawatch" validate --config "$path/deploy/formawatch.toml"
        bash "$path/deploy/install.sh" --help
    fi
done
