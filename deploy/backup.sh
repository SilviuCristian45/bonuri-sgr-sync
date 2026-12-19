#!/usr/bin/env bash
set -euo pipefail
umask 077

# Backup for Bonuri Sync (PostgreSQL custom dump + blobs tar + SHA256SUMS + retention).
# Stop writers before running for a consistent snapshot across both stores.
# Usage: ENV_FILE=/etc/bonuri-sync/bonuri-sync.env BACKUP_ROOT=/var/backups/bonuri-sync ./backup.sh

ENV_FILE="${ENV_FILE:-/etc/bonuri-sync/bonuri-sync.env}"
BACKUP_ROOT="${BACKUP_ROOT:-/var/backups/bonuri-sync}"
RETENTION_DAYS="${RETENTION_DAYS:-14}"

if [[ -f "$ENV_FILE" ]]; then
    set -a
    # shellcheck disable=SC1090
    source "$ENV_FILE"
    set +a
fi

: "${DATABASE_URL:?DATABASE_URL must be set}"
: "${BLOBS_DIR:?BLOBS_DIR must be set}"
[[ "$RETENTION_DAYS" =~ ^[0-9]+$ ]]

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT="$BACKUP_ROOT/$STAMP"
mkdir -p "$BACKUP_ROOT"
exec 9>"$BACKUP_ROOT/.backup.lock"
flock -n 9
[[ ! -e "$OUT" ]]
WORK="$(mktemp -d "$BACKUP_ROOT/.incomplete.XXXXXXXX")"
trap 'rm -rf -- "$WORK"' EXIT

echo "[backup] Dumping PostgreSQL ..."
pg_dump --format=custom --no-owner --file="$WORK/db.dump" "$DATABASE_URL"

echo "[backup] Archiving blobs from $BLOBS_DIR ..."
tar --exclude='.blob-*.tmp' -cf "$WORK/blobs.tar" -C "$BLOBS_DIR" .

echo "[backup] Generating SHA256SUMS ..."
(cd "$WORK" && sha256sum db.dump blobs.tar > SHA256SUMS)
mv -T -- "$WORK" "$OUT"

echo "[backup] Applying retention ($RETENTION_DAYS days) in $BACKUP_ROOT ..."
find "$BACKUP_ROOT" -regextype posix-extended -mindepth 1 -maxdepth 1 -type d \
    -regex '.*/[0-9]{8}T[0-9]{6}Z' -mtime +"$RETENTION_DAYS" -exec rm -rf -- {} +

echo "[backup] Done: $OUT"
