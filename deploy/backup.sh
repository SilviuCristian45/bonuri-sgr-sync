#!/usr/bin/env bash
set -euo pipefail

# Consistent backup for Bonuri Sync (PostgreSQL custom dump + blobs tar + SHA256SUMS + retention)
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

STAMP="$(date -u +%Y%m%dT%H%M%SZ)"
OUT="$BACKUP_ROOT/$STAMP"
mkdir -p "$OUT"

echo "[backup] Dumping PostgreSQL to $OUT/db.dump ..."
pg_dump --format=custom --no-owner --file="$OUT/db.dump" "$DATABASE_URL"

echo "[backup] Archiving blobs from $BLOBS_DIR to $OUT/blobs.tar ..."
tar -cf "$OUT/blobs.tar" -C "$BLOBS_DIR" .

echo "[backup] Generating SHA256SUMS ..."
(cd "$OUT" && sha256sum db.dump blobs.tar > SHA256SUMS)

echo "[backup] Applying retention ($RETENTION_DAYS days) in $BACKUP_ROOT ..."
find "$BACKUP_ROOT" -mindepth 1 -maxdepth 1 -type d -mtime +"$RETENTION_DAYS" -exec rm -rf {} +

echo "[backup] Done: $OUT"
