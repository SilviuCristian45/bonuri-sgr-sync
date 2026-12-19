#!/usr/bin/env bash
set -euo pipefail
source "$(dirname -- "$0")/common.sh"

usage() {
    cat <<'HELP'
Utilizare:
  sudo ./pg-status.sh cluster
  sudo ./pg-status.sh databases
  sudo ./pg-status.sh roles
  sudo ./pg-status.sh tables NUME_BAZĂ
  sudo ./pg-status.sh extensions NUME_BAZĂ
  sudo ./pg-status.sh sessions
  sudo ./pg-status.sh locks
  sudo ./pg-status.sh analyze NUME_BAZĂ

analyze actualizează statisticile folosite de planificatorul SQL.
Celelalte comenzi afișează informații.
HELP
}

case ${1:-} in
    -h|--help) usage; exit 0 ;;
    cluster|databases|roles|sessions|locks) [[ $# -eq 1 ]] || { usage >&2; exit 2; } ;;
    tables|extensions|analyze) [[ $# -eq 2 ]] || { usage >&2; exit 2; }; check_db_name "$2" ;;
    *) usage >&2; exit 2 ;;
esac
require_root

case $1 in
    cluster)
        pg_lsclusters
        pg pg_isready -d "$maintenance_db"
        sql "$maintenance_db" -c 'SELECT version(), pg_postmaster_start_time(), pg_is_in_recovery();'
        df -h /var/lib/postgresql /var/backups
        ;;
    databases)
        sql "$maintenance_db" -c "
            SELECT datname AS database, pg_get_userbyid(datdba) AS owner,
                   pg_size_pretty(pg_database_size(datname)) AS size,
                   datallowconn AS allow_connections
            FROM pg_database
            WHERE NOT datistemplate
            ORDER BY pg_database_size(datname) DESC;"
        ;;
    roles)
        sql "$maintenance_db" -c '\du'
        ;;
    tables)
        sql "$2" -c "
            SELECT schemaname, relname, n_live_tup AS estimated_live_rows,
                   n_dead_tup AS estimated_dead_rows,
                   pg_size_pretty(pg_total_relation_size(relid)) AS total_size,
                   last_autovacuum, last_autoanalyze
            FROM pg_stat_user_tables
            ORDER BY pg_total_relation_size(relid) DESC;"
        ;;
    extensions)
        sql "$2" -c 'SELECT extname, extversion FROM pg_extension ORDER BY extname;'
        ;;
    sessions)
        sql "$maintenance_db" -c "
            SELECT pid, datname, usename, application_name, state, wait_event_type,
                   date_trunc('second', now() - xact_start) AS transaction_age
            FROM pg_stat_activity
            WHERE backend_type = 'client backend' AND pid <> pg_backend_pid()
            ORDER BY xact_start NULLS LAST, pid;"
        ;;
    locks)
        sql "$maintenance_db" -c "
            SELECT a.pid AS blocked_pid, a.datname, a.usename, blockers.pids AS blocking_pids,
                   a.wait_event, date_trunc('second', now() - a.query_start) AS query_age
            FROM pg_stat_activity AS a
            CROSS JOIN LATERAL (SELECT pg_blocking_pids(a.pid) AS pids) AS blockers
            WHERE cardinality(blockers.pids) > 0
            ORDER BY a.query_start;"
        ;;
    analyze)
        sql "$2" -c "SET lock_timeout = '5s'; SET statement_timeout = '15min';" -c 'ANALYZE;'
        ;;
esac
