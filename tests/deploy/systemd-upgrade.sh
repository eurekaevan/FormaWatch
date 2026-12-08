#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf 'FAIL %s\n' "$*" >&2; exit 1; }
assert_eq() { [[ "$1" == "$2" ]] || fail "expected '$1', got '$2'"; }
expect_failure() { if "$@"; then fail 'command unexpectedly succeeded'; fi; }

if [[ ${1:-} == --help ]]; then
    printf '%s\n' 'Run as root inside a newly provisioned, disposable Linux VM with systemd:' \
        '  bash tests/deploy/systemd-upgrade.sh OLD.tar.gz OLD_CHECKSUMS CANDIDATE.tar.gz CANDIDATE_CHECKSUMS OTHER_ARCH_CANDIDATE.tar.gz' \
        'Set /etc/formawatch-disposable-test to formawatch-systemd-acceptance in that VM before running.'
    exit
fi
(( $# == 5 )) || fail 'use --help for arguments'
(( EUID == 0 )) || fail 'run as root in a disposable VM'
assert_eq systemd "$(< /proc/1/comm)"
systemd-detect-virt --vm --quiet || fail 'a disposable virtual machine is required'
[[ -f /etc/formawatch-disposable-test ]] || fail 'missing disposable VM marker'
assert_eq formawatch-systemd-acceptance "$(< /etc/formawatch-disposable-test)"
systemctl list-units --no-legend >/dev/null
for cmd in curl flock journalctl openssl python3 setsid sha256sum sqlite3 systemd-run systemd-sysusers tar; do
    command -v "$cmd" >/dev/null || fail "required tool missing: $cmd"
done

unit=formawatch.service
installed=/usr/local/bin/formawatch
conf=/etc/formawatch
control=/var/lib/formawatch-acceptance
db="$control/prices.db"
backup=/var/backups/formawatch
work=/opt/formawatch-acceptance
dropin=/etc/systemd/system/$unit.d
for path in "$installed" "$conf" "$control" "$backup" "$work" "$dropin" /etc/systemd/system/"$unit"; do
    [[ ! -e "$path" && ! -L "$path" ]] || fail "VM contains existing state at $path"
done
if systemctl cat "$unit" >/dev/null 2>&1 || getent passwd formawatch >/dev/null; then
    fail 'VM already contains a FormaWatch installation'
fi
if grep -Eq '(^|[[:space:]])(api\.telegram\.org|api\.warframe\.market)([[:space:]]|$)' /etc/hosts; then
    fail '/etc/hosts already contains provider names'
fi

fixture_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
old_archive=$(realpath -e -- "$1")
old_checksums=$(realpath -e -- "$2")
archive=$(realpath -e -- "$3")
checksums=$(realpath -e -- "$4")
wrong_arch=$(realpath -e -- "$5")

verify_archive() {
    local archive_file=$1 sums=$2 filename expected result
    filename=$(basename -- "$archive_file")
    expected=$(awk -v file="$filename" '$2 == file || $2 == "*" file { print $1 }' "$sums")
    [[ $expected =~ ^[0-9a-fA-F]{64}$ ]] || fail "no unique checksum for $filename"
    result=$(sha256sum -- "$archive_file")
    assert_eq "${expected,,}" "${result%% *}"
}
verify_archive "$old_archive" "$old_checksums"
verify_archive "$archive" "$checksums"
verify_archive "$wrong_arch" "$checksums"

install -d -m 0755 -- "$work"
install -d -- "$work/old" "$work/target" "$work/corrupt"
tar -xzf "$old_archive" --no-same-owner -C "$work/old"
tar -xzf "$archive" --no-same-owner -C "$work/target"
candidate="$work/target"
old_version=$("$work/old/formawatch" version)
new_version=$("$candidate/formawatch" version)
[[ $old_version == 'FormaWatch 0.3.0 '* ]] || fail 'old package must contain v0.3.0'
read -r program target_version _ <<< "$new_version"
[[ $program == FormaWatch && $target_version =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$ ]] ||
    fail 'target did not identify a valid release version'
[[ $target_version != 0.3.0 ]] || fail 'target release must be newer than v0.3.0'
preflight=(bash "$candidate/deploy/install.sh" preflight --archive "$archive" --checksums "$checksums")
upgrade=(bash "$candidate/deploy/install.sh" upgrade --archive "$archive" --checksums "$checksums")

mock_pid=
wal_pid=
upgrade_pid=
finish() {
    local code=$?
    trap - EXIT
    if [[ -n $upgrade_pid ]]; then
        kill -KILL -- "-$upgrade_pid" 2>/dev/null || true
        wait "$upgrade_pid" 2>/dev/null || true
    fi
    if [[ -n $wal_pid ]]; then
        kill "$wal_pid" 2>/dev/null || true
        wait "$wal_pid" 2>/dev/null || true
    fi
    if [[ -n $mock_pid ]]; then
        kill "$mock_pid" 2>/dev/null || true
        wait "$mock_pid" 2>/dev/null || true
    fi
    if (( code != 0 )); then
        systemctl status "$unit" --no-pager -l >&2 || true
        journalctl -u "$unit" --no-pager -n 80 >&2 || true
        if [[ -r $work/interruption.log ]]; then
            cat "$work/interruption.log" >&2
        fi
    fi
    exit "$code"
}
trap finish EXIT

systemd_version=$(systemctl --version)
printf 'Host %s, VM %s, %s, %s\n' "$(uname -srmo)" "$(systemd-detect-virt --vm)" \
    "${systemd_version%%$'\n'*}" "$(sqlite3 --version)"

openssl req -x509 -newkey rsa:2048 -nodes -days 2 -subj /CN=formawatch-acceptance \
    -addext 'subjectAltName=DNS:api.warframe.market,DNS:api.telegram.org' \
    -keyout "$work/fixture.key" -out "$work/fixture.crt" >/dev/null 2>&1
chmod 0644 -- "$work/fixture.crt"
printf '\n127.0.0.1 api.warframe.market api.telegram.org\n' >> /etc/hosts
python3 "$fixture_dir/providers.py" "$work" &
mock_pid=$!

wait_for() {
    local seconds=$1
    shift
    local deadline=$((SECONDS + seconds))
    until "$@"; do
        if (( SECONDS >= deadline )); then
            fail "timed out waiting for $*"
        fi
        sleep 0.2
    done
}
wait_for 15 test -f "$work/providers-ready"
curl -fsS --max-time 5 --noproxy '*' --cacert "$work/fixture.crt" https://api.warframe.market/v2/items >/dev/null

systemd-sysusers "$work/old/deploy/formawatch.sysusers.conf"
install -d -m 0750 -o root -g formawatch -- "$conf"
install -d -m 0700 -- "$conf/credentials"
printf '%s\n' '987654321:offline_acceptance_fixture' > "$conf/credentials/telegram_token"
printf '%s\n' 42 > "$conf/credentials/telegram_chat_id"
install -d -m 0700 -o formawatch -g formawatch -- "$control"
install -d -m 0755 -- "$dropin"

# The original v0.3.0 binary rejects the ACL mask used by newer systemd
# credential mounts. Cases that start v0.3.0 use private fixture copies.
legacy_dropin="$dropin/legacy-test-credentials.conf"
credential_mode=$(systemd-run --quiet --pipe --wait --collect -p User=formawatch -p Group=formawatch \
    -p PrivateNetwork=yes -p "LoadCredential=probe:$conf/credentials/telegram_token" \
    /bin/sh -c 'stat -c %a "$CREDENTIALS_DIRECTORY/probe"')
case $credential_mode in
    400) ;;
    440)
        install -d -m 0750 -o root -g formawatch -- "$work/legacy-credentials"
        printf '[Service]\n' > "$legacy_dropin"
        for credential in telegram_token telegram_chat_id; do
            install -m 0400 -o formawatch -g formawatch -- "$conf/credentials/$credential" "$work/legacy-credentials/$credential"
            printf 'BindReadOnlyPaths=%s:/run/credentials/%s/%s\n' \
                "$work/legacy-credentials/$credential" "$unit" "$credential" >> "$legacy_dropin"
        done
        printf 'systemd credential mode 440: using private fixture copies for v0.3.0 compatibility.\n'
        ;;
    *) fail "Unexpected systemd credential mode: $credential_mode" ;;
