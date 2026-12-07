#!/usr/bin/env bash
set -euo pipefail

fail() {
    printf '%s\n' "$1" >&2
    exit 1
}

usage() {
    printf 'Usage: sudo bash deploy/install.sh [initial-config.toml]\n'
}

if [[ ${1:-} == --help ]]; then
    usage
    exit 0
fi
if (( $# > 1 )); then
    usage >&2
    exit 2
fi
(( EUID == 0 )) || fail 'Run this installer as root.'

deploy_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
binary_source="$deploy_dir/../formawatch"
binary_path=/usr/local/bin/formawatch
config_dir=/etc/formawatch
config_path="$config_dir/formawatch.toml"
credential_dir="$config_dir/credentials"
unit=formawatch.service

[[ -f "$binary_source" && -x "$binary_source" ]] || fail 'Extract the matching FormaWatch release archive before running the installer.'
[[ -f "$deploy_dir/$unit" && -f "$deploy_dir/formawatch.sysusers.conf" ]] || fail 'The systemd files are missing from the release archive.'

exec 9>/run/formawatch-install.lock
flock -n 9 || fail 'Another FormaWatch installer is running.'

initial_config=${1:-$deploy_dir/formawatch.toml}
config_source=$initial_config
if [[ -e "$config_path" || -L "$config_path" ]]; then
    config_source=$config_path
    printf 'Using existing configuration at %s\n' "$config_path"
fi
"$binary_source" validate --config "$config_source"

install -D -m 0644 -- "$deploy_dir/formawatch.sysusers.conf" /etc/sysusers.d/formawatch.conf
systemd-sysusers /etc/sysusers.d/formawatch.conf
install -d -m 0750 -o root -g formawatch -- "$config_dir"
install -d -m 0700 -o root -g root -- "$credential_dir"
if [[ "$config_source" != "$config_path" ]]; then
    install -m 0640 -o root -g formawatch -- "$config_source" "$config_path"
fi

ensure_credential() (
    local path="$credential_dir/$1" staged
    if [[ -f "$path" && -s "$path" && ! -L "$path" ]]; then
        return 0
    fi
    [[ ! -e "$path" && ! -L "$path" ]] || fail "Expected a nonempty regular credential file at $path."
    [[ -t 0 ]] || fail "Open an interactive terminal to supply $1."

    staged=$(mktemp "$credential_dir/.${1}.XXXXXX")
    trap 'rm -f -- "$staged"' EXIT
    env -u CREDENTIALS_DIRECTORY systemd-ask-password "$2" > "$staged"
    [[ -s "$staged" ]] || fail "Empty value for $1."
    ln -T -- "$staged" "$path"
)

ensure_credential telegram_token 'Telegram Bot Token'
ensure_credential telegram_chat_id 'Telegram numeric Chat ID'

mkdir -p -- "$(dirname -- "$binary_path")"
staged_binary=$(mktemp "$binary_path.XXXXXX")
trap 'rm -f -- "$staged_binary"' EXIT
install -m 0755 -- "$binary_source" "$staged_binary"
mv -fT -- "$staged_binary" "$binary_path"
install -m 0644 -- "$deploy_dir/$unit" "/etc/systemd/system/$unit"

runuser -u formawatch -- "$binary_path" validate --config "$config_path"
systemctl daemon-reload
systemctl restart "$unit"
systemctl is-active "$unit"
printf 'Follow service logs with: journalctl -u %s -n 40 -f\n' "$unit"
