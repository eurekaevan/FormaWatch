#!/usr/bin/env bash
# FormaWatch systemd installer and management CLI
set -euo pipefail
shopt -s inherit_errexit
umask 077
export PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin LC_ALL=C

fail() { printf '%s\n' "$*" >&2; exit 1; }
usage() {
    cat <<'USAGE'
Usage:
  sudo bash install.sh [--version vX.Y.Z]
  sudo bash install.sh setup --archive FILE --checksums FILE
  sudo bash deploy/install.sh wizard
  sudo formawatchctl [status|logs|start|stop|restart|doctor|configure|backup|backups|check-update]
  sudo formawatchctl {upgrade|preflight} [--version vX.Y.Z | --archive FILE --checksums FILE]
  sudo formawatchctl {recover|rollback --yes|uninstall --yes}
  sudo bash deploy/install.sh [initial-config.toml]
  sudo bash deploy/install.sh {upgrade|preflight} --archive FILE --checksums FILE [--health-timeout SECONDS] [--keep-backups COUNT]
  sudo bash deploy/install.sh recover [--health-timeout SECONDS]
  sudo bash deploy/install.sh rollback --yes [--health-timeout SECONDS]
  sudo bash deploy/install.sh uninstall --yes [--database FILE]
USAGE
}

deploy_dir=$(cd -- "$(dirname -- "${BASH_SOURCE[0]}")" && pwd)
bin=/usr/local/bin/formawatch
ctl=/usr/local/bin/formawatchctl
download= wizard_dir= tag=
conf_dir=/etc/formawatch
conf="$conf_dir/formawatch.toml"
credentials="$conf_dir/credentials"
marker="$conf_dir/.upgrade-maintenance"
unit=formawatch.service
unit_file="/etc/systemd/system/$unit"
guard_dir="$unit_file.d"
guard="$guard_dir/90-formawatch-upgrade-guard.conf"
guard_contents=$'[Unit]\n'"ConditionPathExists=!$marker"
sysusers=/etc/sysusers.d/formawatch.conf
backups=/var/backups/formawatch
state_dir=/var/lib/formawatch
active="$backups/active"
latest="$backups/latest"
backup_status="$conf_dir/.backup-status"
lock=/run/formawatch-install.lock
timeout=90
keep=3
stage=
auto_recover=
started=$SECONDS

