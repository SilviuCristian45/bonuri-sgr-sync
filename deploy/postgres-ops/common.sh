#!/usr/bin/env bash
# Shared settings for Oracle's local PostgreSQL cluster.
export LC_ALL=C
export PATH=/usr/sbin:/usr/bin:/sbin:/bin
umask 077

backup_root=/var/backups/postgresql-ops
bonuri_root=/var/backups/bonuri-sync
maintenance_db=postgres

die() {
    printf 'Eroare: %s\n' "$*" >&2
    exit 1
}

require_root() {
    [[ $EUID -eq 0 ]] || die 'Rulează scriptul cu sudo.'
}

check_db_name() {
    [[ $1 =~ ^[a-zA-Z_][a-zA-Z0-9_]{0,62}$ ]] ||
        die 'Numele bazei trebuie să aibă 1–63 de caractere ASCII, doar litere, cifre și _, și să înceapă cu literă sau _.'
}

pg() (
    cd /
    runuser -u postgres -- env -i PATH="$PATH" LC_ALL=C \
        PGHOST=/var/run/postgresql PGPORT=5432 PGUSER=postgres \
        PGCONNECT_TIMEOUT=5 PGPASSFILE=/nonexistent/pg-ops.pgpass "$@"
)

sql() {
    local db=$1
    shift
    pg psql -X --no-password -v ON_ERROR_STOP=1 --dbname="$db" "$@"
}

check_private_root_path() {
    local node=$1 info uid mode
    info=$(stat -c '%u %a' -- "$node") || die "Nu pot verifica permisiunile pentru $node."
    read -r uid mode <<< "$info"
    [[ $uid == 0 && $mode =~ ^[0-7]{3,4}$ ]] &&
        (( (8#$mode & 077) == 0 )) ||
        die "Calea trebuie să aparțină lui root și să fie privată: $node"
}
