# Operațiuni PostgreSQL pe Oracle VPS

Serverul are clusterul PostgreSQL 12/main, pe socket local, portul 5432.
Scripturile folosesc autentificarea locală ca utilizatorul de sistem postgres.
Nu trebuie să cauți sau să copiezi parolele aplicațiilor.

~~~bash
ssh oracle
cd /home/ubuntu/postgres-ops
less GHID.md
sudo ./pg-status.sh cluster
sudo ./pg-status.sh databases
~~~

## Backup

~~~bash
sudo ./pg-backup.sh db bonuri_sync
sudo ./pg-backup.sh all
sudo ./pg-backup.sh globals
sudo ls -lt /var/backups/postgresql-ops
df -h /var/backups
~~~

Comanda afișează la final calea directorului creat. Copiază calea reală în exemplele de restaurare.
Comanda all salvează bazele care acceptă conexiuni, fără baze șablon, și un fișier globals.sql.
Fiecare dump este o captură coerentă a bazei sale. Bazele diferite sunt capturate la momente diferite.
Fișierul globals.sql cuprinde roluri, apartenențe și tablespaces fără hashurile parolelor. Pentru recuperarea pe un cluster nou trebuie configurate separat parolele și căile de tablespace. Citește SQL-ul și rezolvă conflictele de roluri înainte de a-l importa pe un cluster de recuperare.

Arhivele sunt accesibile doar lui root. Scriptul publică directorul după verificarea sumelor și nu șterge backupurile vechi. Verifică periodic spațiul și păstrează o copie criptată în afara VPS-ului pentru cazul în care pierzi discul. Aceste comenzi sunt manuale. Timer-ele existente continuă să opereze independent.

Pentru **Bonuri**, dumpul SQL conține metadatele și bonurile criptate din PostgreSQL. Imaginile sunt în /var/lib/bonuri-sync/blobs. Pentru recuperarea completă, folosește copia dedicată din /var/backups/bonuri-sync, cu db.dump, blobs.tar și SHA256SUMS din același director. Verifică și arhiva de bloburi. Procedura completă implică oprirea scrierilor și verificarea bloburilor după restore. Pentru un backup sincronizat în timpul unei ferestre de mentenanță se oprește aplicația cât timp se capturează baza și fișierele.

## Verificare și restaurare

~~~bash
sudo ls -lt /var/backups/postgresql-ops
# Înlocuiește TIMESTAMP cu directorul listat.
DUMP=/var/backups/postgresql-ops/TIMESTAMP/bonuri_sync.dump
sudo ./pg-restore.sh verify "$DUMP"
sudo ./pg-restore.sh test "$DUMP"
sudo ./pg-restore.sh new "$DUMP" restore_bonuri_20261219
sudo ./pg-status.sh tables restore_bonuri_20261219
sudo -u postgres psql -X -v ON_ERROR_STOP=1 -d restore_bonuri_20261219
~~~

Pentru a verifica partea SQL din backupul dedicat Bonuri, folosește
/var/backups/bonuri-sync/TIMESTAMP/db.dump. Comanda verify validează doar dumpul indicat. Pentru a verifica și arhiva de bloburi dintr-un backup dedicat, rulează:

~~~bash
sudo sh -ec 'cd "$1"; sha256sum --strict -c SHA256SUMS' sh /var/backups/bonuri-sync/TIMESTAMP
~~~

- verify verifică suma SHA-256 și citește inventarul de obiecte din arhivă.
- test importă într-o bază temporară cu prefixul restore_check_, raportează numărul de tabele și o șterge la final. Dacă mai există o conexiune administrativă sau procesul a fost terminat forțat, verifică numele exact din lista bazelor înainte de curățare.
- new păstrează o bază nouă cu prefixul restore_. O țintă existentă produce eroare. Importul este tranzacțional, iar scriptul curăță ținta pe care a creat-o dacă importul eșuează.
- Restore-ul păstrează proprietarii obiectelor și granturile din arhivă. Baza nouă aparține lui postgres, conectarea prin grantul implicit PUBLIC este revocată, iar obiectele sunt restaurate în tablespace-ul implicit. Rolurile și extensiile necesare trebuie să existe.
- Restaurează numai arhive din surse în care ai încredere. Restaurarea rulează ca postgres, iar o arhivă poate conține SQL executabil.
- Pentru recuperarea unei aplicații, verifică datele în copia restaurată. Planifică apoi oprirea aplicației, un backup final al bazei curente și mutarea conexiunii aplicației. Confirmă owner-ul bazei, dreptul CONNECT, accesul la scheme și extensiile înainte de repornire. Păstrează baza originală pentru revenire. Pentru Bonuri, recuperează și bloburile din copia corespunzătoare înainte de a porni aplicația.

## Diagnostic uzual

