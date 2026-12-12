#!/usr/bin/env bash
set -euo pipefail
umask 077

fail() { printf 'FAIL %s\n' "$*" >&2; exit 1; }
assert_eq() { [[ "$1" == "$2" ]] || fail "expected '$1', got '$2'"; }
expect_failure() { if "$@"; then fail 'command unexpectedly succeeded'; fi; }

if [[ ${1:-} == --help ]]; then
    printf '%s\n' 'Run as root inside a newly provisioned, disposable Linux VM with systemd:' \
        '  bash tests/deploy/systemd-upgrade.sh OLD.tar.gz OLD_CHECKSUMS CANDIDATE.tar.gz CANDIDATE_CHECKSUMS OTHER_ARCH_CANDIDATE.tar.gz' \
        '  bash tests/deploy/systemd-upgrade.sh --fresh CANDIDATE.tar.gz CANDIDATE_CHECKSUMS OTHER_ARCH_CANDIDATE.tar.gz' \
        'Set /etc/formawatch-disposable-test to formawatch-systemd-acceptance in that VM before running.'
    exit
fi
fresh=false
if [[ ${1:-} == --fresh ]]; then
    fresh=true
    shift
    (( $# == 3 )) || fail 'use --help for arguments'
else
    (( $# == 5 )) || fail 'use --help for arguments'
    old_archive=$(realpath -e -- "$1")
    old_checksums=$(realpath -e -- "$2")
    shift 2
fi
(( EUID == 0 )) || fail 'run as root in a disposable VM'
assert_eq systemd "$(< /proc/1/comm)"
systemd-detect-virt --vm --quiet || fail 'a disposable virtual machine is required'
[[ -f /etc/formawatch-disposable-test ]] || fail 'missing disposable VM marker'
assert_eq formawatch-systemd-acceptance "$(< /etc/formawatch-disposable-test)"
systemctl list-units --no-legend >/dev/null
for cmd in curl flock journalctl openssl python3 script setsid sha256sum sqlite3 systemd-run systemd-sysusers tar; do
    command -v "$cmd" >/dev/null || fail "required tool missing: $cmd"
done

unit=formawatch.service
installed=/usr/local/bin/formawatch
ctl=/usr/local/bin/formawatchctl
conf=/etc/formawatch
control=/var/lib/formawatch-acceptance
db="$control/prices.db"
backup=/var/backups/formawatch
work=/opt/formawatch-acceptance
dropin=/etc/systemd/system/$unit.d
for path in "$installed" "$ctl" "$conf" "$control" "$backup" "$work" "$dropin" /etc/systemd/system/"$unit"; do
    [[ ! -e "$path" && ! -L "$path" ]] || fail "VM contains existing state at $path"
done
if systemctl cat "$unit" >/dev/null 2>&1 || getent passwd formawatch >/dev/null; then
    fail 'VM already contains a FormaWatch installation'
fi
if grep -Eq '(^|[[:space:]])(api\.telegram\.org|api\.warframe\.market|ws\.warframe\.market)([[:space:]]|$)' /etc/hosts; then
    fail '/etc/hosts already contains provider names'
fi

fixture_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
archive=$(realpath -e -- "$1")
checksums=$(realpath -e -- "$2")
wrong_arch=$(realpath -e -- "$3")

verify_digest() {
    local result
    [[ $2 =~ ^[0-9a-fA-F]{64}$ ]] || fail "no unique checksum for $1"
    result=$(sha256sum -- "$1")
    assert_eq "${2,,}" "${result%% *}"
}

verify_archive() {
    local filename expected
    filename=$(basename -- "$1")
    expected=$(awk -v file="$filename" '$2 == file || $2 == "*" file { print $1 }' "$2")
    verify_digest "$1" "$expected"
}
verify_archive "$archive" "$checksums"
verify_archive "$wrong_arch" "$checksums"
if ! $fresh; then
    case $(uname -m) in
        x86_64) asset_column=5 ;;
        aarch64) asset_column=7 ;;
        *) fail 'unsupported test architecture' ;;
    esac
    baseline=$(awk -F '\t' -v col="$asset_column" -v file="${old_archive##*/}" '$col == file {print $1,$2,$3,$4,$(col+1)}' "$fixture_dir/baselines.tsv")
    read -r baseline_tag baseline_commit old_schema checksums_digest archive_digest <<< "$baseline"
    [[ -n $baseline_tag && $old_schema =~ ^[0-9]+$ && $baseline_commit =~ ^[0-9a-f]{40}$ ]] ||
        fail 'no supported pinned baseline for this archive'
    verify_digest "$old_checksums" "$checksums_digest"
    verify_digest "$old_archive" "$archive_digest"
    verify_archive "$old_archive" "$old_checksums"
fi

install -d -m 0755 -- "$work"
install -d -- "$work/target" "$work/corrupt"
tar -xzf "$archive" --no-same-owner -C "$work/target"
candidate="$work/target"
new_version=$("$candidate/formawatch" version)
read -r program target_version _ <<< "$new_version"
[[ $program == FormaWatch && $target_version =~ ^[0-9]+\.[0-9]+\.[0-9]+([-+][0-9A-Za-z.+-]+)?$ ]] ||
    fail 'target did not identify a valid release version'
initial=$candidate
if ! $fresh; then
    initial="$work/old"
    install -d -- "$initial"
    tar -xzf "$old_archive" --no-same-owner -C "$initial"
    old_version=$("$initial/formawatch" version)
    [[ $old_version == "FormaWatch ${baseline_tag#v} commit=$baseline_commit "* ]] ||
        fail 'baseline binary version or embedded commit differs from manifest'
    [[ $target_version != "${baseline_tag#v}" ]] || fail 'target must be newer than baseline'
fi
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
    -addext 'subjectAltName=DNS:api.warframe.market,DNS:api.telegram.org,DNS:ws.warframe.market' \
    -keyout "$work/fixture.key" -out "$work/fixture.crt" >/dev/null 2>&1
chmod 0644 -- "$work/fixture.crt"
printf '\n127.0.0.1 api.warframe.market api.telegram.org ws.warframe.market\n' >> /etc/hosts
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

systemd-sysusers "$initial/deploy/formawatch.sysusers.conf"
install -d -m 0750 -o root -g formawatch -- "$conf"
install -d -m 0700 -- "$conf/credentials"
printf '%s\n' '987654321:offline_acceptance_fixture' > "$conf/credentials/telegram_token"
printf '%s\n' 42 > "$conf/credentials/telegram_chat_id"
install -d -m 0700 -o formawatch -g formawatch -- "$control"
install -d -m 0755 -- "$dropin"

# The original v0.3.0 binary rejects the ACL mask used by newer systemd
# credential mounts. Cases that start v0.3.0 use private fixture copies.
legacy_dropin="$dropin/legacy-test-credentials.conf"
credential_mode=400
if [[ ${baseline_tag:-} == v0.3.0 ]]; then
    credential_mode=$(systemd-run --quiet --pipe --wait --collect -p User=formawatch -p Group=formawatch \
        -p PrivateNetwork=yes -p "LoadCredential=probe:$conf/credentials/telegram_token" \
        /bin/sh -c 'stat -c %a "$CREDENTIALS_DIRECTORY/probe"')
fi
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
Environment=NO_PROXY=api.warframe.market,api.telegram.org,ws.warframe.market
ExecStopPost=/bin/bash $work/phase-hook stop $target_version
ExecStartPre=+/bin/bash $work/realtime-hook $target_version
ExecStartPre=/bin/bash $work/phase-hook pre $target_version
ExecStartPost=/bin/bash $work/phase-hook post $target_version
EOF
chmod 0644 -- "$dropin/acceptance.conf"
# Fixture-only root hook. Enable realtime after the legacy config backup so the
# newly started process reaches READY with realtime requested during the gate.
cat > "$work/realtime-hook" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
cd /var/lib/formawatch-acceptance
if [[ -f enable-realtime && $(/usr/local/bin/formawatch version) == "FormaWatch $1 "* ]]; then
    rm -- enable-realtime
    if grep -Fxq '[realtime]' /etc/formawatch/formawatch.toml; then
        sed -i '/^\[realtime\]$/,/^\[/s/^enabled = false$/enabled = true/' /etc/formawatch/formawatch.toml
    else
        printf '\n[realtime]\nenabled = true\n' >> /etc/formawatch/formawatch.toml
    fi
    sqlite3 -bail prices.db "UPDATE rules SET config=json_set(config,'$.Execution','hybrid') WHERE id='threshold'"
    if [[ -f hold-post ]]; then
        sqlite3 -bail prices.db "UPDATE notifications SET next_attempt=0 WHERE text='fixture-pending'"
    fi
fi
EOF
chmod 0755 -- "$work/realtime-hook"
cat > "$work/phase-hook" <<'EOF'
#!/usr/bin/env bash
set -euo pipefail
cd /var/lib/formawatch-acceptance
if [[ $1 == stop && -f break-migration ]]; then
    collision=$(< break-migration)
    rm -- break-migration
    case $collision in
        price_samples|rule_observations|trades) sqlite3 -bail prices.db "CREATE TABLE $collision(fixture_reason TEXT)" ;;
        *) exit 1 ;;
    esac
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
retention_days = $(( ${old_schema:-0} >= 7 ? 120 : 31 ))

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
if (( ${old_schema:-0} >= 6 )); then
    cat >> "$conf/formawatch.toml" <<'EOF'

