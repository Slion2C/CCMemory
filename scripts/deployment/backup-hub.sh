#!/usr/bin/env bash
# Ubuntu/systemd only. Run as root via agentrepo-backup.service.
# No config sourcing, no retention deletion, no live SQLite/CAS snapshot claims.
set -Eeuo pipefail
umask 077
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
export LC_ALL=C

fail() { printf 'agentrepo-backup: %s\n' "$*" >&2; exit 1; }
log() { printf 'agentrepo-backup: %s\n' "$*" >&2; }
[[ ${EUID} == 0 ]] || fail 'root is required for service orchestration'
[[ $# == 0 ]] || fail 'takes no arguments; use systemd EnvironmentFile (see backup.env.example)'
for tool in realpath stat id getent systemctl flock runuser env mktemp install cp chown chmod find sha256sum sort xargs python3 mv rm date mkdir touch; do
    command -v "$tool" >/dev/null || fail "missing prerequisite: $tool"
done

bin=${AGENTREPO_BIN:-/usr/local/bin/agentrepo}
data=${AGENTREPO_DATA_DIR:-/var/lib/agentrepo}
backups=${AGENTREPO_BACKUP_DIR:-/var/backups/agentrepo}
user=${AGENTREPO_USER:-agentrepo}
unit=${AGENTREPO_HUB_SERVICE:-agentrepo-hub.service}
commit=${AGENTREPO_SOURCE_COMMIT:-unknown}
[[ $user =~ ^[a-z_][a-z0-9_-]*$ ]] || fail 'invalid service user'
[[ $unit =~ ^[a-zA-Z0-9_-]+\.service$ ]] || fail 'invalid systemd service name'
[[ $commit == unknown || $commit =~ ^[0-9a-f]{40}$ || $commit =~ ^[0-9a-f]{64}$ ]] || fail 'source commit must be unknown or a full Git object ID'
uid=$(id -u -- "$user")
[[ $uid != 0 ]] || fail 'Hub must not run as root'
gid=$(id -g -- "$user")
passwd_entry=$(getent passwd "$user")
IFS=: read -r _ _ _ _ _ user_home _ <<< "$passwd_entry"

# Requiring canonical, pre-created paths rejects symlinks and ambiguous cleanup targets.
canonical_existing() {
    local value=$1
    [[ $value == /* && $value != / && $value != *$'\n'* && $value != *$'\r'* ]] || fail 'paths must be absolute, non-root, single-line paths'
    [[ $(realpath -e -- "$value") == "$value" ]] || fail "noncanonical or symlink path: $value"
}
trusted_ancestors() {
    local path=$1 allowed_uid=$2 owner mode
    while :; do
        owner=$(stat -c %u -- "$path")
        mode=$(stat -c %a -- "$path")
        [[ $owner == 0 || $owner == "$allowed_uid" ]] || fail "untrusted owner: $path"
        (( (8#$mode & 0022) == 0 )) || fail "group/world writable path: $path"
        [[ $path == / ]] && break
        path=${path%/*}
        [[ -n $path ]] || path=/
    done
}
private_directory() {
    local path=$1 expected_uid=$2 owner mode
    [[ -d $path && ! -L $path ]] || fail "not a real directory: $path"
    owner=$(stat -c %u -- "$path")
    mode=$(stat -c %a -- "$path")
    [[ $owner == "$expected_uid" ]] || fail "wrong owner: $path"
    (( (8#$mode & 0077) == 0 )) || fail "directory must be private (0700): $path"
}
for path in "$bin" "$data" "$backups"; do canonical_existing "$path"; done
[[ -f $bin && -x $bin ]] || fail 'binary must be an executable regular file'
trusted_ancestors "$bin" 0
trusted_ancestors "$data" "$uid"
trusted_ancestors "$backups" 0
private_directory "$data" "$uid"
private_directory "$backups" 0
case "$backups/" in "$data/"*) fail 'backup directory is inside data directory' ;; esac
case "$data/" in "$backups/"*) fail 'data directory is inside backup directory' ;; esac
case "$bin" in "$data/"*|"$backups/"*) fail 'binary must be outside data and backups' ;; esac
hub="$data/hub"
canonical_existing "$hub"
private_directory "$hub" "$uid"
[[ -f $hub/agentrepo.db && ! -L $hub/agentrepo.db ]] || fail 'existing Hub database required'
[[ $(systemctl show --property=LoadState --value "$unit") == loaded ]] || fail 'Hub service is not loaded'
[[ $(systemctl show --property=User --value "$unit") == "$user" ]] || fail 'configured user differs from Hub service'
# This script must use the exact same binary/data-dir as the Hub unit.
# Maintenance operators must not change binaries, units or run independent GC concurrently.

# A root-private lock, separate from source server.lock, serializes all backup runs.
[[ ! -L $backups/.backup.lock ]] || fail 'backup lock is a symlink'
exec {backup_fd}<>"$backups/.backup.lock"
flock --nonblock "$backup_fd" || fail 'another backup is already in progress'
initial_state=$(systemctl show --property=ActiveState --value "$unit")
case "$initial_state" in active|inactive|failed) ;; *) fail 'Hub is changing state; retry when stable' ;; esac
restart_needed=0
source_fd=''
work=''
stage=''
published=0

release_source() {
    if [[ -n $source_fd ]]; then
        # Closing the FD releases flock; never delete server.lock (its inode is shared).
        exec {source_fd}>&-
        source_fd=''
    fi
}
restore_service() {
    if (( restart_needed )); then
        if systemctl start "$unit" && systemctl is-active --quiet "$unit"; then
            restart_needed=0
        else
            log 'ERROR: Hub could not be restarted; operator intervention is required'
            return 1
        fi
    fi
}
finish() {
    local result=$?
    trap - EXIT INT TERM HUP
    set +e
    release_source
    restore_service || result=1
    if [[ -n $work && -d $work ]]; then
        # Failed workspaces contain authentication state: retain, but remove user access.
        chown -hR root:root -- "$work" || result=1
        chmod 0700 -- "$work" || result=1
        if (( published )); then
            # Only delete this invocation's validated, root-owned mktemp workspace.
            if [[ $work == /var/tmp/agentrepo-backup.* && $(realpath -e -- "$work") == "$work" && $(stat -c %u -- "$work") == 0 ]]; then
                rm -rf --one-file-system -- "$work" || result=1
            else
                log "workspace retained (unsafe cleanup target): $work"
                result=1
            fi
        else
            log "private diagnostic workspace retained: $work"
        fi
    fi
    if (( ! published )) && [[ -n $stage ]]; then
        log "incomplete backup retained (NOT a restore source): $stage"
    fi
    exit "$result"
}
trap finish EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
trap 'exit 129' HUP

stage=$(mktemp -d "$backups/.incomplete.XXXXXXXX")
work=$(mktemp -d /var/tmp/agentrepo-backup.XXXXXXXX)
# Do not execute as root inside writable Hub paths. Use a private workspace that
# the dedicated user can traverse without opening the root-private backup tree.
chown "$uid:$gid" -- "$work"
as_user() { runuser --user "$user" -- env -i HOME="$user_home" PATH="$PATH" LC_ALL=C "$@"; }
report() {
    local name=$1
    shift
    # Redirection is performed AFTER dropping privileges. Arguments are never evaluated.
    as_user /bin/bash -c 'out=$1; shift; exec "$@" > "$out"' report "$work/$name" "$@"
}
assert_report() {
    python3 - "$work/$1" "$2" <<'PY'
import json, sys
with open(sys.argv[1], encoding="utf-8") as f:
    report = json.load(f)
if sys.argv[2] == "db":
    good = report.get("integrityCheck") == "ok" and report.get("foreignKeyCheck") == "ok"
else:
    good = report.get("ok") is True
if not good:
    raise SystemExit("agentrepo-backup: snapshot verification report failed")
PY
}
binary_sha=$(sha256sum -- "$bin")
binary_sha=${binary_sha%% *}
started=$(date -u +%Y-%m-%dT%H:%M:%SZ)
if [[ $initial_state == active ]]; then
    # Set before stopping: even a failed/interrupted stop must attempt restoration.
    restart_needed=1
    systemctl stop "$unit"
fi
state=$(systemctl show --property=ActiveState --value "$unit")
[[ $state == inactive || $state == failed ]] || fail 'Hub did not stop'
[[ ! -L $data/server.lock ]] || fail 'source lock is a symlink'
as_user touch -- "$data/server.lock"
[[ -f $data/server.lock ]] || fail 'source lock must be a regular file'
exec {source_fd}<>"$data/server.lock"
flock --nonblock "$source_fd" || fail 'data-dir is still owned by another process'

# All participating writers and external cleanup must obey server.lock.
# backup currently does NOT reacquire that lock, unlike restore/verify.
# Keep this orchestration pinned to that CLI contract; if backup later takes
# server.lock itself, coordinate a new interface instead of dropping this lock.
report backup-report.json "$bin" backup --data-dir "$data" --out "$work/database.sqlite"
assert_report backup-report.json db
if [[ -e $hub/objects || -L $hub/objects ]]; then
    [[ -d $hub/objects && ! -L $hub/objects ]] || fail 'CAS must be a real directory'
    [[ -z $(find "$hub/objects" ! -type d ! -type f -printf x -quit) ]] || fail 'CAS contains symlinks or special files'
    as_user cp -a --no-preserve=ownership -- "$hub/objects" "$work/objects"
else
    as_user mkdir -m 0700 -- "$work/objects"
fi
[[ $(sha256sum -- "$bin") == "$binary_sha  $bin" ]] || fail 'binary changed during snapshot'
snapshot_at=$(date -u +%Y-%m-%dT%H:%M:%SZ)
release_source
# Stop duration ends here; verification operates on a separate copy.
restore_service || fail 'snapshot copied, but Hub restart failed'

as_user mkdir -m 0700 -- "$work/restore-check"
report restore-report.json "$bin" restore --data-dir "$work/restore-check" --backup "$work/database.sqlite"
assert_report restore-report.json db
# Hard links within the private workspace avoid copying the CAS a second time.
# verify is read-only for object content; source live CAS was copied, never linked.
as_user cp -al -- "$work/objects" "$work/restore-check/hub/objects"
report verify-report.json "$bin" verify --data-dir "$work/restore-check"
assert_report verify-report.json cas
[[ $(sha256sum -- "$bin") == "$binary_sha  $bin" ]] || fail 'binary changed during verification'

# Freeze this invocation's workspace before root publishes the whitelist.
chown -hR root:root -- "$work"
chmod 0700 -- "$work"
[[ -z $(find "$work" ! -type d ! -type f -printf x -quit) ]] || fail 'workspace contains symlinks or special files'
for name in database.sqlite backup-report.json restore-report.json verify-report.json; do
    install -m 0600 -- "$work/$name" "$stage/$name"
done
cp -a --no-preserve=ownership -- "$work/objects" "$stage/objects"
# Reports are kept as private evidence. Never include config secrets or native homes.
printf 'format_version=1\nstarted_at_utc=%s\nsnapshot_at_utc=%s\nbinary_sha256=%s\ncreated_from_commit=%s\ninitial_hub_state=%s\nconsistency=offline-server-lock\n' \
    "$started" "$snapshot_at" "$binary_sha" "$commit" "$initial_state" > "$stage/manifest.txt"
printf 'format_version=1\n' > "$stage/COMPLETE"
(
    cd -- "$stage"
    sha256sum -- database.sqlite manifest.txt backup-report.json restore-report.json verify-report.json COMPLETE
    find objects -type f -print0 | sort -z | xargs -0 -r sha256sum --
) > "$stage/SHA256SUMS"
chmod -R go-rwx -- "$stage"
final="$backups/$(date -u +%Y%m%dT%H%M%SZ)-${stage##*.incomplete.}"
[[ ! -e $final && ! -L $final ]] || fail 'final backup name already exists'
mv -T --no-clobber -- "$stage" "$final"
[[ ! -e $stage ]] || fail 'backup was not published'
published=1
log "completed private backup: $final"
# COMPLETE is meaningful only in a final directory, never in .incomplete.*.