~~~bash
sudo ./pg-status.sh cluster
sudo ./pg-status.sh databases
sudo ./pg-status.sh roles
sudo ./pg-status.sh tables bonuri_sync
sudo ./pg-status.sh extensions bonuri_sync
sudo ./pg-status.sh sessions
sudo ./pg-status.sh locks
sudo systemctl status postgresql@12-main --no-pager
sudo journalctl -u postgresql@12-main -n 50 --no-pager
sudo tail -n 50 /var/log/postgresql/postgresql-12-main.log
systemctl list-timers --all | grep -i backup
~~~

Pentru un blocaj, compară blocked_pid cu blocking_pids și identifică aplicația și vârsta tranzacției în sessions. Abia după ce ai confirmat PID-ul și impactul, poți anula interogarea din psql cu SELECT pg_cancel_backend(12345);. Anularea unei interogări nu închide sesiunea. Pentru o sesiune idle in transaction, închiderea ei cu pg_terminate_backend revine asupra tranzacției deschise și trebuie coordonată cu aplicația.

## Consola psql

~~~bash
sudo -u postgres psql -X -v ON_ERROR_STOP=1 -d bonuri_sync
~~~

~~~text
\conninfo          conexiunea curentă
\l+                baze și dimensiuni
\dn+               scheme și drepturi
\dt *.*            tabele pe scheme
\d+ public.vaults  structura unui tabel
\di+               indici și dimensiuni
\du                roluri
\dx                extensii
\q                 ieșire
~~~

~~~sql
SELECT current_database(), current_user;
SHOW server_version;
SELECT pg_size_pretty(pg_database_size(current_database()));
SELECT pg_size_pretty(pg_total_relation_size('public.vaults'));
SELECT count(*) FROM public.vaults;
~~~

Pentru a verifica un fișier cu interogări de citire, folosește o tranzacție explicită BEGIN READ ONLY, urmată de interogări și ROLLBACK. Pentru un UPDATE sau DELETE, verifică întâi filtrul prin SELECT și uită-te la numărul de rânduri afectate în tranzacție înainte să alegi COMMIT. La erori într-o tranzacție interactivă, rulează ROLLBACK înainte de a continua. Un COUNT(*) pe un tabel mare poate fi costisitor. pg-status.sh tables afișează estimările.

## Bază nouă, rol dedicat și export punctual

Alege nume noi pentru un serviciu nou. Parola se introduce la prompt, fără a apărea în comanda shell.

~~~bash
sudo -u postgres createuser --login --no-superuser --no-createdb --no-createrole --pwprompt app_nou
sudo -u postgres createdb --owner=app_nou db_nou
sudo -u postgres psql -X -v ON_ERROR_STOP=1 -d postgres
~~~

În psql, folosește \du app_nou și \l+ db_nou pentru verificare sau \password app_nou pentru rotația parolei. La rotație, actualizează și configurația serviciului care folosește rolul, în aceeași fereastră de mentenanță.

Pentru un export punctual, \copy scrie în filesystemul clientului psql. Alege doar coloanele necesare și un director privat accesibil utilizatorului care rulează clientul. Fișierul CSV poate conține date sensibile. De exemplu, din bonuri_sync se pot exporta doar statistici agregate, fără identificatori:

~~~sql
\copy (SELECT count(*) AS total_vaults, coalesce(sum(used_bytes), 0) AS total_bytes FROM public.vaults) TO STDOUT WITH (FORMAT csv, HEADER true)
~~~

După ce ai terminat verificarea unei copii păstrate cu modul new, o poți șterge explicit. Verifică numele exact, iar apoi confirmă la prompt:

~~~bash
sudo ./pg-status.sh databases
sudo -u postgres dropdb --interactive --maintenance-db=postgres -- restore_bonuri_20261219
~~~

## Statistici și întreținere

~~~bash
sudo ./pg-status.sh analyze bonuri_sync
~~~

Pentru un singur tabel, în psql:

~~~sql
SET lock_timeout = '5s';
SET statement_timeout = '15min';
VACUUM (ANALYZE) public.vaults;
RESET lock_timeout;
RESET statement_timeout;
~~~

Autovacuum se ocupă de întreținerea obișnuită. VACUUM se execută în afara unei tranzacții explicite. VACUUM FULL blochează tabelul și îl rescrie. Pentru verificarea planului folosește EXPLAIN înainte de EXPLAIN ANALYZE. Varianta ANALYZE execută interogarea.

## Referințe PostgreSQL

- [pg_dump](https://www.postgresql.org/docs/12/app-pgdump.html)
- [pg_dumpall](https://www.postgresql.org/docs/12/app-pg-dumpall.html)
- [pg_restore](https://www.postgresql.org/docs/12/app-pgrestore.html)
- [psql](https://www.postgresql.org/docs/12/app-psql.html)