[realtime]
enabled = false
queue_capacity = 137
requests_per_second = 0.31
EOF
fi
chgrp formawatch -- "$conf/formawatch.toml"
chmod 0640 -- "$conf/formawatch.toml"

sql() { sqlite3 -bail -cmd '.timeout 5000' "$db" "$@"; }
old_schema_ready() {
    [[ -f $db ]] && [[ $(sql -readonly 'PRAGMA user_version') == "$old_schema" ]] &&
        [[ $(sql -readonly "SELECT count(*) FROM rules WHERE id='deleted'") == 1 ]]
}
old_healthy() {
    systemctl is-active --quiet "$unit"
    assert_eq "$old_version" "$("$installed" version)"
    assert_eq "$old_schema" "$(sql -readonly 'PRAGMA user_version')"
    assert_eq enabled "$(systemctl is-enabled "$unit")"
    [[ ! -e $backup/active && ! -e $conf/.upgrade-maintenance ]]
}
enable_due_digest() {
    local zone=UTC offset=0
    # Choose a local date that stays inside the current digest period during the restart.
    if [[ $(date -u +%H) == 23 ]]; then zone=Etc/GMT-1; offset=1; fi
    sql "INSERT INTO digest_preferences(bot,user_id,cadence,zone,minute,pool,enabled)
        VALUES ('987654321',42,'daily','$zone',strftime('%H','now','+$offset hours')*60+strftime('%M','now'),'favorite',1)
        ON CONFLICT(bot,user_id) DO UPDATE SET cadence=excluded.cadence,zone=excluded.zone,minute=excluded.minute,pool=excluded.pool,enabled=1"
}