# Check all path components before any writes by root. State directories may be
# owned by the dedicated service user, system and backup paths must be root-owned.
safe_dir() {
    local path=$1 allowed=${2:-0} uid mode
    while [[ $path != / ]]; do
        [[ $path == /* && -d $path && ! -L $path ]] || fail "Unsafe directory: $path"
        read -r uid mode < <(stat -c '%u %a' -- "$path")
        (( (uid == 0 || uid == allowed) && (8#$mode & 0022) == 0 )) ||
            fail "Unsafe directory ownership or permissions: $path"
        path=${path%/*}
        path=${path:-/}
    done
}

safe_file() {
    local path=$1 expected_owner=$2 forbidden=$3 uid mode links
    [[ -f $path && ! -L $path ]] || fail "Expected a regular file: $path"
    read -r uid mode links < <(stat -c '%u %a %h' -- "$path")
    (( uid == expected_owner && links == 1 && (8#$mode & forbidden) == 0 )) ||
        fail "Unsafe file ownership, permissions or link count: $path"
}

exists() { [[ -e $1 || -L $1 ]]; }
check_optional() { if exists "$1"; then safe_file "$@"; fi; }
property() { systemctl show --value -p "$1" "$unit"; }
sha() { local result; result=$(sha256sum < "$1"); printf '%s\n' "${result%% *}"; }
stable_version='(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)'
get_version() {
    local output
    output=$("$1" version)
    [[ $output =~ ^FormaWatch\ ($stable_version)\ .+\ target=linux/"$arch"$ ]] ||
        fail "Unsupported build version or target: $1"
    printf '%s\n' "${BASH_REMATCH[1]}"
}

# Rename from a temporary file on the destination filesystem and flush before
# advancing the durable manifest. Keep owner/mode when restoring a saved file.
atomic_copy() {
    local tmp
    tmp=$(mktemp -- "$2.XXXXXXXX") || return 1
    if ! { cp --preserve=mode,ownership,timestamps -- "$1" "$tmp" && sync -- "$tmp" && mv -fT -- "$tmp" "$2"; }; then
        rm -f -- "$tmp"
        return 1
    fi
    sync -f -- "${2%/*}"
}

atomic_text() {
    local tmp
    tmp=$(mktemp -- "$1.XXXXXXXX") || return 1
    if ! { printf '%s\n' "$2" > "$tmp" && chmod "${3:-0600}" -- "$tmp" && sync -- "$tmp" && mv -fT -- "$tmp" "$1"; }; then
        rm -f -- "$tmp"
        return 1
    fi
    sync -f -- "${1%/*}"
}

remove_durable() { rm -f -- "$1" && sync -f -- "${1%/*}"; }

# The old binary has no maintenance flag. Across a reboot or SIGKILL, this
# condition prevents systemd from auto-starting a partially replaced pair.
hold_systemd_start() {
    safe_dir "${guard_dir%/*}"
    if ! exists "$guard_dir"; then install -d -m 0755 -- "$guard_dir"; fi
    safe_dir "$guard_dir"
    if exists "$guard"; then
        safe_file "$guard" 0 0022
        [[ $(cat -- "$guard") == "$guard_contents" ]] || fail "Unexpected upgrade guard contents: $guard"
    else
        atomic_text "$guard" "$guard_contents" 0644
    fi
    systemctl daemon-reload
}

release_systemd_start() {
    if exists "$guard"; then
        safe_dir "$guard_dir"
        safe_file "$guard" 0 0022
        [[ $(cat -- "$guard") == "$guard_contents" ]] || fail "Unexpected upgrade guard contents: $guard"
        remove_durable "$guard"
    fi
    systemctl daemon-reload
}

# The manifest is data, never sourced as shell code.
field() {
    local result
    result=$(awk -v key="$2" 'index($0,key "=")==1 {print substr($0,length(key)+2); found++} END {if(found!=1) exit 1}' "$1") ||
        fail "Expected exactly one $2 in $1"
    [[ -n $result ]] || fail "Missing $2 in $1"
    printf '%s\n' "$result"
}
phase() {
    local manifest="$1/manifest" content
    content=$(sed '/^status=/d' -- "$manifest")
    atomic_text "$manifest" "$content"$'\n'"status=$2"
}

id_pattern='^fw-[0-9]{14}-[A-Za-z0-9]{8}$'
transaction_at() {
    local id=
    safe_file "$1" 0 0077
    read -r id < "$1" || [[ -n $id ]] || fail "Empty backup pointer: $1"
    [[ $id =~ $id_pattern ]] || fail "Invalid backup pointer: $1"
    safe_dir "$backups/$id"
    safe_file "$backups/$id/manifest" 0 0077
    [[ $(field "$backups/$id/manifest" backup_id) == "$id" ]] || fail "Backup ID differs from manifest"
    printf '%s\n' "$backups/$id"
}

run_service() { runuser -u formawatch -- "$@" 8>&- 9>&-; }

check_database_path() {
    local resolved
    [[ $db == /* && $db != *[[:cntrl:]]* ]] || fail 'Invalid database path.'
    resolved=$(realpath -e -- "$db")
    [[ $resolved == "$db" ]] || fail "Database path must be canonical and cannot contain symlinks: $db"
    safe_dir "${db%/*}" "$service_uid"
    safe_file "$db" "$service_uid" 0077
    check_optional "$db.lock" "$service_uid" 0077
    check_optional "$db-wal" "$service_uid" 0077
    check_optional "$db-shm" "$service_uid" 0077
    run_service test -r "$conf" || fail "Service user cannot read config: $conf"
    run_service test -w "$db" || fail "Service user cannot write database: $db"
    run_service test -w "${db%/*}" || fail "Service user cannot write database directory: ${db%/*}"
}

check_database_dir() {
    local resolved_dir
    [[ $db == /* && $db != *[[:cntrl:]]* ]] || fail 'Invalid database path.'
    resolved_dir=$(realpath -e -- "${db%/*}")
    [[ $resolved_dir == "${db%/*}" ]] || fail "Database directory must be canonical and cannot contain symlinks: ${db%/*}"
    safe_dir "${db%/*}" "$service_uid"
    check_optional "$db" "$service_uid" 0077
    check_optional "$db.lock" "$service_uid" 0077
    check_optional "$db-wal" "$service_uid" 0077
    check_optional "$db-shm" "$service_uid" 0077
    run_service test -r "$conf" || fail "Service user cannot read config: $conf"
    run_service test -w "${db%/*}" || fail "Service user cannot write database directory: ${db%/*}"
}

# Match FLOCK holders by inode in /proc/locks, then confirm the exact open file
# via -ef and fdinfo so Btrfs subvolumes and overlayfs (where st_dev != s_dev) work.
lock_owner() {
    local inode p fd
    [[ -f $db.lock ]] || return 0
    inode=$(stat -c '%i' -- "$db.lock")
    while IFS= read -r p; do
        [[ $p =~ ^[1-9][0-9]*$ && -d /proc/$p/fd ]] || continue
        for fd in /proc/"$p"/fd/*; do
            [[ $fd -ef $db.lock ]] || continue
            if grep -qE '^lock:[[:space:]]+[0-9]+:[[:space:]]+FLOCK[[:space:]]+' "/proc/$p/fdinfo/${fd##*/}" 2>/dev/null; then
                printf '%s\n' "$p"
                break
            fi
        done
    done < <(awk -v ino=":$inode" '$2=="FLOCK" && substr($6, length($6)-length(ino)+1)==ino {print $5}' /proc/locks | sort -u)
}

lock_writer() {
    local allow_missing=${1:-0}
    if (( allow_missing )); then check_database_dir; else check_database_path; fi
    if ! exists "$db.lock"; then
        run_service bash -c 'set -o noclobber; umask 077; : > "$1"' bash "$db.lock"
    fi
    acquire_writer_lock
}

acquire_writer_lock() {
    safe_file "$db.lock" "$service_uid" 0077
    exec 8<"$db.lock"
    flock -n 8 || fail "Another writer holds $db.lock"
    [[ "$db.lock" -ef /proc/self/fd/8 && ! -L $db.lock ]] ||
        fail 'The database writer lock path changed while acquiring it.'
}

uninstall() {
    local account= group= uid= gid= home= shell= group_id= members= discovered= path= db_dir= load= mounts= mount=
    local -a dirs=() files=()
    for path in findmnt pgrep userdel groupdel; do
        command -v "$path" >/dev/null || fail "Required tool missing: $path"
    done
    if account=$(getent passwd formawatch); then
        grep -Fxq -- "$account" /etc/passwd || fail 'The FormaWatch account is not local.'
        IFS=: read -r _ _ uid gid _ home shell <<< "$account"
        [[ $uid =~ ^[1-9][0-9]*$ && $home == "$state_dir" && $shell == */nologin ]] ||
            fail 'The FormaWatch account does not match the dedicated system user.'
    fi
    if group=$(getent group formawatch); then
        grep -Fxq -- "$group" /etc/group || fail 'The FormaWatch group is not local.'
        IFS=: read -r _ _ group_id members <<< "$group"
        [[ $group_id =~ ^[1-9][0-9]*$ && ( -z $gid || $gid == "$group_id" ) &&
           ( -z $members || $members == formawatch ) ]] ||
            fail 'The FormaWatch group does not match the dedicated system group.'
        getent passwd | awk -F: -v gid="$group_id" '$4 == gid && $1 != "formawatch" { shared = 1 } END { exit shared }' ||
            fail 'Other users have the FormaWatch group as their primary group.'
    elif [[ -n $account ]]; then
        fail 'The dedicated FormaWatch group is missing.'
    fi
    service_uid=${uid:-0}

    for path in "$conf_dir" "$state_dir" "$backups" "$guard_dir"; do
        if ! exists "$path"; then continue; fi
        if [[ $path == "$state_dir" ]]; then safe_dir "$path" "$service_uid"; else safe_dir "$path"; fi
        dirs+=("$path")
    done
    for path in "$bin" "$ctl" "$unit_file" "$sysusers"; do
        if ! exists "$path"; then continue; fi
        safe_dir "${path%/*}"
        safe_file "$path" 0 0022
    done
    for path in "$ctl".???????? "$bin".???????? "$unit_file".???????? "$sysusers".????????; do
        if ! exists "$path"; then continue; fi
        [[ ${path##*.} =~ ^[[:alnum:]]{8}$ ]] || continue
        safe_dir "${path%/*}"
        safe_file "$path" 0 0022
        files+=("$path")
    done
    for path in "${bin%/*}"/.formawatch-{install,package}.????????; do
        if ! exists "$path"; then continue; fi
        [[ ${path##*.} =~ ^[[:alnum:]]{8}$ ]] || continue
        safe_dir "$path"
        dirs+=("$path")
    done
    mounts=$(findmnt --kernel --raw --noheadings --output TARGET)
    for path in "${dirs[@]}"; do
        while IFS= read -r mount; do
            [[ $mount != "$path" && $mount != "$path/"* ]] ||
                fail "Unmount $mount before removing $path."
        done <<< "$mounts"
    done

    if exists "$conf"; then
        safe_file "$conf" 0 0022
        if exists "$bin"; then
            if ! discovered=$("$bin" validate --config "$conf" --database-path 2>/dev/null); then
                # Older installed binaries can still identify a healthy database.
                if [[ -n $account && -f $credentials/telegram_token && -f $credentials/telegram_chat_id ]]; then
                    discovered=$({ credential_check && diagnose_preflight "$bin"; } >/dev/null 2>&1 &&
                        printf '%s\n' "$db") || discovered=
                else
                    discovered=
                fi
            fi
        fi
        [[ -n $discovered || -n $uninstall_db ]] ||
            fail 'Cannot determine database.path. Pass --database with the exact configured database file.'
    elif [[ -z $uninstall_db ]] && { exists "$bin" || exists "$unit_file"; }; then
        fail 'The configuration is missing. Pass --database with the exact database file.'
    fi
    [[ -z $discovered || -z $uninstall_db || $uninstall_db == "$discovered" ]] ||
        fail '--database differs from the configured database.path.'
    db=${discovered:-${uninstall_db:-$state_dir/formawatch.db}}
    [[ $db == /* && $db != *[[:cntrl:]]* && $(realpath -m -- "$db") == "$db" && $db != / ]] ||
        fail 'The database path must be a canonical absolute path without symlinks.'
    db_dir=$(dirname -- "$db")
    if exists "$db_dir"; then
        safe_dir "$db_dir" "$service_uid"
        for path in "$db" "$db-wal" "$db-shm" "$db-journal" "$db.lock" "$db.runtime.json" "$db".restore.????????; do
            if ! exists "$path"; then continue; fi
            if [[ $path == "$db".restore.* && ! ${path##*.} =~ ^[[:alnum:]]{8}$ ]]; then continue; fi
            [[ -n $account ]] || fail "Cannot verify database file ownership without the FormaWatch account: $path"
            safe_file "$path" "$service_uid" 0077
            if findmnt --mountpoint "$path" --noheadings >/dev/null; then
                fail "Unmount $path before deleting the database files."
            fi
            files+=("$path")
        done
    fi

    load=$(property LoadState)
    if [[ $load != not-found ]]; then
        check_service_identity
        stop_service
    fi
    if [[ -n $uid ]]; then
        if pgrep -u "$uid" >/dev/null; then
            fail 'Processes still run as formawatch. Stop them before uninstalling.'
        else
            [[ $? == 1 ]] || fail 'Unable to check for remaining FormaWatch processes.'
        fi
    fi
    if exists "$db.lock"; then acquire_writer_lock; fi
    if [[ $load != not-found ]]; then systemctl disable "$unit"; fi

    printf 'Removing the FormaWatch systemd installation and database %s.\n' "$db"
    rm -f -- "${files[@]}"
    rm -f -- "$bin" "$ctl" "$unit_file" "$sysusers"
    rm -rf --one-file-system -- "${dirs[@]}"
    systemctl daemon-reload
    if [[ -n $account ]]; then userdel formawatch; fi
    if [[ -n $group ]] && getent group formawatch >/dev/null; then groupdel formawatch; fi
    # No installation work may follow unlinking the lock. Wait-free contenders
    # also verify that their locked file is still the current inode.
    rm -f -- "$lock"
    printf 'FormaWatch uninstalled.\n'
}

unlock_writer() { exec 8>&-; }

verify_package() {
    local name=${archive##*/} expected release_version elf
    [[ -f $archive && -f $checksums ]] || fail 'Both a local archive and its trusted checksum file are required.'
    [[ $name =~ ^formawatch_($stable_version)_linux_"${arch}"\.tar\.gz$ ]] ||
        fail "Expected a stable Linux $arch FormaWatch archive (formawatch_X.Y.Z_linux_$arch.tar.gz)."
    release_version=${BASH_REMATCH[1]}
    stage=$(mktemp -d -- "${bin%/*}/.formawatch-package.XXXXXXXX")
    cp -- "$archive" "$stage/archive.tar.gz"
    cp -- "$checksums" "$stage/checksums.txt"
    expected=$(awk -v name="$name" '
        NF==2 && ($2==name || $2=="*" name) && length($1)==64 && $1!~/[^0-9a-fA-F]/ {sum=tolower($1); n++}
        END {if(n!=1) exit 1; print sum}' "$stage/checksums.txt") ||
        fail "Expected exactly one trusted SHA256 entry for $name."
    [[ $(sha "$stage/archive.tar.gz") == "$expected" ]] || fail "SHA256 mismatch: $name"

    tar --quoting-style=escape -tzf "$stage/archive.tar.gz" > "$stage/names"
    tar --quoting-style=escape -tvzf "$stage/archive.tar.gz" > "$stage/types"
    awk '
        !/^([[:alnum:]_][[:alnum:]_.-]*\/)*[[:alnum:]_][[:alnum:]_.-]*\/?$/ || seen[$0]++ {exit 1}
    ' "$stage/names" || fail 'Archive contains an unsafe or duplicate path.'
    awk '$0 !~ /^[-d]/ {exit 1}' "$stage/types" || fail 'Archive contains a link or special file.'
    awk '
        $NF=="formawatch" || $NF=="deploy/install.sh" {if ($1!~/^-..x/) exit 1; executable++}
        END {if(executable!=2) exit 1}
    ' "$stage/types" || fail 'Archive binary or installer is not executable.'
    mkdir -- "$stage/deploy"
    local member
    for member in formawatch deploy/install.sh deploy/formawatch.toml "deploy/$unit" deploy/formawatch.sysusers.conf; do
        grep -Fxq -- "$member" "$stage/names" || fail "Missing archive file: $member"
        tar -xOzf "$stage/archive.tar.gz" -- "$member" > "$stage/$member"
        [[ -s $stage/$member ]] || fail "Empty archive file: $member"
    done
    chmod 0755 -- "$stage" "$stage/formawatch"
    chmod 0644 -- "$stage/deploy/$unit" "$stage/deploy/formawatch.sysusers.conf"
    # Check ELF class/endianness and machine before executing the candidate at all.
    elf=$(od -An -tx1 -N20 "$stage/formawatch" | tr -d ' \n')
    [[ $elf == 7f454c460201*"$machine" ]] || fail "Candidate is not a native ELF for Linux/$arch."
    target_version=$(get_version "$stage/formawatch")
    [[ $target_version == "$release_version" ]] || fail 'Archive and binary versions differ.'
    grep -Fxq "Type=notify" "$stage/deploy/$unit" &&
        grep -Fxq "ExecStart=$bin run --config $conf --maintenance-marker $marker" "$stage/deploy/$unit" ||
        fail 'Candidate unit does not define the supported readiness and maintenance contract.'
    if [[ $action != setup ]]; then systemd-analyze verify --man=no "$stage/deploy/$unit"; fi
    grep -Fxq '# FormaWatch systemd installer and management CLI' "$stage/deploy/install.sh" ||
        fail 'This release predates the management CLI. Use its matching installer.'
    bash -n "$stage/deploy/install.sh"
    chmod 0755 "$stage/deploy/install.sh"
}

credential_check() {
    safe_dir "$conf_dir"
    safe_dir "$credentials"
    safe_file "$conf" 0 0022
    safe_file "$credentials/telegram_token" 0 0077
    safe_file "$credentials/telegram_chat_id" 0 0077
}

# The transient unit only executes a local diagnostic. Systemd supplies its own
# isolated credentials, and WAL access runs as the existing service user.
diagnose_preflight() {
    local candidate=$1 output
    output=$(systemd-run --quiet --pipe --wait --collect --property=User=formawatch --property=Group=formawatch \
        --property=UMask=0077 --property=PrivateNetwork=yes --property=TimeoutStartSec=90s --property=RuntimeMaxSec=90s \
        --property="LoadCredential=telegram_token:$credentials/telegram_token" \
        --property="LoadCredential=telegram_chat_id:$credentials/telegram_chat_id" \
        "$candidate" preflight --config "${2:-$conf}" </dev/null) || return 1
    db=$(awk '/^database_path=/{print substr($0,15)}' <<< "$output")
    schema=$(awk -F= '$1=="schema"{print $2}' <<< "$output")
    target_schema=$(awk -F= '$1=="target_schema"{print $2}' <<< "$output")
    [[ -n $db && $schema =~ ^[0-9]+$ && $target_schema =~ ^[0-9]+$ ]]
}

diagnose() {
    diagnose_preflight "$1" || fail 'Candidate returned an invalid schema diagnostic.'
    check_database_path
}

check_service_identity() {
    local exec_line
    [[ $(property FragmentPath) == "$unit_file" && $(property User) == formawatch && $(property Group) == formawatch ]] ||
        fail 'Unexpected systemd unit path or service identity; review the deployment.'
    exec_line=$(property ExecStart)
    [[ $exec_line == *"argv[]=$bin run --config $conf ;"* ||
       $exec_line == *"argv[]=$bin run --config $conf --maintenance-marker $marker ;"* ]] ||
        fail 'Unexpected service launch paths; review the ExecStart override.'
}

check_installation() {
    local db_writer loadcred token_source chat_source
    credential_check
    safe_file "$bin" 0 0022
    safe_dir "${unit_file%/*}"
    safe_file "$unit_file" 0 0022
    safe_dir "${sysusers%/*}"
    check_optional "$sysusers" 0 0022
    check_service_identity
    loadcred=$(busctl --system get-property org.freedesktop.systemd1 \
        /org/freedesktop/systemd1/unit/formawatch_2eservice org.freedesktop.systemd1.Service LoadCredential)
    token_source="\"telegram_token\" \"$credentials/telegram_token\""
    chat_source="\"telegram_chat_id\" \"$credentials/telegram_chat_id\""
    [[ $loadcred == "a(ss) 2 $token_source $chat_source" || $loadcred == "a(ss) 2 $chat_source $token_source" ]] ||
        fail 'Unexpected systemd credential sources; review the unit before upgrading.'
    state=$(property ActiveState)
    enabled=$(property UnitFileState)
    case $state in
        active|inactive) ;;
        failed) [[ $action == rollback ]] || fail 'Resolve the failed service before upgrading.' ;;
        *) fail "Service is $state; wait for it to settle before continuing." ;;
    esac
    case $enabled in enabled|enabled-runtime|disabled) ;; *) fail "Unsupported service enablement state: $enabled" ;; esac

    old_version=$(get_version "$bin")
    pid=$(property MainPID)
    db_writer=$(lock_owner)
    if [[ $state == active ]]; then
        [[ $pid =~ ^[1-9][0-9]*$ ]] && cmp -s -- "$bin" "/proc/$pid/exe" ||
            fail 'The running service binary does not match the installed binary.'
        [[ $db_writer == "$pid" ]] || fail 'The configured database writer is not the running service.'
    else
        [[ $pid == 0 && -z $db_writer ]] || fail "A writer still owns $db.lock."
    fi
}

check_space() {
    local fallback_db=${1:-} root=$backups size=0 fallback_size=0 overhead available
    [[ -d $root ]] || root=/var/backups
    [[ -d $root ]] || root=/var
    if exists "$db"; then size=$(stat -c '%s' -- "$db"); fi
    if exists "$db-wal"; then size=$((size + $(stat -c '%s' -- "$db-wal"))); fi
    if [[ -n $fallback_db ]] && exists "$fallback_db"; then
        fallback_size=$(stat -c '%s' -- "$fallback_db")
        if (( fallback_size > size )); then size=$fallback_size; fi
    fi
    overhead=$((32 * 1024 * 1024 + $(stat -c '%s' -- "$bin") * 3))
    # Allow space for a consistent copy, an isolated failure, and a restored copy.
    available=$(df -PB1 -- "$root" | awk 'NR==2{print $4}')
    (( available > size * 3 + overhead )) || fail "Insufficient space on backup filesystem: $root"
    available=$(df -PB1 -- "${db%/*}" | awk 'NR==2{print $4}')
    (( available > size * 2 + overhead )) || fail 'Insufficient space on database filesystem.'
    available=$(df -PB1 -- "${bin%/*}" | awk 'NR==2{print $4}')
    (( available > overhead )) || fail 'Insufficient space on binary filesystem.'
}

ensure_backups() {
    safe_dir /var
    if ! exists /var/backups; then install -d -m 0755 -- /var/backups; fi
    safe_dir /var/backups
    if ! exists "$backups"; then install -d -m 0700 -- "$backups"; fi
    safe_dir "$backups"
    [[ $(stat -c %a -- "$backups") == 700 ]] || fail "$backups must be mode 0700."
}

create_transaction() {
    local operation=$1 tool=$2 now id old_sha target_sha
    ensure_backups
    now=$(date -u +%Y%m%d%H%M%S)
    txn=$(mktemp -d -- "$backups/fw-$now-XXXXXXXX")
    id=${txn##*/}
    install -m 0700 -- "$tool" "$txn/tool"
    old_sha=$(sha "$bin")
    target_sha=$(sha "$tool")
    atomic_text "$txn/manifest" "$(cat <<MANIFEST
backup_id=$id
backup_time=$(date -u +%FT%TZ)
operation=$operation
current_version=$old_version
target_version=$target_version
database_schema=$schema
target_schema=$target_schema
database_path=$db
binary_sha256=$old_sha
tool_sha256=$target_sha
service_state=$state
service_enablement=$enabled
stage_path=${stage:-none}
status=stopping
MANIFEST
)"
    sync -f -- "$backups"
    auto_recover=$txn
    atomic_text "$active" "$id"
    atomic_text "$marker" "$id" 0644
    hold_systemd_start
}

stop_service() {
    local stopped
    systemctl stop "$unit"
    # Stopping an interrupted ExecStartPre can leave Result=signal even after
    # both processes have exited. The writer lock is checked independently.
    [[ $(property MainPID) == 0 && $(property ControlPID) == 0 ]] ||
        fail 'The systemd service still has a main or control process.'
    stopped=$(property ActiveState)
    if [[ $stopped == failed ]]; then
        systemctl reset-failed "$unit"
        stopped=$(property ActiveState)
    fi
    [[ $stopped == inactive ]] || fail "The systemd service did not stop: $stopped."
}

save_backup() {
    local checked
    phase "$txn" backing-up
    cp --preserve=mode,ownership,timestamps -- "$bin" "$txn/binary"
    cp --preserve=mode,ownership,timestamps -- "$conf" "$txn/config"
    cp --preserve=mode,ownership,timestamps -- "$unit_file" "$txn/unit"
    if exists "$ctl"; then cp -p -- "$ctl" "$txn/ctl"; fi
    if exists "$sysusers"; then cp --preserve=mode,ownership,timestamps -- "$sysusers" "$txn/sysusers"; fi
    checked=$("$txn/tool" db-backup --database "$db" --output "$txn/database")
    [[ $checked == "schema=$schema" && $(sha "$txn/binary") == "$(field "$txn/manifest" binary_sha256)" ]] ||
        fail 'The stopped database schema or backup binary changed after preflight.'
    sync -f -- "$txn"
    phase "$txn" backed-up
}

verify_running() {
    local want_version=$1 want_schema=$2 deadline=$((SECONDS+timeout)) ready=0 current text restarts
    while (( SECONDS < deadline )); do
        current=$(property ActiveState)
        if [[ $current == failed || $(property SubState) == auto-restart ]]; then
            fail 'The service failed before verifying readiness.'
        fi
        restarts=$(property NRestarts)
        (( restarts == 0 )) || fail 'The service restarted during readiness verification.'
        if [[ $current == active ]]; then
            pid=$(property MainPID)
            text=$(property StatusText)
            if [[ $pid =~ ^[1-9][0-9]*$ && $text == "local=ready version=$want_version schema=$want_schema "* ]] &&
                cmp -s -- "$bin" "/proc/$pid/exe"; then
                (( ready += 1 ))
                if (( ready >= 2 )); then return 0; fi
            else
                ready=0
            fi
        fi
        sleep 1
    done
    fail "Timed out waiting for application readiness (version $want_version, schema $want_schema)."
}

reset_service_failures() {
    if [[ $(property ActiveState) == failed || $(property NRestarts) != 0 ]]; then
        systemctl reset-failed "$unit"
    fi
}

verify_old_start() {
    local version=$1 old_schema=$2 pid_old
    reset_service_failures
    systemctl start --no-block "$unit"
    if [[ $(property Type) == notify ]]; then
        verify_running "$version" "$old_schema"
    else
        local deadline=$((SECONDS+timeout))
        while (( SECONDS < deadline )); do
            pid_old=$(property MainPID)
            if [[ $(property ActiveState) == active && $pid_old =~ ^[1-9][0-9]*$ &&
                  $(lock_owner) == "$pid_old" ]] && cmp -s -- "$bin" "/proc/$pid_old/exe"; then
                sleep 1
                [[ $(property MainPID) == "$pid_old" && $(property ActiveState) == active ]] ||
                    fail 'The previous service exited during rollback verification.'
                return 0
            fi
            sleep 1
        done
        fail 'Could not verify the previous service and SQLite writer.'
    fi
}

check_backup() {
    local source=$1 tool=$2 want
    safe_file "$source/database" 0 0077
    want=$(field "$source/manifest" database_schema)
    [[ $("$tool" db-check --database "$source/database") == "schema=$want" ]] ||
        fail "Backup database failed validation: $source/database"
    [[ $(sha "$source/binary") == "$(field "$source/manifest" binary_sha256)" ]] ||
        fail "Backup binary failed checksum validation: $source/binary"
}

# Keep a complete stopped image for diagnosis. The atomic directory rename is
# also the restart checkpoint: retries cannot overwrite the original image.
isolate_database() {
    local failed="$1/failed-database" temp part dst
    if exists "$failed"; then safe_dir "$failed"; return 0; fi
    for part in "$db" "$db-wal" "$db-shm"; do
        if exists "$part"; then
            safe_file "$part" "$service_uid" 0077
        fi
    done
    temp=$(mktemp -d -- "$1/.failed-db.XXXXXXXX") || return 1
    for part in "$db" "$db-wal" "$db-shm"; do
        if exists "$part"; then
            dst="$temp/database${part#"$db"}"
            if ! { run_service cat -- "$part" > "$dst" && chmod 0600 -- "$dst"; }; then
                rm -rf -- "$temp" || true
                return 1
            fi
        fi
    done
    if ! { sync -f -- "$temp" && mv -T -- "$temp" "$failed"; }; then
        rm -rf -- "$temp" || true
        return 1
    fi
    sync -f -- "$1"
}

restore_files() {
    local source=$1
    atomic_copy "$source/binary" "$bin"
    atomic_copy "$source/config" "$conf"
    atomic_copy "$source/unit" "$unit_file"
    if [[ -f $source/ctl ]]; then atomic_copy "$source/ctl" "$ctl"; else remove_durable "$ctl"; fi
    if [[ -f $source/sysusers ]]; then atomic_copy "$source/sysusers" "$sysusers"; else remove_durable "$sysusers"; fi
    systemctl daemon-reload
}

restore_backup() {
    local source=$1 tool=$2 restore_db
    check_backup "$source" "$tool"
    restore_db=$(run_service mktemp -- "$db.restore.XXXXXXXX")
    if ! { run_service bash -c 'umask 077; cat > "$1"' bash "$restore_db" < "$source/database" &&
           run_service sync -- "$restore_db" &&
           run_service rm -f -- "$db-wal" "$db-shm" &&
           run_service mv -fT -- "$restore_db" "$db"; }; then
        run_service rm -f -- "$restore_db" || true
        return 1
    fi
    run_service sync -f -- "${db%/*}"
    restore_files "$source"
}

restore_isolated_backup() {
    local source=$1 failed="$1/failed-database" suffix src dst restore_part
    safe_dir "$failed"
    [[ $(sha "$source/binary") == "$(field "$source/manifest" binary_sha256)" ]] ||
        fail "Backup binary failed checksum validation: $source/binary"
    run_service rm -f -- "$db-wal" "$db-shm"
    for suffix in '' '-wal' '-shm'; do
        src="$failed/database$suffix"
        dst="$db$suffix"
        if exists "$src"; then
            safe_file "$src" 0 0077
            restore_part=$(run_service mktemp -- "$db.restore.XXXXXXXX")
            if ! { run_service bash -c 'umask 077; cat > "$1"' bash "$restore_part" < "$src" &&
                   run_service sync -- "$restore_part" &&
                   run_service mv -fT -- "$restore_part" "$dst"; }; then
                run_service rm -f -- "$restore_part" || true
                return 1
            fi
        elif [[ -z $suffix ]]; then
            run_service rm -f -- "$db"
        fi
    done
    run_service sync -f -- "${db%/*}"
    restore_files "$source"
}

finish_transaction() {
    local dir=$1 status=$2 operation saved_stage
    operation=$(field "$dir/manifest" operation)
    if [[ $status == committed ]]; then
        if [[ $operation == upgrade ]]; then
            atomic_text "$latest" "${dir##*/}"
            atomic_text "$backup_status" "$(field "$dir/manifest" backup_time)" 0644 ||
                printf 'Could not publish the upgrade backup time.\n' >&2
        else
            remove_durable "$latest"
            remove_durable "$backup_status" ||
                printf 'Could not clear the upgrade backup time.\n' >&2
        fi
    fi
    if exists "$guard"; then release_systemd_start; fi
    remove_durable "$marker"
    saved_stage=$(field "$dir/manifest" stage_path)
    if [[ $saved_stage != none ]] && exists "$saved_stage"; then
        [[ $saved_stage =~ ^/usr/local/bin/\.formawatch-package\.[A-Za-z0-9]{8}$ ]] ||
            fail 'Unexpected package staging path in upgrade manifest.'
        safe_dir "$saved_stage"
        rm -rf -- "$saved_stage"
    fi
    rm -f -- "$dir/tool"
    remove_durable "$active"
}

recover_transaction() {
    local recovering=$1 status was wanted old_schema
    status=$(field "$recovering/manifest" status)
    case $status in
        committed|rolled-back|aborted)
            finish_transaction "$recovering" "$status"
            printf 'Finalized interrupted transaction (%s): %s\n' "$status" "$recovering"
            return 0 ;;
        stopping|backing-up|backed-up|installing|starting|rolling-back|restored) ;;
        *) fail "Unknown upgrade phase $status. Leave files unchanged and inspect $recovering/manifest." ;;
    esac
    was=$(field "$recovering/manifest" service_state)
    wanted=$(field "$recovering/manifest" current_version)
    old_schema=$(field "$recovering/manifest" database_schema)
    db=$(field "$recovering/manifest" database_path)
    check_database_dir
    if [[ $status == installing || $status == starting || $status == rolling-back ]]; then
        safe_file "$recovering/tool" 0 0077
        [[ $(sha "$recovering/tool") == "$(field "$recovering/manifest" tool_sha256)" ]] ||
            fail 'Recovery tool checksum mismatch.'
        hold_systemd_start
        stop_service
        lock_writer 1
        phase "$recovering" rolling-back
        journalctl -u "$unit" -n 100 --no-pager > "$recovering/failure-journal.txt" 2>&1 || true
        if exists "$recovering/database"; then
            isolate_database "$recovering"
            restore_backup "$recovering" "$recovering/tool"
        elif exists "$recovering/failed-database"; then
            restore_isolated_backup "$recovering"
        else
            fail "No restorable database backup in $recovering"
        fi
        unlock_writer
        phase "$recovering" restored
        status=rolled-back
    elif [[ $status == restored ]]; then
        status=rolled-back
    else
        status=aborted
    fi
    [[ $(property UnitFileState) == "$(field "$recovering/manifest" service_enablement)" ]] ||
        fail 'Enablement changed independently; review before completing recovery.'
    release_systemd_start
    if [[ $was == active ]]; then verify_old_start "$wanted" "$old_schema"; else stop_service; fi
    phase "$recovering" "$status"
    finish_transaction "$recovering" "$status"
    printf 'Previous installation restored (%s): %s\n' "$status" "$recovering" >&2
}

on_exit() {
    local rc=$? recover_rc=0
    trap - EXIT
    trap '' HUP INT TERM
    unlock_writer
    set +e
    if (( rc != 0 )) && [[ -n $auto_recover && -f $active ]]; then
        printf 'Transaction failed. Attempting recovery from %s.\n' "$auto_recover" >&2
        (set -e; recover_transaction "$auto_recover")
        recover_rc=$?
        if (( recover_rc != 0 )); then
            printf 'Recovery stopped. Inspect %s/manifest and journalctl -u %s, then run sudo bash deploy/install.sh recover.\n' "$auto_recover" "$unit" >&2
        fi
    fi
    if [[ -n $stage ]]; then rm -rf -- "$stage"; fi
    if [[ -n $download ]]; then rm -rf -- "$download"; fi
    if [[ -n $wizard_dir ]]; then rm -rf -- "$wizard_dir"; fi
    exit "$rc"
}

prune_backups() {
    local current=$1 dir count=0 saved
    # Only prune directories created by this installer for successful upgrades.
    # Active backups, failed diagnostics and pre-manual-rollback snapshots are retained.
    while IFS= read -r dir; do
        [[ ${dir##*/} =~ $id_pattern && -d $dir && ! -L $dir &&
           -f $dir/manifest && ! -L $dir/manifest ]] || continue
        [[ $(field "$dir/manifest" backup_id) == "${dir##*/}" &&
           $(field "$dir/manifest" status) == committed &&
           $(field "$dir/manifest" operation) == upgrade ]] || continue
        [[ $dir != "$current" ]] || continue
        (( count += 1 ))
        (( count < keep )) && continue
        for saved in "$dir"/* "$dir"/.[!.]* "$dir"/..?*; do
            if ! exists "$saved"; then continue; fi
            case ${saved##*/} in manifest|binary|config|unit|sysusers|ctl|database) ;; *) continue 2 ;; esac
        done
        rm -f -- "$dir"/{manifest,binary,config,unit,sysusers,ctl,database} || return
        rmdir -- "$dir" || return
    done < <(printf '%s\n' "$backups"/fw-* | sort -r)
}