esac

cat > "$dropin/acceptance.conf" <<EOF
[Service]
ReadWritePaths=$control
Environment=SSL_CERT_FILE=$work/fixture.crt
Environment=NO_PROXY=api.warframe.market,api.telegram.org
ExecStopPost=/bin/bash $work/phase-hook stop $target_version
ExecStartPre=/bin/bash $work/phase-hook pre $target_version
ExecStartPost=/bin/bash $work/phase-hook post $target_version
EOF
chmod 0644 -- "$dropin/acceptance.conf"
cat > "$work/phase-hook" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
cd /var/lib/formawatch-acceptance
if [[ $1 == stop && -f break-migration ]]; then
    rm -- break-migration
    sqlite3 -bail prices.db 'CREATE TABLE price_samples(fixture_reason TEXT)'
fi
if [[ $(/usr/local/bin/formawatch version) == "FormaWatch $2 "* ]]; then
    if [[ ( $1 == pre || $1 == post ) && -f hold-$1 ]]; then
        rm -- "hold-$1"
        if [[ $1 == post ]]; then
            stat -c %s /opt/formawatch-acceptance/requests > held-post-requests
        fi
        touch "held-$1"
        exec sleep 120
    fi
    if [[ $1 == post && -f break-start ]]; then
        rm -- break-start
        sqlite3 -readonly -bail prices.db 'PRAGMA user_version' > failed-start-schema
        exit 1
    fi