printf '\nInstall verified %s with the custom configuration\n' "${baseline_tag:-v$target_version}"
bash "$initial/deploy/install.sh"
if $fresh; then
    cmp "$ctl" "$candidate/deploy/install.sh"
    "$ctl" status
    "$ctl" backup
    "$ctl" backups
    "$installed" db-check --database "$backup"/manual-*/database
    cmp "$conf/formawatch.toml" "$backup"/manual-*/config
    fresh_state=$(systemctl show "$unit" -p StatusText --value)
    target_schema=$(sql -readonly 'PRAGMA user_version')
    [[ $target_schema =~ ^[0-9]+$ && $target_schema -ge 7 ]] || fail 'missing trading schema'
    [[ $fresh_state == *"local=ready version=$target_version schema=$target_schema "* ]] || fail 'fresh install did not become ready'
    assert_eq "$new_version" "$("$installed" version)"
    assert_eq disabled "$(systemctl is-enabled "$unit" || true)"
    assert_eq active "$(systemctl is-active "$unit")"
    assert_eq 5 "$(sql -readonly 'SELECT count(*) FROM rules')"
    assert_eq 0 "$(sql -readonly 'SELECT count(*) FROM trades')"
    assert_eq 0 "$(sql -readonly 'SELECT count(*) FROM digest_preferences WHERE enabled=1')"
    fresh_pid=$(systemctl show "$unit" -p MainPID --value)
    "${upgrade[@]}"
    assert_eq "$fresh_pid" "$(systemctl show "$unit" -p MainPID --value)"
    assert_eq ok "$(sql -readonly 'PRAGMA integrity_check')"
    [[ ! -e $backup/latest && ! -e $backup/active && ! -e $conf/.upgrade-maintenance ]] ||
        fail 'same-version install left a transaction'
    [[ ! -e $work/websocket-requests ]] || fail 'fresh install enabled realtime by default'

    printf '\nA due digest waits for maintenance to end and survives service restart\n'
    systemctl stop "$unit"
    enable_due_digest
    touch "$conf/.upgrade-maintenance"
    requests_before_gate=$(stat -c %s "$work/requests")
    systemctl start "$unit"
    assert_eq "local=ready version=$target_version schema=$target_schema external=pending" \
        "$(systemctl show "$unit" -p StatusText --value)"
    sleep 2
    assert_eq "$requests_before_gate" "$(stat -c %s "$work/requests")"
    assert_eq 0 "$(sql -readonly 'SELECT count(*) FROM digest_deliveries')"
    [[ ! -s $work/sent ]] || fail 'Telegram sent a message before the maintenance gate opened'
    rm -- "$conf/.upgrade-maintenance"
    digest_delivered() { [[ $(sql -readonly 'SELECT state,attempts FROM digest_deliveries') == 'sent|1' ]]; }
    wait_for 30 digest_delivered
    systemctl restart "$unit"
    sleep 2
    assert_eq 1 "$(wc -l < "$work/sent" | tr -d ' ')"
    digest_delivered || fail 'digest delivery state changed after restart'

    printf '\nUninstall a running instance with a custom database path\n'
    uninstall=(bash "$candidate/deploy/install.sh" uninstall)
    systemctl enable "$unit"
    printf 'keep\n' > "$control/unrelated.txt"
    install -d -m 0700 -- "$backup"
    printf 'backup to remove\n' > "$backup/uninstall-fixture"
    install -d -m 0755 -- "$dropin"
    printf '[Service]\nEnvironment=FORMAWATCH_UNINSTALL_FIXTURE=1\n' > "$dropin/99-uninstall-fixture.conf"
    systemctl daemon-reload
    expect_failure "${uninstall[@]}"
    expect_failure "${uninstall[@]}" --yes --database "$control/unrelated.txt"
    assert_eq active "$(systemctl is-active "$unit")"
    assert_eq 5 "$(sql -readonly 'SELECT count(*) FROM rules')"

    mount_source="$work/uninstall-mount-source"
    mount_target=/var/lib/formawatch/uninstall-mount
    mkdir -- "$mount_source" "$mount_target"
    printf 'keep\n' > "$mount_source/unrelated.txt"
    mount --bind "$mount_source" "$mount_target"
    expect_failure "${uninstall[@]}" --yes
    assert_eq keep "$(< "$mount_source/unrelated.txt")"
    umount "$mount_target"

    systemctl stop "$unit"
    (
        exec 7<"$db.lock"
        flock -n 7
        expect_failure "${uninstall[@]}" --yes
    )
    [[ -f $db && -f $conf/formawatch.toml ]] || fail 'uninstall deleted files while another process held the database lock'
    systemctl start "$unit"
    "${uninstall[@]}" --yes
    for path in "$installed" "$ctl" "$conf" "$backup" /var/lib/formawatch "$db" "$db-wal" "$db-shm" "$db-journal" \
        "$db.lock" "$db.runtime.json" "$dropin" "/etc/systemd/system/$unit" "/etc/systemd/system/multi-user.target.wants/$unit" \
        /etc/sysusers.d/formawatch.conf /run/formawatch-install.lock; do
        [[ ! -e "$path" && ! -L "$path" ]] || fail "uninstall left $path"
    done
    if systemctl is-active --quiet "$unit" || getent passwd formawatch || getent group formawatch; then
        fail 'uninstall left the service or its account'
    fi
    assert_eq keep "$(< "$control/unrelated.txt")"
    "${uninstall[@]}" --yes

    printf '\nUninstall a partial installation with unreadable configuration and an explicit database path\n'
    install -m 0644 -- "$candidate/deploy/formawatch.sysusers.conf" /etc/sysusers.d/formawatch.conf
    systemd-sysusers /etc/sysusers.d/formawatch.conf
    install -m 0755 -- "$candidate/formawatch" "$installed"
    install -d -m 0750 -g formawatch -- "$conf"
    install -d -m 0700 -- "$conf/credentials"
    printf 'invalid configuration\n' > "$conf/formawatch.toml"
    # Invalid credential permissions must not prevent an explicit uninstall.
    for path in "$conf/credentials/"{telegram_token,telegram_chat_id}; do
        printf 'fixture\n' > "$path"
        chmod 0644 -- "$path"
    done
    chown formawatch:formawatch -- "$control"
    runuser -u formawatch -- bash -c 'umask 077; printf "broken database\n" > "$1"' bash "$db"
    expect_failure "${uninstall[@]}" --yes
    [[ -f $db && -f $installed ]] || fail 'uninstall guessed the database path from invalid data'
    "${uninstall[@]}" --yes --database "$db"
    [[ ! -e $db && ! -e $conf && ! -e $installed ]] || fail 'explicit uninstall left an incomplete installation'
    assert_eq keep "$(< "$control/unrelated.txt")"
    printf '\nExercise first-run setup with a pseudo-terminal and loopback Telegram.\n'
    export SSL_CERT_FILE="$work/fixture.crt" NO_PROXY=api.telegram.org
    export candidate archive checksums
    wizard_input() {
        printf '%s\n' y bad 42 y y 987654321:offline_acceptance_fixture 42 y y switch all online 60s 1h 90 Asia/Taipei n n y "$1"
    }
    setup='bash "$candidate/deploy/install.sh" setup --archive "$archive" --checksums "$checksums"'
    if wizard_input n | script -qec "$setup" -E never /dev/null; then fail 'accepted cancellation'; fi
    [[ ! -e $installed && ! -e $conf && ! -e $ctl ]] || fail 'cancelled setup wrote installation files'
    wizard_input y | script -qec "$setup" -E never "$work/wizard.log"
    if grep -q offline_acceptance_fixture "$work/wizard.log"; then fail 'credential in wizard output'; fi
    assert_eq enabled "$(systemctl is-enabled "$unit")"
    assert_eq active "$(systemctl is-active "$unit")"
    assert_eq 0 "$(sqlite3 -readonly /var/lib/formawatch/formawatch.db 'SELECT count(*) FROM rules')"
    grep -Fxq 'crossplay = false' "$conf/formawatch.toml"
    grep -Fxq 'default_timezone = "Asia/Taipei"' "$conf/formawatch.toml"
    grep -Fxq 'allowed_user_ids = [42]' "$conf/formawatch.toml"
    export EDITOR="$work/edit-config"
    cat > "$EDITOR" <<'EDITOR'