check_absolute_db_path() {
    awk '
        {
            line = $0
            sub(/[[:space:]]*#.*/, "", line)
        }
        line ~ /^[[:space:]]*\[[[:space:]]*("database"|'\''database'\''|database)[[:space:]]*\][[:space:]]*$/ { in_db = 1; next }
        line ~ /^[[:space:]]*\[/ { in_db = 0; next }
        line ~ /^[[:space:]]*("database"|'\''database'\''|database)[[:space:]]*\.[[:space:]]*("path"|'\''path'\''|path)[[:space:]]*=/ {
            found = 1
            if (line ~ /=[[:space:]]*("""|'\'''\'''\''|"|'\'')\//) abs = 1
            next
        }
        in_db && line ~ /^[[:space:]]*("path"|'\''path'\''|path)[[:space:]]*=/ {
            found = 1
            if (line ~ /=[[:space:]]*("""|'\'''\'''\''|"|'\'')\//) abs = 1
        }
        END { exit (found && abs) ? 0 : 1 }
    ' "$1"
}

install_first() {
    local supplied=${1:-}
    local initial_config=${supplied:-$deploy_dir/formawatch.toml}
    local binary_source="$deploy_dir/../formawatch"
    [[ -x $binary_source && -f $deploy_dir/$unit && -f $deploy_dir/formawatch.sysusers.conf ]] ||
        fail 'Extract the verified matching release archive before installing.'
    safe_dir "${unit_file%/*}"
    [[ ! -e $unit_file && ! -L $unit_file ]] || fail "Existing systemd unit conflicts: $unit_file."
    if exists "$conf_dir"; then safe_dir "$conf_dir"; fi
    if exists "$credentials"; then safe_dir "$credentials"; fi
    if exists "$conf"; then
        safe_file "$conf" 0 0022
        if [[ -n $supplied && $supplied != "$conf" ]]; then
            fail "Existing config at $conf; edit it directly or remove it before passing $supplied."
        fi
        initial_config=$conf
    fi
    "$binary_source" validate --config "$initial_config"
    if ! check_absolute_db_path "$initial_config"; then
        fail 'database.path must be an absolute writable path (for example /var/lib/formawatch/formawatch.db) under ProtectSystem=strict.'
    fi
    if ! exists "${bin%/*}"; then
        safe_dir /usr/local
        install -d -m 0755 -- "${bin%/*}"
    fi
    safe_dir "${sysusers%/*/*}"
    if ! exists "${sysusers%/*}"; then install -d -m 0755 -- "${sysusers%/*}"; fi
    safe_dir "${sysusers%/*}"
    check_optional "$sysusers" 0 0022
    install -m 0644 -- "$deploy_dir/formawatch.sysusers.conf" "$sysusers"
    systemd-sysusers "$sysusers"
    install -d -m 0750 -o root -g formawatch -- "$conf_dir"
    install -d -m 0700 -o root -g root -- "$credentials"
    if [[ $initial_config != "$conf" ]]; then install -m 0640 -o root -g formawatch -- "$initial_config" "$conf"; fi
    run_service test -r "$conf" || fail "Service user formawatch cannot read $conf; ensure group formawatch has read permission."
    if [[ -n $wizard_dir ]]; then
        install -m 0600 -- "$wizard_dir"/telegram_{token,chat_id} "$credentials/"
    fi
    ensure_credential telegram_token 'Telegram Bot Token'
    ensure_credential telegram_chat_id 'Telegram numeric Chat ID'
    if [[ -z $stage ]]; then stage=$(mktemp -d -- "${bin%/*}/.formawatch-install.XXXXXXXX"); fi
    install -m 0755 -- "$deploy_dir/install.sh" "$stage/ctl"
    install -m 0755 -- "$binary_source" "$stage/binary"
    install -m 0644 -- "$deploy_dir/$unit" "$stage/unit"
    atomic_copy "$stage/binary" "$bin"
    atomic_copy "$stage/unit" "$unit_file"
    atomic_copy "$stage/ctl" "$ctl"
    run_service "$bin" validate --config "$conf"
    systemctl daemon-reload
    systemctl start "$unit"
    systemctl is-active "$unit"
    printf 'Follow service logs with: journalctl -u %s -n 40 -f\n' "$unit"
}

ensure_credential() (
    local path="$credentials/$1" tmp
    if exists "$path"; then
        safe_file "$path" 0 0077
        [[ -s $path ]] || fail "Empty credential file: $path"
        return 0
    fi
    [[ -t 0 ]] || fail "Open an interactive terminal to supply $1."
    tmp=$(mktemp -- "$credentials/.credential.XXXXXXXX")
    trap 'rm -f -- "$tmp"' EXIT
    local raw_value
    while true; do
        raw_value=$(env -u CREDENTIALS_DIRECTORY systemd-ask-password "$2" | tr -d '\r\n')
        if [[ -z $raw_value ]]; then
            printf '输入不能为空，请重试。\n' >&2
            continue
        fi
        if [[ $1 == telegram_token ]] && [[ $raw_value != *:* || $raw_value =~ [[:space:]] ]]; then
            printf 'Bot Token 格式无效（应包含冒号且无空白），请重试。\n' >&2
            continue
        fi
        if [[ $1 == telegram_chat_id ]] && [[ ! $raw_value =~ ^-?[1-9][0-9]{0,18}$ ]]; then
            printf 'Chat ID 须为非零数字，请重试。\n' >&2
            continue
        fi
        break
    done
    printf '%s\n' "$raw_value" > "$tmp"
    ln -T -- "$tmp" "$path"
)

# Only accept stable release tags. Resolve "latest" once so both files use the same tag.
release_url=https://github.com/eurekaevan/FormaWatch/releases
fetch() {
    curl -q --proto '=https' --proto-redir '=https' -fsSL --connect-timeout 10 --max-time 120 --retry 2 "$@"
}

resolve_release() {
    local url
    command -v curl >/dev/null || fail '在线下载需要 curl。也可使用 --archive 和 --checksums。'
    if [[ -z $tag ]]; then
        url=$(fetch -o /dev/null -w '%{url_effective}' "$release_url/latest")
        [[ $url == "$release_url/tag/"* ]] || fail '无法识别最新发行地址。'
        tag=${url##*/}
    fi
    [[ $tag =~ ^v$stable_version$ ]] || fail '请指定稳定版本，例如 --version v0.8.0。'
}

download_release() {
    resolve_release
    download=$(mktemp -d /run/formawatch-download.XXXXXXXX)
    archive="$download/formawatch_${tag#v}_linux_$arch.tar.gz"
    checksums="$download/checksums.txt"
    printf '下载 FormaWatch %s (linux/%s)\n' "$tag" "$arch"
    fetch -o "$checksums" "$release_url/download/$tag/checksums.txt"
    fetch -o "$archive" "$release_url/download/$tag/${archive##*/}"
}

ask() {
    local answer
    while true; do
        read -r -p "$1 [$2] " answer || fail '输入中断。'
        answer=${answer:-$2}
        if [[ $answer =~ ^($3)$ ]]; then printf '%s' "$answer"; return; fi
        printf '输入无效，请重试。\n' >&2
    done
}

valid_private_id() {
    [[ $1 =~ ^[1-9][0-9]{0,15}$ ]] && (( 10#$1 < 4503599627370496 ))
}

wizard() {
    local candidate="$deploy_dir/../formawatch" platform cross source status interval cooldown days zone
    local sample sample_default realtime execution admin interactive=true recipient token version boot
    [[ -t 0 ]] || fail '请在交互终端中运行安装向导。'
    ! exists "$bin" && ! exists "$conf" && ! exists "$credentials" && ! exists "$state_dir" ||
        fail '检测到已有安装或数据。请检查现有配置，升级请用 upgrade。'
    [[ -x $candidate ]] || fail '请使用完整发行包或 setup。'
    wizard_dir=$(mktemp -d /run/formawatch-setup.XXXXXXXX)
    version=$(get_version "$candidate")
    printf 'FormaWatch v%s 首次安装 · 请先私聊 Bot 发送 /start。验证不会发送测试消息。\n' "$version"
    printf '仅允许私聊管理员操作。若只接收通知，必须选择示例监控或改用自定义配置。\n'
    if [[ $(ask '启用私聊管理？(y/n)' y 'y|n') == n ]]; then interactive=false; fi
    while true; do
        # Keep the token out of arguments, environment, terminal output and xtrace.
        set +x
        read -r -s -p 'Bot Token（隐藏） ' token || fail '输入中断。'
        printf '\n'
        printf '%s\n' "$token" > "$wizard_dir/telegram_token"
        unset token
        read -r -s -p '通知 Chat ID（数字，隐藏） ' recipient || fail '输入中断。'
        printf '\n'
        printf '%s\n' "$recipient" > "$wizard_dir/telegram_chat_id"
        admin=
        if $interactive; then
            if valid_private_id "$recipient" && [[ $(ask '确认通知目标是你本人的私聊，授权此 ID 管理？(y/n)' n 'y|n') == y ]]; then
                admin=$recipient
            else
                while true; do
                    read -r -s -p '管理员私聊用户 ID（正整数，隐藏） ' admin || fail '输入中断。'
                    printf '\n'
                    if valid_private_id "$admin"; then break; fi
                    printf '无效的管理员 ID（须为小于 2^52 的正整数），请重试。\n'
                done
            fi
        fi
        cat > "$wizard_dir/config" <<TOML
[telegram]
enabled = true
interactive = $interactive
allowed_user_ids = [$admin]
allowed_chat_ids = [$admin]
TOML
        if CREDENTIALS_DIRECTORY="$wizard_dir" "$candidate" doctor --telegram-only --config "$wizard_dir/config"; then break; fi
        [[ $(ask '请检查凭据、网络和 webhook。重新输入？(y/n)' y 'y|n') == y ]] || fail '已取消安装。'
    done
    cp "$wizard_dir/config" "$wizard_dir/base"
    platform=pc cross=true source=all status=online interval=60s cooldown=1h days=90 zone=UTC realtime=false execution=polling
    while true; do
        cp "$wizard_dir/base" "$wizard_dir/config"
        printf '当前设置：%s · 跨平台 %s · %s · %s · 间隔 %s · 冷却 %s · 保留 %s 天 · %s · %s。\n' \
            "$platform" "$cross" "$source" "$status" "$interval" "$cooldown" "$days" "$zone" "$execution"
        if [[ $(ask '自定义以上参数？(y/n)' n 'y|n') == y ]]; then
            platform=$(ask '平台 pc/ps4/xbox/switch/mobile' "$platform" 'pc|ps4|xbox|switch|mobile')
            if [[ $platform == switch ]]; then cross=false
            else
                local cross_default=y
                [[ $cross == true ]] || cross_default=n
                if [[ $(ask '跨平台交易？(y/n)' "$cross_default" 'y|n') == y ]]; then cross=true; else cross=false; fi
            fi
            source=$(ask '订单 all 全部 / top 有限样本' "$source" 'all|top')
            if [[ $source == all ]]; then
                status=$(ask '监控 online 网站或游戏内 / ingame 游戏内 / any 不限 / offline 离线' "$status" 'online|ingame|any|offline')
            else
                local status_default=$status
                [[ $status_default != offline ]] || status_default=online
                status=$(ask '监控 online 网站或游戏内 / ingame 游戏内 / any 不限' "$status_default" 'online|ingame|any')
            fi
            interval=$(ask '采样间隔（10s 至 168h，如 60s、1m30s）' "$interval" '([0-9]+[smh])+')
            cooldown=$(ask '告警冷却（0s 至 8760h，如 0s、5m、1h）' "$cooldown" '0|([0-9]+[smh])+')
            while true; do
                days=$(ask '数据保留天数（1 至 3650）' "$days" '[1-9][0-9]{0,3}')
                if (( 10#$days >= 1 && 10#$days <= 3650 )); then break; fi
                printf '保留天数须在 1 至 3650 之间。\n' >&2
            done
            while true; do
                zone=$(ask 'Telegram 显示时区，例如 Asia/Taipei' "$zone" '[A-Za-z0-9_+/-]+')
                if [[ $zone != Local ]]; then break; fi
                printf '请使用明确的 IANA 时区名（不能为 Local）。\n' >&2
            done
            local rt_default=n
            [[ $realtime == false ]] || rt_default=y
            if [[ $(ask '启用 WebSocket 并为支持的规则默认使用混合监控？(y/n)' "$rt_default" 'y|n') == y ]]; then
                realtime=true
                execution=hybrid
            else
                realtime=false
                execution=polling
            fi
        fi
        sample_default=n
        if ! $interactive; then sample_default=y; fi
        sample=$(ask '导入示例监控？翻滚防护 0 级卖价 ≤ 15p (y/n)' "$sample_default" 'y|n')
        if ! $interactive && [[ $sample == n ]]; then
            if [[ $(ask '纯通知模式需要示例监控。改用示例监控？(y 导入 / n 取消安装)' y 'y|n') == y ]]; then
                sample=y
            else
                fail '已取消安装。'
            fi
        fi
        boot=$(ask '开机启动？(y/n)' y 'y|n')
        cat >> "$wizard_dir/config" <<TOML
default_timezone = "$zone"

[market]
platform = "$platform"
crossplay = $cross
order_source = "$source"

[monitoring]
seller_status = "$status"
interval = "$interval"
cooldown = "$cooldown"

[database]
path = "$state_dir/formawatch.db"
retention_days = $days

[realtime]
enabled = $realtime
default_execution = "$execution"
TOML
        if [[ $sample == y ]]; then
            cat >> "$wizard_dir/config" <<'TOML'

[[watch]]
id = "rolling-guard-sell"
slug = "rolling_guard"
side = "sell"
rank = 0
target_platinum = 15
TOML
        fi
        if "$candidate" validate --config "$wizard_dir/config"; then break; fi
        printf '参数无效，已保留当前输入，请修正后再试。\n'
    done
    printf '%s\n' "平台 $platform · 跨平台 $cross · $source · $status · $execution" \
        "间隔 $interval · 冷却 $cooldown · 保留 $days 天 · 时区 $zone" \
        "私聊管理 $interactive · 示例 $sample · 开机启动 $boot"
    [[ $(ask '确认写入并启动？(y/n)' n 'y|n') == y ]] || fail '已取消安装。'
    install_first "$wizard_dir/config"
    if [[ $boot == y ]]; then systemctl enable "$unit"; fi
    printf '安装完成。使用 sudo formawatchctl 查看管理菜单。\n'
    if $interactive; then printf '请私聊 Bot 发送 /start 创建监控。\n'; fi
}

manage() {
    local saved candidate previous state version
    case $action in
        start|stop|restart) check_service_identity; systemctl "$action" "$unit" ;;
        check-update)
            resolve_release
            version=$(get_version "$bin")
            printf '已安装 v%s · 最新稳定版 %s\n' "$version" "$tag"
            ;;
        backups)
            if exists "$backups"; then ls -1 -- "$backups"; else printf '暂无备份。\n'; fi
            ;;
        doctor)
            credential_check
            systemd-run --quiet --pipe --wait --collect --property=User=formawatch --property=Group=formawatch \
                --property=UMask=0077 --property="WorkingDirectory=$state_dir" \
                --property="LoadCredential=telegram_token:$credentials/telegram_token" \
                --property="LoadCredential=telegram_chat_id:$credentials/telegram_chat_id" \
                "$bin" doctor --config "$conf"
            ;;
        backup|configure)
            credential_check
            db=$("$bin" validate --database-path --config "$conf")
            check_database_path
            ensure_backups
            if [[ $action == backup ]]; then
                saved=$(mktemp -d "$backups/manual-$(date -u +%Y%m%d%H%M%S)-XXXXXXXX")
                cp -- "$conf" "$saved/config"
                "$bin" db-backup --database "$db" --output "$saved/database"
                printf '数据库及配置已备份至 %s（不含凭据）。\n' "$saved"
                return
            fi
            [[ -t 0 ]] || fail '请在交互终端编辑配置。'
            state=$(property ActiveState)
            [[ $state == active || $state == inactive ]] || fail '请先停止异常服务。'
            stage=$(mktemp -d "$conf_dir/.edit.XXXXXXXX")
            candidate="$stage/formawatch.toml"
            cp -- "$conf" "$candidate"
            read -r -a editor_cmd <<< "${EDITOR:-vi}"
            (( ${#editor_cmd[@]} > 0 )) || editor_cmd=(vi)
            "${editor_cmd[@]}" "$candidate" 9>&-
            safe_file "$candidate" 0 0022
            if cmp -s -- "$candidate" "$conf"; then printf '配置未改变。\n'; return; fi
            [[ $("$bin" validate --database-path --config "$candidate") == "$db" ]] || fail '配置无效或数据库路径变化，请单独迁移数据库。'
            chown root:formawatch "$stage" "$candidate"
            chmod 0750 "$stage"
            chmod 0640 "$candidate"
            diagnose_preflight "$bin" "$candidate" || fail '预检未通过，原配置保持不变。'
            if exists "$db" && grep -Eq '^[[:space:]]*\[\[watch\]\]' "$candidate"; then
                printf '提示：数据库已初始化，TOML 中的 [[watch]] 仅在首次安装时导入，运行中规则请在 Telegram 中管理。\n'
            fi
            [[ $(ask '保存设置并重启正在运行的服务？(y/n)' n 'y|n') == y ]] || fail '已取消。'
            previous=$(mktemp "$backups/config-$(date -u +%Y%m%d%H%M%S)-XXXXXXXX")
            cp -p -- "$conf" "$previous"
            printf '原配置已备份至 %s\n' "$previous"
            atomic_copy "$candidate" "$conf"
            if [[ $state == active ]] && ! systemctl restart "$unit"; then
                atomic_copy "$previous" "$conf"
                systemctl restart "$unit"
                fail '启动失败，已恢复原配置并重启。'
            fi
            ;;
    esac
}

menu() {
    local choice answer
    local -a commands=(status logs start stop restart doctor check-update preflight upgrade backup backups configure recover rollback uninstall)
    [[ -t 0 ]] || fail '请指定操作，详见 formawatchctl --help。'
    printf '%s\n' 'FormaWatch 管理' '1 状态    2 日志    3 启动    4 停止    5 重启' \
        '6 诊断    7 查更新  8 预检    9 升级   10 备份' \
        '11 备份列表  12 配置  13 恢复中断事务  14 回滚  15 卸载'
    choice=$(ask '选择操作，0 退出' 0 '[0-9]|1[0-5]')
    if [[ $choice == 0 ]]; then exit 0; fi
    case $choice in
        9) [[ $(ask '确认升级至最新稳定版？(y/n)' n 'y|n') == y ]] || exit 0 ;;
        14|15)
            if [[ $choice == 14 ]]; then printf '回滚将数据库恢复到上次升级前。\n'
            else printf '卸载将永久删除配置、凭据、数据库和本机备份。\n'; fi
            read -r -p "输入 ${commands[choice-1]} 确认 " answer
            [[ $answer == "${commands[choice-1]}" ]] || exit 0
            exec "$ctl" "$answer" --yes ;;
    esac
    exec "$ctl" "${commands[choice-1]}"
}

if [[ ${1:-} == --help || ${1:-} == -h ]]; then usage; exit 0; fi
if [[ ${0##*/} == formawatchctl ]]; then
    if (( $# == 0 )); then menu; fi
    case $1 in
        status|logs|start|stop|restart|check-update|doctor|backup|backups|configure|preflight|upgrade|recover|rollback|uninstall) ;;
        *) usage >&2; exit 2 ;;
    esac
fi
if [[ ${1:-} == --version || ( $# == 0 && ! -f $deploy_dir/$unit ) ]]; then set -- setup "$@"; fi
uninstall_db=
case ${1:-} in
    status|logs)
        (( $# == 1 )) || fail 'Unexpected argument.'
        if [[ $1 == logs ]]; then exec journalctl -u "$unit" -n 60 -f; fi
        exec systemctl --no-pager status "$unit" ;;
    start|stop|restart|check-update|doctor|backup|backups|configure|wizard)
        (( $# == 1 )) || fail 'Unexpected argument.'
        action=$1; shift ;;
    setup|upgrade|preflight|rollback|recover) action=$1; shift ;;
    --archive|--checksums) action=upgrade ;;
    install) action=install; shift ;;
    uninstall)
        action=uninstall; shift
        confirmed=
        while (( $# )); do
            case $1 in
                --help|-h) usage; exit 0 ;;
                --yes) confirmed=yes; shift ;;
                --database)
                    (( $# >= 2 )) && [[ $2 == /* && -z $uninstall_db ]] ||
                        fail 'Provide one absolute database file after --database.'
                    uninstall_db=$2; shift 2 ;;
                *) usage >&2; exit 2 ;;
            esac
        done
        [[ $confirmed == yes ]] ||
            fail 'Uninstall permanently deletes FormaWatch configuration, credentials, database and local backups. Repeat uninstall --yes to confirm.'
        ;;
    *) action=install ;;
esac
(( EUID == 0 )) || fail 'Run this installer as root.'
[[ $(uname -s) == Linux ]] || fail 'FormaWatch systemd deployment requires Linux.'
case $(uname -m) in x86_64) arch=amd64; machine=3e00 ;; aarch64) arch=arm64; machine=b700 ;; *) fail 'Unsupported CPU architecture.' ;; esac
for cmd in systemctl systemd-analyze systemd-run systemd-sysusers busctl runuser flock tar sha256sum sync stat awk od realpath cmp; do
    command -v "$cmd" >/dev/null || fail "Required tool missing: $cmd"
done
safe_dir /run
check_optional "$lock" 0 0022
exec 9>"$lock"
flock -n 9 || fail 'Another FormaWatch installer is running.'
[[ "$lock" -ef /proc/self/fd/9 && ! -L $lock ]] || fail 'The installer lock path changed; retry.'
systemctl show --property=Version --value >/dev/null || fail 'A running system systemd manager is required.'
if exists "${bin%/*}"; then safe_dir "${bin%/*}"; fi
if exists "$backups"; then safe_dir "$backups"; [[ $(stat -c %a "$backups") == 700 ]] || fail "$backups must be mode 0700."; fi
trap on_exit EXIT
trap 'exit 129' HUP
trap 'exit 130' INT
trap 'exit 143' TERM

if exists "$active"; then
    [[ $action == recover ]] || fail "An unfinished operation exists at $active. Run sudo bash deploy/install.sh recover."
elif [[ $action == recover ]]; then
    if exists "$marker" || exists "$guard"; then fail "Maintenance marker or guard exists without an upgrade transaction. Inspect backup manifests manually."; fi
    printf 'No unfinished FormaWatch operation.\n'
    exit 0
elif exists "$marker" || exists "$guard"; then
    fail "Maintenance marker or guard exists without an upgrade transaction. Run recover for diagnostics."
fi
if exists "$ctl"; then
    safe_file "$ctl" 0 0022
    grep -Fxq '# FormaWatch systemd installer and management CLI' "$ctl" || fail "Unmanaged file at $ctl."
fi
case $action in
    wizard) wizard; exit 0 ;;
    start|stop|restart|check-update|doctor|backup|backups|configure)
        safe_file "$bin" 0 0022
        service_uid=$(id -u formawatch)
        manage
        exit 0 ;;
esac
if [[ $action == uninstall ]]; then uninstall; exit 0; fi

archive= checksums= confirm=
if [[ $action == install ]]; then
    (( $# <= 1 )) || { usage >&2; exit 2; }
    if ! exists "$bin"; then install_first "${1:-}"; exit 0; fi
    (( $# == 0 )) || fail 'FormaWatch is already installed. Use upgrade with a verified release archive.'
    shopt -s nullglob
    candidates=("$deploy_dir/../"formawatch_*_linux_"$arch".tar.gz)
    (( ${#candidates[@]} == 1 )) && [[ -f $deploy_dir/../checksums.txt ]] ||
        fail 'FormaWatch is installed. Use upgrade --archive FILE --checksums FILE.'
    archive=${candidates[0]}
    checksums="$deploy_dir/../checksums.txt"
    action=upgrade
fi
while (( $# )); do
    case $1 in
        --yes) confirm=yes; shift ;;
        --version)
            [[ $action =~ ^(setup|upgrade|preflight)$ && $# -ge 2 && -z $tag && $2 =~ ^v$stable_version$ ]] ||
                fail 'Expected --version vX.Y.Z for setup, upgrade or preflight.'
            tag=$2; shift 2 ;;
        --archive|--checksums|--health-timeout|--keep-backups)
            (( $# >= 2 )) || fail "Missing value for $1."
            case $1 in
                --archive) archive=$2 ;; --checksums) checksums=$2 ;;
                --health-timeout) timeout=$2 ;; --keep-backups) keep=$2 ;;
            esac
            shift 2 ;;
        *) usage >&2; exit 2 ;;
    esac
done
[[ $timeout =~ ^[1-9][0-9]{0,2}$ && $keep =~ ^[1-9][0-9]{0,2}$ ]] || fail 'Health timeout and backup count must be between 1 and 999.'
if [[ $action =~ ^(setup|upgrade|preflight)$ ]]; then
    if [[ $action == setup ]]; then
        ! exists "$bin" || fail '已安装。请使用 upgrade。'
        if ! exists "${bin%/*}"; then safe_dir /usr/local; install -d -m 0755 -- "${bin%/*}"; fi
    fi
    if [[ -z $archive && -z $checksums ]]; then
        download_release
    elif [[ -n $tag || -z $archive || -z $checksums ]]; then
        fail 'Supply both --archive and --checksums without --version.'
    fi
    if [[ $action == setup ]]; then
        verify_package
        deploy_dir="$stage/deploy"
        wizard
        exit 0
    fi
fi
service_uid=$(id -u formawatch)
if [[ $action == recover ]]; then
    credential_check
    txn=$(transaction_at "$active")
    recover_transaction "$txn"
    exit 0
fi

if [[ $action == rollback ]]; then
    [[ $confirm == yes ]] || fail 'Rollback returns the database to backup time. Current state will be backed up separately. Export the trading CSV first when available, then repeat rollback --yes to confirm.'
    exists "$latest" || fail 'No successful upgrade is available for rollback.'
    source=$(transaction_at "$latest")
    old_manifest="$source/manifest"
    [[ $(field "$old_manifest" status) == committed && $(field "$old_manifest" operation) == upgrade ]] ||
        fail 'The rollback pointer does not reference a committed upgrade.'
    credential_check
    db_healthy=1
    if diagnose_preflight "$bin"; then
        check_database_path
    else
        [[ $(property ActiveState) == failed ]] || fail 'Database preflight failed on a non-failed service; inspect before rolling back.'
        db_healthy=0
        db=$(field "$old_manifest" database_path)
        schema=$(field "$old_manifest" target_schema)
        check_database_dir
    fi
    check_installation
    check_space "$source/database"
    [[ $old_version == "$(field "$old_manifest" target_version)" && $db == "$(field "$old_manifest" database_path)" &&
       $schema == "$(field "$old_manifest" target_schema)" ]] || fail 'Installation differs from the saved upgrade. Review backup paths and versions manually.'
    check_backup "$source" "$bin"
    target_version=$(field "$old_manifest" current_version)
    target_schema=$(field "$old_manifest" database_schema)
    if (( schema >= 7 )); then
        printf '%s\n' 'Trade records added since the upgrade will be kept in the pre-rollback database backup. Recover those records separately from the restored installation.' >&2
    fi
    restore_state=$state
    if [[ $state == failed ]]; then restore_state=$(field "$old_manifest" service_state); fi
    create_transaction manual-rollback "$bin"
    stop_service
    lock_writer $((1 - db_healthy))
    if (( db_healthy )); then
        save_backup
    else
        phase "$txn" backing-up
        cp --preserve=mode,ownership,timestamps -- "$bin" "$txn/binary"
        cp --preserve=mode,ownership,timestamps -- "$conf" "$txn/config"
        cp --preserve=mode,ownership,timestamps -- "$unit_file" "$txn/unit"
        if exists "$ctl"; then cp -p -- "$ctl" "$txn/ctl"; fi
        if exists "$sysusers"; then cp --preserve=mode,ownership,timestamps -- "$sysusers" "$txn/sysusers"; fi
        isolate_database "$txn"
        sync -f -- "$txn"
        phase "$txn" backed-up
    fi
    phase "$txn" installing
    restore_backup "$source" "$txn/tool"
    unlock_writer
    phase "$txn" starting
    release_systemd_start
    reset_service_failures
    if [[ $restore_state == active ]]; then verify_old_start "$target_version" "$target_schema"; fi
    phase "$txn" committed
    finish_transaction "$txn" committed
    printf 'Restored FormaWatch %s, schema %s. Pre-rollback state: %s\n' "$target_version" "$target_schema" "$txn"
    exit 0
fi

safe_file "$bin" 0 0022
credential_check
verify_package
diagnose "$stage/formawatch"
check_installation
check_space
[[ $(printf '%s\n%s\n' "$old_version" "$target_version" | sort -V | tail -n1) == "$target_version" ]] ||
    fail 'Version downgrade refused. Use the explicit backup rollback command.'
printf 'Installed version: %s (schema %s)\nTarget version: %s (schema %s)\nDatabase: %s\nService: %s (%s)\n' \
    "$old_version" "$schema" "$target_version" "$target_schema" "$db" "$state" "$enabled"
if [[ $target_version == "$old_version" ]]; then
    cmp -s -- "$bin" "$stage/formawatch" || fail 'This version is already installed with a different binary checksum.'
    [[ $schema == "$target_schema" ]] || fail 'This version is already installed but its database schema needs repair.'
    printf 'The verified release is already installed.\n'
    exit 0
fi
if [[ $action == preflight ]]; then printf 'Preflight passed.\n'; exit 0; fi

create_transaction upgrade "$stage/formawatch"
downtime=$SECONDS
stop_service
lock_writer
save_backup
phase "$txn" installing
atomic_copy "$stage/formawatch" "$bin"
atomic_copy "$stage/deploy/install.sh" "$ctl"
atomic_copy "$stage/deploy/$unit" "$unit_file"
atomic_copy "$stage/deploy/formawatch.sysusers.conf" "$sysusers"
systemctl daemon-reload
[[ $(property Type) == notify && $(property ExecStart) == *"argv[]=$bin run --config $conf --maintenance-marker $marker ;"* ]] ||
    fail 'Effective service unit does not preserve the required readiness and maintenance contract.'
phase "$txn" starting
unlock_writer
release_systemd_start
reset_service_failures
systemctl start --no-block "$unit"
verify_running "$target_version" "$target_schema"
[[ $(run_service "$bin" db-check --database "$db") == "schema=$target_schema" ]] ||
    fail 'Live SQLite schema or integrity check failed after startup.'
[[ $(property UnitFileState) == "$enabled" ]] || fail 'Enablement unexpectedly changed during upgrade.'
if [[ $state == inactive ]]; then stop_service; fi
phase "$txn" committed
finish_transaction "$txn" committed
downtime=$((SECONDS-downtime))
if [[ $state == active ]]; then
    for ((i=0; i<5; i++)); do
        external=$(property StatusText)
        [[ $external =~ \ market=[^[:space:]]+\ telegram=[^[:space:]]+ ]] && break
        sleep 1
    done
else
    external='Service was inactive and remains stopped.'
fi
printf 'Upgrade committed.\nPrevious version: %s (schema %s)\nInstalled version: %s (schema %s)\nBackup: %s\nService: %s (%s)\nLocal readiness: verified\nExternal status: %s\nElapsed: %ss (post-stop: %ss)\nRollback: available\n' \
    "$old_version" "$schema" "$target_version" "$target_schema" "$txn" "$(property ActiveState)" "$enabled" \
    "${external:-pending, see systemctl status}" "$((SECONDS-started))" "$downtime"
(prune_backups "$txn") || printf 'Backup pruning failed. The upgrade remains committed.\n' >&2