fi
EOF
chmod 0755 -- "$work/phase-hook"

cat > "$conf/formawatch.toml" <<EOF
[http]
connect_timeout = "2s"
request_timeout = "3s"
max_retries = 0

[database]
path = "$db"
retention_days = 31

[market]
order_source = "all"
requests_per_second = 3

[monitoring]
interval = "23s"
cooldown = "53m"
workers = 2

[telegram]
enabled = true
interactive = true
allowed_user_ids = [42]
allowed_chat_ids = [42]
poll_timeout = "1s"

[[watch]]
id = "threshold"
slug = "rolling_guard"
side = "sell"
target_platinum = 15

[[watch]]
id = "new-low"
slug = "rolling_guard"
mode = "new_low"
enabled = false

[[watch]]
id = "paused"
slug = "rolling_guard"
side = "sell"
target_platinum = 16
enabled = false

[[watch]]
id = "completed"
slug = "rolling_guard"
mode = "new_low"
enabled = false

[[watch]]
id = "deleted"
slug = "rolling_guard"
side = "sell"
target_platinum = 17
enabled = false
EOF
chgrp formawatch -- "$conf/formawatch.toml"
chmod 0640 -- "$conf/formawatch.toml"

sql() { sqlite3 -bail -cmd '.timeout 5000' "$db" "$@"; }
old_schema_ready() {
    [[ -f $db ]] && [[ $(sql -readonly 'PRAGMA user_version') == 4 ]] &&
        [[ $(sql -readonly "SELECT count(*) FROM rules WHERE id='deleted'") == 1 ]]
}
old_healthy() {
    systemctl is-active --quiet "$unit"
    assert_eq "$old_version" "$("$installed" version)"
    assert_eq 4 "$(sql -readonly 'PRAGMA user_version')"
    assert_eq enabled "$(systemctl is-enabled "$unit")"
    [[ ! -e $backup/active && ! -e $conf/.upgrade-maintenance ]]
}

printf '\nPrepare the actual v0.3.0 installation and its Schema 4 fixture\n'
bash "$work/old/deploy/install.sh"
systemctl enable "$unit"
wait_for 20 old_schema_ready
destination=$(printf '%s' '987654321:42' | sha256sum)
sed "s/DESTINATION_HASH/${destination%% *}/" "$fixture_dir/schema4-fixture.sql" | sqlite3 -bail "$db"
sql -readonly 'PRAGMA journal_mode' | grep -Fxq wal
sha256sum -- "$conf/formawatch.toml" "$conf/credentials/telegram_token" "$conf/credentials/telegram_chat_id" \
    "$dropin/acceptance.conf" > "$work/config.sha256"
stat -c '%a %u %g %n' -- "$conf/formawatch.toml" "$conf/credentials" "$conf/credentials/"* > "$work/config.permissions"
old_healthy