#!/bin/bash
sed -i 's/interval = "60s"/interval = "90s"/' "$1"
EDITOR
    chmod 0755 "$EDITOR"
    printf 'y\n' | script -qec '/usr/local/bin/formawatchctl configure' -E never /dev/null
    grep -Fxq 'interval = "90s"' "$conf/formawatch.toml"
    grep -Fxq 'interval = "60s"' "$backup"/config-*
    "$ctl" stop
    "$ctl" start
    "$ctl" uninstall --yes
    [[ ! -e $ctl && ! -e $conf ]] || fail 'management uninstall incomplete'
    printf '\nPASS first installation, repeated install, digest delivery and uninstall on %s.\n' "$(uname -m)"
    exit 0
fi

printf '\nPrepare pinned %s Schema %s rollback state\n' "$baseline_tag" "$old_schema"
systemctl enable "$unit"
wait_for 20 old_schema_ready
destination=$(printf '%s' '987654321:42' | sha256sum)
sed "s/DESTINATION_HASH/${destination%% *}/" "$fixture_dir/schema4-fixture.sql" | sqlite3 -bail "$db"
if (( old_schema >= 5 )); then
    sed "s/DESTINATION_HASH/${destination%% *}/" "$fixture_dir/schema5-fixture.sql" | sqlite3 -bail "$db"
