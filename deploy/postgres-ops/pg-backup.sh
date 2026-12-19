#!/usr/bin/env bash
set -euo pipefail
source "$(dirname -- "$0")/common.sh"

usage() {
    cat <<'HELP'
Utilizare:
  sudo ./pg-backup.sh db NUME_BAZĂ
  sudo ./pg-backup.sh all
  sudo ./pg-backup.sh globals

all include bazele care acceptă conexiuni (fără șabloane) și globals.sql.
globals.sql include roluri și tablespaces, fără hashurile parolelor.
Fiecare dump are format custom. Scriptul nu șterge backupuri vechi.
HELP
}

case ${1:-} in
    -h|--help) usage; exit 0 ;;
    db) [[ $# -eq 2 ]] || { usage >&2; exit 2; }; check_db_name "$2" ;;
    all|globals) [[ $# -eq 1 ]] || { usage >&2; exit 2; } ;;
    *) usage >&2; exit 2 ;;
esac
require_root

install -d -o root -g root -m 0700 -- "$backup_root"
check_private_root_path "$backup_root"
exec 9>"$backup_root/.backup.lock"
flock -n 9 || die 'Un backup PostgreSQL este deja în curs.'

stamp=$(date -u '+%Y%m%dT%H%M%SZ-%N')
work=$(mktemp -d "$backup_root/.incomplete.XXXXXXXX")
out="$backup_root/$stamp"
trap 'rm -rf -- "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
files=()

dump_db() {
    local db=$1
    check_db_name "$db"
    printf 'Copiez baza %s\n' "$db" >&2
    pg pg_dump --no-password --format=custom --lock-wait-timeout=5s \
        --dbname="$db" > "$work/$db.dump"
    pg pg_restore --list < "$work/$db.dump" > /dev/null
    files+=("$db.dump")
}

dump_globals() {
    printf 'Copiez definițiile rolurilor și ale tablespace-urilor\n' >&2
    pg pg_dumpall --no-password --globals-only --no-role-passwords \
        --database="$maintenance_db" > "$work/globals.sql"
    files+=(globals.sql)
}

case $1 in
    db) dump_db "$2" ;;
    globals) dump_globals ;;
    all)
        db_list=$(sql "$maintenance_db" -Atc \
            'SELECT datname FROM pg_database WHERE NOT datistemplate AND datallowconn ORDER BY datname')
        [[ -n $db_list ]] || die 'Lista bazelor de date este goală.'
        while IFS= read -r db; do
            dump_db "$db"
        done <<< "$db_list"
        dump_globals
        ;;
esac

printf 'utc=%s\nhost=%s\nmode=%s\n' "$stamp" "$(hostname)" "$1" > "$work/INFO"
sql "$maintenance_db" -Atc 'SHOW server_version' >> "$work/INFO"
files+=(INFO)
(
    cd -- "$work"
    sha256sum -- "${files[@]}" > SHA256SUMS
    sha256sum --strict -c SHA256SUMS >&2
)
[[ ! -e $out ]] || die 'Există deja un backup pentru acest timestamp.'
mv -T -- "$work" "$out"
printf '%s\n' "$out"