check_fixture() {
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM rules WHERE id='threshold' AND revision=3 AND active=1 AND json_extract(config,'$.Target')=15")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM rules WHERE id='paused' AND active=0 AND completed_at IS NULL AND revision=4")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM rules WHERE id='completed' AND active=0 AND completed_at IS NOT NULL AND trade_price=31 AND revision=5")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM rules WHERE id='deleted' AND active=0 AND removed=1 AND revision=6")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM low_watch_state WHERE rule_id='new-low' AND lowest_price=12 AND break_count=2")"
    assert_eq 2 "$(sql -readonly "SELECT count(*) FROM low_price_events WHERE rule_id='new-low' AND order_id LIKE 'fixture-low-%'")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM listing_snapshots WHERE rule_id='new-low' AND api_version='fixture-v030' AND json_extract(quote_json,'$.sell.min')=12")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM notifications n JOIN low_price_events e ON n.low_event_id=e.id WHERE n.text='fixture-sent' AND n.state='sent' AND n.message_id=19000 AND e.new_low=18")"
    assert_eq 1 "$(sql -readonly "SELECT count(*) FROM notifications n JOIN low_price_events e ON n.low_event_id=e.id WHERE n.text='fixture-pending' AND n.state='queued' AND n.attempts=1 AND e.new_low=12")"
    assert_eq 'Asia/Taipei|interval=23s' "$(sql -readonly "SELECT json_extract(body,'$.Zone'),json_extract(body,'$.Watch[0]') FROM bot_preferences WHERE user_id=42")"
    assert_eq '1234|fixture-nav-generation' "$(sql -readonly 'SELECT message_id,generation FROM bot_navigation WHERE user_id=42 AND chat_id=42')"
    assert_eq rolling_guard "$(sql -readonly "SELECT entry FROM bot_collections WHERE user_id=42 AND kind='favorite'")"
    assert_eq ok "$(sql -readonly 'PRAGMA integrity_check')"
    assert_eq '' "$(sql -readonly 'PRAGMA foreign_key_check')"
    [[ ! -s $work/sent ]] || fail 'unexpected Telegram send'
}

target_info=$(env -u CREDENTIALS_DIRECTORY \
    FORMAWATCH_TELEGRAM_TOKEN_FILE="$conf/credentials/telegram_token" \
    FORMAWATCH_TELEGRAM_CHAT_ID_FILE="$conf/credentials/telegram_chat_id" \
    "$candidate/formawatch" preflight --config "$conf/formawatch.toml")
target_schema=$(awk -F= '$1 == "target_schema" { print $2 }' <<< "$target_info")
[[ $target_schema =~ ^[0-9]+$ && $target_schema -gt 4 ]] || fail 'target must support a schema newer than 4'

printf '\nB. Failed preflight protects the running installation\n'
old_main_pid=$(systemctl show "$unit" -p MainPID --value)
corrupt="$work/corrupt/$(basename -- "$archive")"
cp -- "$archive" "$corrupt"
printf corrupted >> "$corrupt"
expect_failure bash "$candidate/deploy/install.sh" upgrade --archive "$corrupt" --checksums "$checksums"
expect_failure bash "$candidate/deploy/install.sh" upgrade --archive "$wrong_arch" --checksums "$checksums"
cp -a -- "$conf/formawatch.toml" "$work/config.original"
printf '\n[invalid_fixture]\nunknown_key = true\n' >> "$conf/formawatch.toml"
expect_failure "${preflight[@]}"
cp -a -- "$work/config.original" "$conf/formawatch.toml"
chmod 0640 -- "$conf/credentials/telegram_token"
expect_failure "${preflight[@]}"
chmod 0600 -- "$conf/credentials/telegram_token"
assert_eq "$old_main_pid" "$(systemctl show "$unit" -p MainPID --value)"
old_healthy
"${preflight[@]}"
assert_eq "$old_main_pid" "$(systemctl show "$unit" -p MainPID --value)"

printf '\nC. A post-preflight migration failure rolls back to Schema 4\n'
touch "$control/break-migration"
expect_failure "${upgrade[@]}"
old_healthy
assert_eq price_samples "$(sql -readonly "SELECT name FROM sqlite_schema WHERE name='price_samples'")"
journalctl -u "$unit" --no-pager -o cat > "$work/migration-journal.log"
grep -Eq 'price_samples already exists' "$work/migration-journal.log" || fail 'the new daemon did not reach the injected migration collision'
sql 'DROP TABLE price_samples'
check_fixture

printf '\nD. A start failure after migration and READY restores the old release\n'
# Keep each injected failure independent of previous systemd start attempts.
systemctl reset-failed "$unit"
touch "$control/break-start"
expect_failure "${upgrade[@]}"
assert_eq "$target_schema" "$(< "$control/failed-start-schema")"
old_healthy
check_fixture