fi
if (( old_schema >= 6 )); then
    sqlite3 -bail "$db" < "$fixture_dir/schema6-fixture.sql"
fi
fixture_digest() {
    sqlite3 -readonly -bail -quote "$1" "
        SELECT series,collected_at,price,listings,observation_source FROM price_samples WHERE api_version='fixture-v060' ORDER BY series,collected_at;
        SELECT id,position_key,item,kind,quantity,platinum,traded_at,revision,voided FROM trades WHERE id LIKE 'scale-trade-%' ORDER BY seq;
        SELECT c.* FROM trade_corrections c JOIN trades t ON t.seq=c.trade_seq WHERE t.id='scale-trade-00000' ORDER BY c.revision;
        SELECT cadence,zone,minute,pool,enabled,revision FROM digest_preferences WHERE bot='987654321' AND user_id=42;
        SELECT period,preference_revision,state,attempts,message_id FROM digest_deliveries WHERE period='fixture-v060';
        SELECT id,config,active,revision FROM rules WHERE id LIKE 'scale-%' ORDER BY id;
    " | sha256sum
}
existing_trades=0
existing_digests=0
if (( old_schema >= 7 )); then
    existing_trades=10000
    existing_digests=1
    # Seed the large historical write offline. The independent WAL-liveness
    # stage below still writes on the running database immediately before upgrade.
    systemctl stop "$unit"
    sqlite3 -bail "$db" < "$fixture_dir/schema7-fixture.sql"
    schema7_digest=$(fixture_digest "$db")
    systemctl start "$unit"
fi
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
    if (( old_schema >= 5 )); then
        assert_eq 3 "$(sql -readonly "SELECT count(*) FROM rules WHERE active=0 AND
            ((id='new-high' AND revision=7 AND json_extract(config,'$.Mode')='new_high')
            OR (id='rolling-low' AND revision=8 AND json_extract(config,'$.Mode')='rolling_low')
            OR (id='smart-low' AND revision=9 AND json_extract(config,'$.Mode')='smart_low'))")"
        assert_eq '70|85.0' "$(sql -readonly "SELECT current_price,baseline FROM strategy_state WHERE rule_id='new-high'")"
        assert_eq '37|41.0|38|43200000|1' "$(sql -readonly "SELECT current_price,baseline,sample_count,covered_ms,sufficient FROM strategy_state WHERE rule_id='rolling-low'")"
        assert_eq '35|50.0|35|52|86400000|1' "$(sql -readonly "SELECT current_price,baseline,anomaly_price,sample_count,covered_ms,sufficient FROM strategy_state WHERE rule_id='smart-low'")"
        assert_eq '4|206|11' "$(sql -readonly "SELECT count(*),sum(price),sum(listings) FROM price_samples WHERE api_version='fixture-v040'")"
        assert_eq '85|80.0|higher_bid|sent|sent|1|19001' "$(sql -readonly "SELECT e.price,e.baseline,e.reason,e.delivery_status,n.state,n.attempts,n.message_id
            FROM price_events e JOIN notifications n ON n.price_event_id=e.id WHERE e.summary='fixture-high-event'")"
        assert_eq '35|50.0|41|queued|queued|1' "$(sql -readonly "SELECT e.price,e.baseline,json_extract(e.statistics,'$.P10'),e.delivery_status,n.state,n.attempts
            FROM price_events e JOIN notifications n ON n.price_event_id=e.id WHERE e.summary='fixture-smart-event'")"
        assert_eq '7242' "$(sql -readonly "SELECT next_id FROM bot_offsets WHERE bot='987654321'")"
        assert_eq 'rolling guard|Rolling Guard' "$(sql -readonly "SELECT entry,body FROM bot_collections WHERE user_id=42 AND kind='search'")"
        if (( $(sql -readonly 'PRAGMA user_version') >= 6 )); then
            assert_eq 4 "$(sql -readonly "SELECT count(*) FROM price_samples WHERE api_version='fixture-v040' AND observation_source='legacy'")"
        fi
    fi
    if (( old_schema >= 6 )); then
        assert_eq 'hybrid|2' "$(sql -readonly "SELECT json_extract(config,'$.Execution'),json_extract(config,'$.Priority') FROM rules WHERE id='new-high'")"
        assert_eq 'realtime|3600000' "$(sql -readonly "SELECT event_source,event_at-scheduled_at FROM rule_observations WHERE rule_id='new-high'")"
        assert_eq 'manual:53:2,realtime:40:1,reconciliation:42:2,scheduled:51:3' \
            "$(sql -readonly "SELECT group_concat(source_value) FROM (SELECT observation_source || ':' || price || ':' || listings AS source_value FROM price_samples WHERE api_version='fixture-v055' ORDER BY observation_source)")"
        assert_eq 'realtime|realtime' "$(sql -readonly "SELECT e.observation_source,n.observation_source FROM low_price_events e JOIN notifications n ON n.low_event_id=e.id WHERE n.text='fixture-sent'")"
        assert_eq 'reconciliation|reconciliation' "$(sql -readonly "SELECT e.observation_source,n.observation_source FROM price_events e JOIN notifications n ON n.price_event_id=e.id WHERE e.summary='fixture-high-event'")"
    fi
    if (( old_schema >= 7 )); then
        assert_eq "$schema7_digest" "$(fixture_digest "$db")"
        assert_eq '10000|100|10000|14000|34000|0' "$(sql -readonly "SELECT count(*),count(DISTINCT position_key),
            sum(CASE WHEN kind IN ('buy','opening') THEN quantity ELSE 0 END),
            sum(CASE WHEN kind='buy' THEN platinum ELSE 0 END),
            sum(CASE WHEN kind='sell' THEN platinum ELSE 0 END),
            sum(CASE WHEN kind IN ('buy','opening') THEN quantity ELSE -quantity END)
            FROM trades WHERE id LIKE 'scale-trade-%'")"
        assert_eq 103680 "$(sql -readonly "SELECT count(*) FROM price_samples WHERE api_version='fixture-v060'")"
    fi
    assert_eq 1 "$(sql -readonly "SELECT value FROM service_state WHERE key='rules_bootstrapped'")"
    assert_eq ok "$(sql -readonly 'PRAGMA integrity_check')"
    assert_eq '' "$(sql -readonly 'PRAGMA foreign_key_check')"
    [[ ! -s $work/sent ]] || fail 'unexpected Telegram send'
}

