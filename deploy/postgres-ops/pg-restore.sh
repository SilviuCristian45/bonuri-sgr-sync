#!/usr/bin/env bash
set -euo pipefail
source "$(dirname -- "$0")/common.sh"

usage() {
    cat <<'HELP'
Utilizare:
  sudo ./pg-restore.sh verify CALE_DUMP
  sudo ./pg-restore.sh test CALE_DUMP
  sudo ./pg-restore.sh new CALE_DUMP restore_NUME

verify verifică suma de control și cuprinsul arhivei. test restaurează
într-o bază temporară și o șterge la final. new păstrează noua bază.
Sunt acceptate arhivele locale, private, din /var/backups/postgresql-ops
și dumpul DB din /var/backups/bonuri-sync.
HELP
}

case ${1:-} in
    -h|--help) usage; exit 0 ;;
    verify|test) [[ $# -eq 2 ]] || { usage >&2; exit 2; } ;;
    new) [[ $# -eq 3 ]] || { usage >&2; exit 2; } ;;
    *) usage >&2; exit 2 ;;
esac
require_root

archive=$(realpath -e -- "$2") || die 'Arhiva nu există.'
folder=$(dirname -- "$archive")
root=$(dirname -- "$folder")
name=$(basename -- "$archive")
case $root in
    "$backup_root") [[ $name =~ ^[a-zA-Z_][a-zA-Z0-9_]{0,62}\.dump$ ]] || die 'Nume de arhivă neacceptat.' ;;
    "$bonuri_root") [[ $name == db.dump ]] || die 'Pentru Bonuri folosește db.dump.' ;;
    *) die 'Arhiva trebuie să provină dintr-un director local de backup acceptat.' ;;
esac
[[ $(basename -- "$folder") =~ ^[0-9]{8}T[0-9]{6}Z(-[0-9]{9})?$ ]] ||
    die 'Directorul arhivei trebuie să aibă numele unui backup publicat.'
manifest="$folder/SHA256SUMS"
for node in "$root" "$folder" "$archive" "$manifest"; do
    [[ -e $node && ! -L $node ]] || die "Cale absentă sau link simbolic: $node"
    check_private_root_path "$node"
done
[[ -f $archive && -f $manifest ]] || die 'Este nevoie de un dump și un SHA256SUMS obișnuite.'

expected=$(awk -v file="$name" '
    $2 == file || $2 == "*" file { hash=$1; matches++ }
    END { if (matches != 1) exit 1; print hash }
' "$manifest") || die 'SHA256SUMS trebuie să aibă exact o intrare pentru acest dump.'
[[ $expected =~ ^[a-fA-F0-9]{64}$ ]] || die 'Suma din manifest nu este validă.'
printf '%s  %s\n' "$expected" "$name" | (cd -- "$folder"; sha256sum --strict -c -)
pg pg_restore --list < "$archive" | awk 'NR <= 13 { print }'
[[ $1 != verify ]] || exit 0

case $1 in
    test) target="restore_check_$(date -u '+%Y%m%d_%H%M%S_%N')" ;;
    new) target=$3 ;;
esac
check_db_name "$target"
[[ $target =~ ^restore_[a-z0-9_]+$ ]] || die 'Ținta trebuie să înceapă cu restore_ și să aibă numai litere mici, cifre și _.'

cleanup_needed=0
cleanup() {
    local status=$?
    if (( cleanup_needed )); then
        if pg dropdb --no-password --maintenance-db="$maintenance_db" -- "$target"; then
            printf 'Baza de test sau restaurarea incompletă a fost ștearsă: %s\n' "$target"
        else
            printf 'Verifică manual baza temporară %s; ștergerea a eșuat.\n' "$target" >&2
            (( status != 0 )) || status=1
        fi
    fi
    exit "$status"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# CREATE DATABASE fails if the name already exists. In that case the trap
# cannot delete it, because cleanup_needed is set only after creation.
sql "$maintenance_db" --set=target="$target" <<'SQL'
CREATE DATABASE :"target" WITH TEMPLATE template0 ALLOW_CONNECTIONS false;
SQL
cleanup_needed=1
sql "$maintenance_db" --set=target="$target" <<'SQL'
REVOKE CONNECT ON DATABASE :"target" FROM PUBLIC;
ALTER DATABASE :"target" ALLOW_CONNECTIONS true;
SQL

pg pg_restore --no-password --exit-on-error --single-transaction \
    --no-tablespaces --dbname="$target" < "$archive"
sql "$target" -c "SELECT current_database(), count(*) AS user_tables FROM pg_class c JOIN pg_namespace n ON n.oid=c.relnamespace WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') AND n.nspname NOT LIKE 'pg_toast%';"

if [[ $1 == new ]]; then
    cleanup_needed=0
    printf 'Restaurarea a fost păstrată în %s. Conexiunile PUBLIC sunt revocate.\n' "$target"
else
    printf 'Restaurarea de test a reușit.\n'
fi