interrupt_upgrade() {
    local point=$1 schema=$2
    systemctl reset-failed "$unit"
    touch "$control/hold-$point"
    setsid "${upgrade[@]}" >> "$work/interruption.log" 2>&1 &
    upgrade_pid=$!
    wait_for 70 test -f "$control/held-$point"
    assert_eq "$new_version" "$("$installed" version)"
    assert_eq "$schema" "$(sql -readonly 'PRAGMA user_version')"
    [[ -s $backup/active && -f $conf/.upgrade-maintenance ]] || fail 'upgrade journal or gate missing'
    if [[ $point == post ]]; then
        assert_eq "local=ready version=$target_version schema=$target_schema external=pending" \
            "$(systemctl show "$unit" -p StatusText --value)"
        sleep 2
        assert_eq "$(< "$control/held-post-requests")" "$(stat -c %s "$work/requests")"
    fi
    kill -KILL -- "-$upgrade_pid"
    wait "$upgrade_pid" 2>/dev/null || true
    upgrade_pid=
    expect_failure "${preflight[@]}"
    bash "$candidate/deploy/install.sh" recover
    old_healthy
    check_fixture
}

printf '\nE. SIGKILL after replacing the binary, before migration\n'
interrupt_upgrade pre 4
printf '\nE. SIGKILL after migration and READY, before committing the upgrade\n'
interrupt_upgrade post "$target_schema"

printf '\nA/F/G/I. Upgrade actual v0.3.0 with uncheckpointed WAL, custom configuration and offline APIs\n'
systemctl reset-failed "$unit"
if [[ -f $legacy_dropin ]]; then
    # The running legacy process keeps its mount namespace. The new process
    # must start with the credentials issued directly by systemd.
    mv -- "$legacy_dropin" "$work/"
    systemctl daemon-reload
fi
# Pin the read snapshot until backup and startup have completed. A main-file-only
# reader proves that the sentinel exists solely in the committed WAL.
python3 - "$db" "$work/wal-ready" <<'PY' &
import pathlib
import sqlite3
import sys
import time

path = pathlib.Path(sys.argv[1]).as_uri()
reader = sqlite3.connect(path + "?mode=ro", uri=True)
reader.execute("BEGIN")
reader.execute("SELECT count(*) FROM service_state").fetchone()
with sqlite3.connect(path + "?mode=rw", uri=True) as writer:
    writer.execute("PRAGMA wal_autocheckpoint = 0")
    writer.execute("INSERT INTO service_state VALUES ('fixture-final-wal-commit', 804)")
with sqlite3.connect(path + "?immutable=1", uri=True) as main_only:
    assert main_only.execute("SELECT value FROM service_state WHERE key='fixture-final-wal-commit'").fetchone() is None
pathlib.Path(sys.argv[2]).touch()
time.sleep(300)
PY
wal_pid=$!
wait_for 10 test -f "$work/wal-ready"
assert_eq 804 "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
touch "$work/providers-down"
started_ms=$(date +%s%3N)
"${upgrade[@]}"
completed_ms=$(date +%s%3N)
kill "$wal_pid"
wait "$wal_pid" 2>/dev/null || true
wal_pid=
assert_eq "$new_version" "$("$installed" version)"
assert_eq "$target_schema" "$(sql -readonly 'PRAGMA user_version')"
assert_eq enabled "$(systemctl is-enabled "$unit")"
systemctl is-active --quiet "$unit"
[[ ! -e $backup/active && ! -e $conf/.upgrade-maintenance ]] || fail 'committed gate or journal remains'
assert_eq 804 "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
check_fixture
sha256sum -c -- "$work/config.sha256"
stat -c '%a %u %g %n' -- "$conf/formawatch.toml" "$conf/credentials" "$conf/credentials/"* | diff - "$work/config.permissions"
assert_eq 1 "$(getent passwd formawatch | wc -l | tr -d ' ')"