target_info=$(env -u CREDENTIALS_DIRECTORY \
    FORMAWATCH_TELEGRAM_TOKEN_FILE="$conf/credentials/telegram_token" \
    FORMAWATCH_TELEGRAM_CHAT_ID_FILE="$conf/credentials/telegram_chat_id" \
    "$candidate/formawatch" preflight --config "$conf/formawatch.toml")
target_schema=$(awk -F= '$1 == "target_schema" { print $2 }' <<< "$target_info")
[[ $target_schema =~ ^[0-9]+$ && $target_schema -ge $old_schema ]] || fail 'target cannot open the baseline schema'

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

if (( target_schema > old_schema )); then
    printf '\nC. A post-preflight migration failure rolls back to Schema %s\n' "$old_schema"
    collision=price_samples
    if (( old_schema >= 5 )); then collision=rule_observations; fi
    if (( old_schema >= 6 )); then collision=trades; fi
    printf '%s\n' "$collision" > "$control/break-migration"
    chmod 0644 -- "$control/break-migration"
    expect_failure "${upgrade[@]}"
    old_healthy
    assert_eq "$collision" "$(sql -readonly "SELECT name FROM sqlite_schema WHERE name='$collision'")"
    journalctl -u "$unit" --no-pager -o cat > "$work/migration-journal.log"
    grep -Fq "$collision already exists" "$work/migration-journal.log" || fail 'the new daemon did not reach the injected migration collision'
    sql "DROP TABLE $collision"
    check_fixture
fi

printf '\nD. A start failure after migration and READY restores the old release\n'
# Keep each injected failure independent of previous systemd start attempts.
systemctl reset-failed "$unit"
touch "$control/break-start"
expect_failure "${upgrade[@]}"
assert_eq "$target_schema" "$(< "$control/failed-start-schema")"
old_healthy
check_fixture

queue_trade_command() {
    mkdir -- "$work/trade-fixture"
    cat > "$work/trade-fixture/updates.new" <<'EOF'
[{"update_id":7242,"message":{"message_id":19999,"from":{"id":42},"chat":{"id":42,"type":"private"},"text":"/trade buy rolling_guard 2 41"}}]
EOF
    mv -- "$work/trade-fixture/updates.new" "$work/trade-fixture/updates.json"
}

interrupt_upgrade() {
    local point=$1 schema=$2
    systemctl reset-failed "$unit"
    touch "$control/hold-$point"
    if [[ $point == post ]]; then touch "$control/enable-realtime"; fi
    setsid "${upgrade[@]}" >> "$work/interruption.log" 2>&1 &
    upgrade_pid=$!
    wait_for 70 test -f "$control/held-$point"
    assert_eq "$new_version" "$("$installed" version)"
    assert_eq "$schema" "$(sql -readonly 'PRAGMA user_version')"
    [[ -s $backup/active && -f $conf/.upgrade-maintenance ]] || fail 'upgrade journal or gate missing'
    if [[ $point == post ]]; then
        assert_eq "local=ready version=$target_version schema=$target_schema external=pending" \
            "$(systemctl show "$unit" -p StatusText --value)"
        grep -Fxq '[realtime]' "$conf/formawatch.toml" || fail 'realtime was disabled during gate test'
        assert_eq hybrid "$(sql -readonly "SELECT json_extract(config,'$.Execution') FROM rules WHERE id='threshold'")"
        enable_due_digest
        queue_trade_command
        sleep 2
        [[ ! -e $work/websocket-requests ]] || fail 'WebSocket handshake escaped the maintenance gate'
        assert_eq 'queued|0|1' "$(sql -readonly "SELECT state,next_attempt,attempts FROM notifications WHERE text='fixture-pending'")"
        assert_eq "$existing_trades" "$(sql -readonly 'SELECT count(*) FROM trades')"
        assert_eq "$existing_digests" "$(sql -readonly 'SELECT count(*) FROM digest_deliveries')"
        [[ ! -s $work/sent ]] || fail 'Telegram notification escaped the maintenance gate'
        assert_eq "$(< "$control/held-post-requests")" "$(stat -c %s "$work/requests")"
        mv -- "$work/trade-fixture" "$work/held-trade-fixture"
    fi
    kill -KILL -- "-$upgrade_pid"
    wait "$upgrade_pid" 2>/dev/null || true
    upgrade_pid=
    expect_failure "${preflight[@]}"
    bash "$candidate/deploy/install.sh" recover
    old_healthy
    check_fixture
    sha256sum -c -- "$work/config.sha256"
}

