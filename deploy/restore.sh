#!/usr/bin/env bash
set -euo pipefail

# Full restore for Bonuri Sync (stops service, verifies checksums, restores Postgres + blobs, verifies blobs, restarts service)
# Usage: sudo ./restore.sh /var/backups/bonuri-sync/20261216T030000Z

if [[ $# -lt 1 ]]; then
    echo "Usage: $0 <backup-dir>" >&2
    exit 1
fi

IN="$1"
ENV_FILE="${ENV_FILE:-/etc/bonuri-sync/bonuri-sync.env}"
SERVICE_NAME="${SERVICE_NAME:-bonuri-sync}"
SERVICE_USER="${SERVICE_USER:-bonuri}"
BIN_PATH="${BIN_PATH:-/usr/local/bin/bonuri-sync}"

if [[ ! -d "$IN" ]]; then
    echo "Backup directory not found: $IN" >&2
    exit 1
fi

if [[ -f "$ENV_FILE" ]]; then
    set -a
    # shellcheck disable=SC1090
    source "$ENV_FILE"
    set +a
fi

: "${DATABASE_URL:?DATABASE_URL must be set}"
: "${BLOBS_DIR:?BLOBS_DIR must be set}"

echo "[restore] Verifying SHA256SUMS ..."
(cd "$IN" && sha256sum -c SHA256SUMS)

echo "[restore] Stopping $SERVICE_NAME ..."
systemctl stop "$SERVICE_NAME" || true

echo "[restore] Restoring PostgreSQL ..."
pg_restore --clean --if-exists --no-owner --dbname="$DATABASE_URL" "$IN/db.dump"

echo "[restore] Restoring blobs to $BLOBS_DIR ..."
rm -rf "$BLOBS_DIR"
mkdir -p "$BLOBS_DIR"
tar -xf "$IN/blobs.tar" -C "$BLOBS_DIR"
chown -R "$SERVICE_USER:$SERVICE_USER" "$BLOBS_DIR"

if [[ -x "$BIN_PATH" ]]; then
    echo "[restore] Verifying blob integrity against PostgreSQL ..."
    sudo -u "$SERVICE_USER" env DATABASE_URL="$DATABASE_URL" BLOBS_DIR="$BLOBS_DIR" "$BIN_PATH" --verify-blobs
fi

echo "[restore] Starting $SERVICE_NAME ..."
systemctl start "$SERVICE_NAME"
echo "[restore] Restore complete."