committed_manifest=$(grep -l -x 'status=committed' "$backup"/*/manifest)
[[ $committed_manifest == "$backup/"* && -f $committed_manifest ]] || fail 'expected one committed upgrade backup'
upgrade_backup=${committed_manifest%/manifest}/database
assert_eq 4 "$(sqlite3 -readonly -bail "$upgrade_backup" 'PRAGMA user_version')"
assert_eq 804 "$(sqlite3 -readonly -bail "$upgrade_backup" "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
assert_eq ok "$(sqlite3 -readonly -bail "$upgrade_backup" 'PRAGMA integrity_check')"
assert_eq '' "$(sqlite3 -readonly -bail "$upgrade_backup" 'PRAGMA foreign_key_check')"
assert_eq 700 "$(stat -c %a "$backup")"
assert_eq 700 "$(stat -c %a "${upgrade_backup%/database}")"
if grep -qF 'offline_acceptance_fixture' "$backup"/*/manifest; then
    fail 'secret appears in manifest'
fi
inactive_usec=$(systemctl show "$unit" -p InactiveEnterTimestampMonotonic --value)
active_usec=$(systemctl show "$unit" -p ActiveEnterTimestampMonotonic --value)
[[ $inactive_usec =~ ^[0-9]+$ && $active_usec =~ ^[0-9]+$ && $active_usec -gt $inactive_usec ]] ||
    fail 'systemd did not record a new activation after the old stop'
printf 'Upgrade wall time %d ms; stopped-to-ready interval %d ms (systemd monotonic timestamps)\n' \
    "$((completed_ms - started_ms))" "$(((active_usec - inactive_usec) / 1000))"

has_health() {
    local status
    status=$(systemctl show "$unit" -p StatusText --value)
    [[ $status == *"local=ready version=$target_version schema=$target_schema "* && $status == *"$1"* ]]
}
wait_for 45 has_health 'database=ok market=unavailable telegram=unavailable runtime=degraded'
rm -- "$work/providers-down"
wait_for 80 has_health 'database=ok market=ok telegram=ok runtime=healthy'

new_main_pid=$(systemctl show "$unit" -p MainPID --value)
rss_kib=$(awk '$1 == "VmRSS:" { print $2 }' "/proc/$new_main_pid/status")
db_bytes=$(stat -c %s -- "$db")
wal_bytes=$(stat -c %s -- "$db-wal")
cpu_start=$(awk '{print $14+$15}' "/proc/$new_main_pid/stat")
sample_start=$(date +%s%3N)
sleep 3
cpu_end=$(awk '{print $14+$15}' "/proc/$new_main_pid/stat")
sample_end=$(date +%s%3N)
cpu_pct=$(awk -v ticks="$((cpu_end - cpu_start))" -v hz="$(getconf CLK_TCK)" \
    -v ms="$((sample_end - sample_start))" 'BEGIN {printf "%.2f", 100000*ticks/(hz*ms)}')
printf 'Ready fixture (one active rule): %s KiB RSS, %s%% of one CPU over %d ms, DB %s bytes + WAL %s bytes\n' \
    "$rss_kib" "$cpu_pct" "$((sample_end - sample_start))" "$db_bytes" "$wal_bytes"

printf '\nH. Reinstalling the same release keeps the running process and backup\n'
"${upgrade[@]}"
assert_eq "$new_main_pid" "$(systemctl show "$unit" -p MainPID --value)"
assert_eq "$committed_manifest" "$(grep -l -x 'status=committed' "$backup"/*/manifest)"
check_fixture

printf '\nJ. Manual rollback asks for confirmation and saves post-upgrade state\n'
if [[ -f $work/${legacy_dropin##*/} ]]; then
    mv -- "$work/${legacy_dropin##*/}" "$legacy_dropin"
    systemctl daemon-reload
fi
sql "INSERT INTO service_state VALUES ('fixture-after-upgrade', 940)"
expect_failure bash "$candidate/deploy/install.sh" rollback </dev/null
assert_eq "$new_version" "$("$installed" version)"
bash "$candidate/deploy/install.sh" rollback --yes
old_healthy
assert_eq 804 "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
assert_eq '' "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-after-upgrade'")"
manual_manifest=$(grep -l -x 'operation=manual-rollback' "$backup"/*/manifest)
manual_backup=${manual_manifest%/manifest}/database
assert_eq "$target_schema" "$(sqlite3 -readonly -bail "$manual_backup" 'PRAGMA user_version')"
assert_eq 940 "$(sqlite3 -readonly -bail "$manual_backup" "SELECT value FROM service_state WHERE key='fixture-after-upgrade'")"
check_fixture
sha256sum -c -- "$work/config.sha256"

printf '\nPreserve a deliberately stopped and disabled installation\n'
systemctl disable --now "$unit"
"${upgrade[@]}"
assert_eq "$new_version" "$("$installed" version)"
assert_eq "$target_schema" "$(sql -readonly 'PRAGMA user_version')"
assert_eq inactive "$(systemctl show "$unit" -p ActiveState --value)"
assert_eq disabled "$(systemctl show "$unit" -p UnitFileState --value)"
bash "$candidate/deploy/install.sh" rollback --yes
assert_eq "$old_version" "$("$installed" version)"
assert_eq 4 "$(sql -readonly 'PRAGMA user_version')"
assert_eq inactive "$(systemctl show "$unit" -p ActiveState --value)"
assert_eq disabled "$(systemctl show "$unit" -p UnitFileState --value)"
check_fixture
printf '\nPASS A–J and inactive/disabled preservation. Diagnostics remain in the disposable VM.\n'