printf '\nE. SIGKILL after replacing the binary, before migration\n'
interrupt_upgrade pre "$old_schema"
printf '\nE. SIGKILL after migration and READY, before committing the upgrade\n'
interrupt_upgrade post "$target_schema"

printf '\nA/F/G/I. Upgrade actual %s with uncheckpointed WAL, custom configuration and offline APIs\n' "$baseline_tag"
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
assert_eq 0 "$(sql -readonly 'SELECT count(*) FROM digest_preferences WHERE enabled=1')"
check_fixture
sha256sum -c -- "$work/config.sha256"
stat -c '%a %u %g %n' -- "$conf/formawatch.toml" "$conf/credentials" "$conf/credentials/"* | diff - "$work/config.permissions"
assert_eq 1 "$(getent passwd formawatch | wc -l | tr -d ' ')"

cmp "$ctl" "$candidate/deploy/install.sh"
committed_manifest=$(grep -l -x 'status=committed' "$backup"/*/manifest)
[[ $committed_manifest == "$backup/"* && -f $committed_manifest ]] || fail 'expected one committed upgrade backup'
upgrade_backup=${committed_manifest%/manifest}/database
assert_eq "$(sed -n 's/^backup_time=//p' "$committed_manifest")" "$(runuser -u formawatch -- cat "$conf/.backup-status")"
assert_eq 700 "$(stat -c %a "$backup")"
assert_eq "$old_schema" "$(sqlite3 -readonly -bail "$upgrade_backup" 'PRAGMA user_version')"
assert_eq 804 "$(sqlite3 -readonly -bail "$upgrade_backup" "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
if (( old_schema >= 7 )); then
    assert_eq "$schema7_digest" "$(fixture_digest "$upgrade_backup")"
fi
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
wait_for 15 has_health 'websocket=Disabled'
[[ ! -e $work/websocket-requests ]] || fail 'legacy TOML opened a WebSocket connection'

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

if (( old_schema >= 7 )); then
    printf 'Large fixture DB backup: %s bytes\n' "$(stat -c %s "$upgrade_backup")"
    python3 - "$upgrade_backup" "$db" <<'PY_FIFO'
from collections import defaultdict, deque
from contextlib import closing
from pathlib import Path
import sqlite3
import sys

def validate(path):
    lots = defaultdict(deque)
    pnl, cost_allocated, known_sales, unknown_sales = 0, 0, 0, 0
    with closing(sqlite3.connect(Path(path).resolve().as_uri() + "?mode=ro", uri=True)) as db:
        rows = db.execute("""
            SELECT position_key,kind,quantity,platinum FROM trades
            WHERE id LIKE 'scale-trade-%' AND voided=0 ORDER BY traded_at,seq
        """)
        for position, kind, quantity, platinum in rows:
            queue = lots[position]
            if kind in ("buy", "opening"):
                queue.append([quantity, platinum, 0])
                continue
            known, unknown = 0, 0
            while quantity:
                size, basis, consumed = queue[0]
                part = min(quantity, size - consumed)
                if basis is None:
                    unknown += part
                else:
                    known += basis * (consumed + part) // size - basis * consumed // size
                consumed += part
                quantity -= part
                if consumed == size:
                    queue.popleft()
                else:
                    queue[0][2] = consumed
            cost_allocated += known
            if kind == "sell":
                if unknown:
                    unknown_sales += 1
                else:
                    known_sales += 1
                    pnl += platinum - known
    assert len(lots) == 100 and not any(lots.values())
    assert (pnl, cost_allocated, known_sales, unknown_sales) == (16000, 14000, 2000, 2000)
    return pnl, cost_allocated, known_sales, unknown_sales

before, after = map(validate, sys.argv[1:])
assert before == after
print(f"FIFO fixtures before and after: PnL {after[0]}, assigned cost {after[1]}, known/unknown sales {after[2]}/{after[3]}")
PY_FIFO
fi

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
if (( old_schema >= 6 )); then
    printf '\nReject old trade entry and preserve the legacy ledger through rollback\n'
    queue_trade_command
    views="$work/trade-fixture/views.jsonl"
    wait_for 25 test -s "$views"
    trade_processed() {
        [[ $(sql -readonly "SELECT next_id || ':' || (SELECT count(*) FROM bot_replies WHERE bot='987654321' AND update_id=7242) FROM bot_offsets WHERE bot='987654321'") == 7243:0 ]]
    }
    wait_for 25 trade_processed
    assert_eq "$existing_trades" "$(sql -readonly 'SELECT count(*) FROM trades')"
    # Insert a legacy-format record to verify that the rollback snapshot still
    # preserves ledger data added to the upgraded database.
    sql "INSERT INTO trades(id,bot,user_id,position_key,item,kind,quantity,platinum,traded_at,recorded_at)
        VALUES('acceptance-trade','987654321',42,
            json_object('ItemID','acceptance-item','Slug','','Rank',0,'Charges',NULL,'AmberStars',NULL,'CyanStars',NULL,'Subtype',''),
            json_object('ItemID','acceptance-item','Slug','rolling_guard','Rank',0),
            'buy',2,41,1,1)"
    trade_query="SELECT bot,user_id,kind,quantity,platinum,voided,json_extract(item,'$.ItemID'),json_extract(item,'$.Rank') FROM trades WHERE id='acceptance-trade'"
    assert_eq '987654321|42|buy|2|41|0|acceptance-item|0' "$(sql -readonly "$trade_query")"
    mv -- "$work/trade-fixture" "$work/completed-trade-fixture"
fi
expect_failure bash "$candidate/deploy/install.sh" rollback </dev/null
assert_eq "$new_version" "$("$installed" version)"
bash "$candidate/deploy/install.sh" rollback --yes 2> "$work/rollback-warning.log" || {
    cat "$work/rollback-warning.log" >&2
    fail 'manual rollback failed'
}
grep -Fq 'Trade records added since the upgrade will be kept' "$work/rollback-warning.log"
[[ ! -e $conf/.backup-status ]] || fail 'committed rollback retained the backup timestamp'
old_healthy
assert_eq 804 "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-final-wal-commit'")"
assert_eq '' "$(sql -readonly "SELECT value FROM service_state WHERE key='fixture-after-upgrade'")"
manual_manifest=$(grep -l -x 'operation=manual-rollback' "$backup"/*/manifest)
manual_backup=${manual_manifest%/manifest}/database
cmp "$candidate/deploy/install.sh" "${manual_manifest%/manifest}/ctl"
[[ ! -e $ctl ]] || fail 'rollback to a legacy installation left the management CLI'
assert_eq "$target_schema" "$(sqlite3 -readonly -bail "$manual_backup" 'PRAGMA user_version')"
assert_eq ok "$(sqlite3 -readonly -bail "$manual_backup" 'PRAGMA integrity_check')"
assert_eq 940 "$(sqlite3 -readonly -bail "$manual_backup" "SELECT value FROM service_state WHERE key='fixture-after-upgrade'")"
if (( old_schema >= 6 )); then
    assert_eq '987654321|42|buy|2|41|0|acceptance-item|0' "$(sqlite3 -readonly -bail "$manual_backup" "$trade_query")"
    if (( old_schema >= 7 )); then
        assert_eq '' "$(sql -readonly "$trade_query")"
        assert_eq "$schema7_digest" "$(fixture_digest "$manual_backup")"
    else
        assert_eq 0 "$(sql -readonly "SELECT count(*) FROM sqlite_schema WHERE name='trades'")"
    fi
fi
check_fixture
sha256sum -c -- "$work/config.sha256"

printf '\nC. An unavailable WebSocket during upgrade does not roll back the target\n'
if [[ -f $legacy_dropin ]]; then
    mv -- "$legacy_dropin" "$work/"
    systemctl daemon-reload
fi
touch "$control/enable-realtime"
systemctl reset-failed "$unit"
"${upgrade[@]}"
wait_for 30 grep -Fxq 'wfm handshake' "$work/websocket-requests"
if grep -Fxq 'invalid handshake' "$work/websocket-requests"; then fail 'unexpected WebSocket handshake'; fi
realtime_pid=$(systemctl show "$unit" -p MainPID --value)
orders_before=$(wc -l < "$work/order-requests")
realtime_degraded() {
    local status
    status=$(systemctl show "$unit" -p StatusText --value)
    [[ $status == *"database=ok market=ok telegram=ok"* &&
        $status =~ websocket=(Degraded|Reconnecting|Blocked) ]]
}
rest_continues() { (( $(wc -l < "$work/order-requests") > orders_before )); }
wait_for 45 realtime_degraded
wait_for 60 rest_continues
assert_eq "$realtime_pid" "$(systemctl show "$unit" -p MainPID --value)"
assert_eq "$new_version" "$("$installed" version)"
assert_eq "$target_schema" "$(sql -readonly 'PRAGMA user_version')"
[[ ! -e $backup/active && ! -e $conf/.upgrade-maintenance ]] || fail 'WebSocket failure reopened upgrade transaction'
if [[ -f $work/${legacy_dropin##*/} ]]; then
    mv -- "$work/${legacy_dropin##*/}" "$legacy_dropin"
    systemctl daemon-reload
fi
bash "$candidate/deploy/install.sh" rollback --yes
old_healthy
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
assert_eq "$old_schema" "$(sql -readonly 'PRAGMA user_version')"
assert_eq inactive "$(systemctl show "$unit" -p ActiveState --value)"
assert_eq disabled "$(systemctl show "$unit" -p UnitFileState --value)"
check_fixture
printf '\nPASS A–J and inactive/disabled preservation. Diagnostics remain in the disposable VM.\n'
