# Ghid DevOps — Deploy, Operare, Backup & Troubleshooting (`bonuri-sgr-sync`)

Acest ghid descrie instalarea în producție (bare-metal pe VPS sau Docker Compose), securizarea, upgrade-urile, backup-ul/restore-ul și depanarea operațională.

---

## 1. Referință completă de configurare (`.env`)

| Variabilă | Default | Descriere |
| :--- | :---: | :--- |
| `LISTEN_ADDR` | `127.0.0.1:8080` | Adresa și portul HTTP. Pe Oracle, Caddy folosește `127.0.0.1:8085`. |
| `DATABASE_URL` | *(obligatoriu)* | Connection string PostgreSQL, ex. `postgres://bonuri:pass@localhost:5432/bonuri_sync?sslmode=disable`. |
| `BLOBS_DIR` | `./data/blobs` | Director local pentru imaginile criptate (`<BLOBS_DIR>/<vault[:2]>/<vault>/<blobId>.enc`). |
| `SERVER_ACCESS_KEY` | `""` | Dacă este setat, cere header-ul `X-Server-Key` pe toate rutele protejate (ideal pentru instanțe private). |
| `REGISTRATION_OPEN` | `true` | `false` blochează crearea de vault-uri noi (`403`), dar vault-urile existente continuă să funcționeze. |
| `MAX_VAULT_MB` | `50` | Cotă maximă per vault în MB (`0` = nelimitat). |
| `MAX_BLOB_KB` | `2048` | Dimensiune maximă per imagine criptată în KiB. `0` folosește plafonul de 32 MiB. |
| `MAX_TOTAL_MB` | `4096` | Cotă totală în MiB pentru datele criptate contabilizate. Lasă spațiu separat pentru WAL, indici, fișiere temporare și backupuri. |
| `MAX_VAULTS` | `1000` | Număr maxim de vault-uri în instanță. |
| `MAX_BLOBS_PER_VAULT` | `2000` | Număr maxim de imagini criptate per vault. |
| `MAX_VOUCHERS_PER_VAULT` | `1000` | Număr maxim de bonuri per vault (`0` = nelimitat). |
| `MAX_CHANGES_BATCH` | `200` | Număr maxim de item-uri per request `GET`/`POST /v1/vault/changes`. |
| `MAX_PAYLOAD_KB` | `64` | Dimensiune maximă per bon JSON criptat în KiB. Produsul cu `MAX_CHANGES_BATCH` trebuie să încapă în 16 MiB. |
| `INACTIVE_TTL_DAYS` | `540` | Șterge automat vault-urile inactive de peste N zile (rulează zilnic; `0` = dezactivat). |
| `RATE_LIMIT_RPS` | `10` | Cereri/secundă per IP și per `vault_id` (`0` = dezactivat). |
| `RATE_LIMIT_BURST` | `30` | Burst permis de token-bucket. |
| `TRUST_PROXY` | `false` | Activează doar cu un proxy pe loopback care setează sau adaugă IP-ul clientului la dreapta în `X-Forwarded-For`. |
| `CORS_ALLOWED_ORIGIN` | `""` | Origine permisă CORS (lasă gol dacă folosești doar aplicația mobilă). |
| `ENABLE_DOCS` | `false` | `true` expune Swagger UI interactiv la `/docs` și specificația OpenAPI la `/v1/openapi.yaml`. |

### Profiluri recomandate

- **Instanță publică (multi-utilizator):**
  `REGISTRATION_OPEN=true`, `SERVER_ACCESS_KEY=`, `MAX_VAULT_MB=50`, `MAX_BLOB_KB=2048`, `MAX_VOUCHERS_PER_VAULT=1000`, `INACTIVE_TTL_DAYS=540`, `RATE_LIMIT_RPS=10`, `TRUST_PROXY=true`.
- **Instanță privată / familie (self-hosted):**
  `SERVER_ACCESS_KEY=<secret_generat_cu_openssl_rand_hex_32>`, `MAX_VAULT_MB=0`, `MAX_VOUCHERS_PER_VAULT=0`, `INACTIVE_TTL_DAYS=0`, `TRUST_PROXY=true`.

---

## 2. Deploy Bare-Metal pe VPS (Ubuntu/Debian, fără Docker)

Consum estimat: **~15–25 MB RAM** pentru `bonuri-sync` + ~50–100 MB pentru PostgreSQL (funcționează confortabil pe cel mai mic VPS de 1 vCPU / 1 GB RAM).

### 2.1 Pregătire server & Firewall

```bash
sudo apt update && sudo apt install -y postgresql caddy ufw

# Firewall: permite doar SSH, HTTP și HTTPS
sudo ufw allow OpenSSH
sudo ufw allow 80/tcp
sudo ufw allow 443/tcp
sudo ufw enable
```

### 2.2 PostgreSQL & utilizator sistem

```bash
sudo useradd --system --home /var/lib/bonuri-sync --shell /usr/sbin/nologin bonuri
sudo mkdir -p /var/lib/bonuri-sync/blobs /etc/bonuri-sync /var/backups/bonuri-sync
sudo chown -R bonuri:bonuri /var/lib/bonuri-sync

# Generează o parolă puternică pentru DB
DB_PASS=$(openssl rand -base64 24 | tr -d '/+=')

sudo -u postgres psql <<SQL
CREATE USER bonuri WITH PASSWORD '${DB_PASS}';
CREATE DATABASE bonuri_sync OWNER bonuri;
SQL
```

### 2.3 Instalare binar, configurare și `systemd`

Copiază binarul compilat (`bonuri-sync`) pe VPS (de ex. cu `scp bonuri-sync user@vps:/tmp/`):

```bash
sudo install -m 0755 /tmp/bonuri-sync /usr/local/bin/bonuri-sync
rm -f /tmp/bonuri-sync

sudo cp .env.example /etc/bonuri-sync/bonuri-sync.env
sudo chmod 0600 /etc/bonuri-sync/bonuri-sync.env
sudo chown root:root /etc/bonuri-sync/bonuri-sync.env
```

Editează `/etc/bonuri-sync/bonuri-sync.env`:
- setează `LISTEN_ADDR=127.0.0.1:8080` (ca să nu expui portul direct pe internet, ci doar prin Caddy);
- setează `DATABASE_URL=postgres://bonuri:<DB_PASS>@127.0.0.1:5432/bonuri_sync?sslmode=disable`;
- setează `TRUST_PROXY=true`.

Instalează și pornește unitatea `systemd`:

```bash
sudo cp deploy/bonuri-sync.service /etc/systemd/system/bonuri-sync.service
sudo systemctl daemon-reload
sudo systemctl enable --now bonuri-sync
sudo systemctl status bonuri-sync
```

> Unitatea `deploy/bonuri-sync.service` include izolare `systemd` (`NoNewPrivileges=true`, `ProtectSystem=strict`, `ProtectHome=true`, `ReadWritePaths=/var/lib/bonuri-sync/blobs`).

### 2.4 Reverse Proxy HTTPS automat (Caddy)

Editează `/etc/caddy/Caddyfile` (vezi `deploy/Caddyfile.example`):

```caddyfile
sync.domeniul-tau.ro {
    encode zstd gzip
    reverse_proxy 127.0.0.1:8080
}
```

Reîncarcă Caddy și verifică healthcheck-ul:
```bash
sudo systemctl reload caddy
curl -s https://sync.domeniul-tau.ro/v1/health
```

---

## 3. Deploy cu Docker Compose

```bash
git clone https://github.com/SilviuCristian45/bonuri-sgr-sync.git
cd bonuri-sgr-sync
cp .env.example .env
# Editează .env: setează POSTGRES_PASSWORD (obligatoriu) și opțional SERVER_ACCESS_KEY
docker compose up -d --build
```

Verificare:
```bash
docker compose ps
curl -s http://localhost:8080/v1/health
```

Datele persistente sunt păstrate în:
- `./pgdata` — baza de date PostgreSQL 17;
- `./blobs` — imaginile criptate.

Portul Compose este publicat pe loopback. Pentru acces extern, pune un reverse proxy TLS pe gazdă. Aplicația din container folosește IP-ul conexiunii de la Docker pentru limitare. Configurează limitarea per client la proxy dacă instanța deservește trafic public prin acest aranjament.

---

## 4. Procedură de Upgrade (Release nou)

### Bare-Metal
1. **Backup preventiv:**
   ```bash
   sudo /opt/bonuri-sync/backup.sh
   ```
2. **Păstrează binarul anterior pentru rollback rapid și instalează noua versiune:**
   ```bash
   sudo cp /usr/local/bin/bonuri-sync /usr/local/bin/bonuri-sync.prev
   sudo install -m 0755 /tmp/bonuri-sync-new /usr/local/bin/bonuri-sync
   sudo systemctl restart bonuri-sync
   ```
   *(Migrările SQL încorporate rulează automat și idempotent la pornire.)*
3. **Verificare:**
   ```bash
   curl -s https://sync.domeniul-tau.ro/v1/health
   journalctl -u bonuri-sync -n 50 --no-pager
   ```
4. **Rollback (dacă e necesar):**
   ```bash
   sudo mv /usr/local/bin/bonuri-sync.prev /usr/local/bin/bonuri-sync
   sudo systemctl restart bonuri-sync
   ```

### Docker Compose
```bash
git pull
docker compose up -d --build
docker compose logs -f --tail=50 bonuri-sync
```

---

## 5. Backup automat & Disaster Recovery

### 5.1 Programare backup automat (`systemd timer` săptămânal — recomandat, sau `cron`)

#### Varianta A: `systemd timer` săptămânal (folosită în producție pe VPS)

1. Instalează scriptul și directorul de backup:
   ```bash
   sudo install -m 0750 -o root -g bonuri deploy/backup.sh /usr/local/bin/bonuri-sync-backup.sh
   sudo mkdir -p /var/backups/bonuri-sync
   sudo chown root:bonuri /var/backups/bonuri-sync
   sudo chmod 0700 /var/backups/bonuri-sync
   ```

2. Creează `/etc/systemd/system/bonuri-sync-backup.service`:
   ```ini
   [Unit]
   Description=Bonuri Sync Weekly Backup (PostgreSQL + encrypted blobs)
   After=postgresql.service

   [Service]
   Type=oneshot
   Environment=ENV_FILE=/etc/bonuri-sync/bonuri-sync.env
   Environment=BACKUP_ROOT=/var/backups/bonuri-sync
   Environment=RETENTION_DAYS=30
   ExecStart=/usr/local/bin/bonuri-sync-backup.sh
   ```

3. Creează `/etc/systemd/system/bonuri-sync-backup.timer` (Duminică la `03:30 UTC`, retenție 30 zile ≈ 4 backup-uri):
   ```ini
   [Unit]
   Description=Weekly backup timer for Bonuri Sync

   [Timer]
   OnCalendar=Sun *-*-* 03:30:00
   Persistent=true

   [Install]
   WantedBy=timers.target
   ```

4. Activează timer-ul și verifică:
   ```bash
   sudo systemctl daemon-reload
   sudo systemctl enable --now bonuri-sync-backup.timer
   systemctl list-timers bonuri-sync-backup.timer

   # Rulare manuală la cerere + loguri:
   sudo systemctl start bonuri-sync-backup.service
   sudo journalctl -u bonuri-sync-backup.service -n 30 --no-pager
   ```

#### Varianta B: `cron` zilnic (alternativă)

Instalează scripturile din `deploy/`:
```bash
sudo mkdir -p /opt/bonuri-sync
sudo install -m 0750 deploy/backup.sh /opt/bonuri-sync/backup.sh
sudo install -m 0750 deploy/restore.sh /opt/bonuri-sync/restore.sh
```

Adaugă în `crontab` (`sudo crontab -e`) rulare zilnică la 03:00 UTC:
```cron
0 3 * * * ENV_FILE=/etc/bonuri-sync/bonuri-sync.env BACKUP_ROOT=/var/backups/bonuri-sync RETENTION_DAYS=14 /opt/bonuri-sync/backup.sh >> /var/log/bonuri-sync-backup.log 2>&1
```

*(Opțional — copie offsite)*: sincronizează `/var/backups/bonuri-sync` într-un bucket extern sau alt server cu `rclone sync /var/backups/bonuri-sync remote:bonuri-backups` (datele sunt deja criptate E2EE de aplicația mobilă).

Scriptul publică directorul final după generarea dumpului, arhivei și sumelor de verificare. Pentru o captură coerentă a bazei și a bloburilor, oprește scrierile în ambele pe durata backupului. Timerul obișnuit creează un backup online.

### 5.2 Restore & verificare integritate

```bash
sudo /opt/bonuri-sync/restore.sh /var/backups/bonuri-sync/20261216T030000Z
```

Ce face scriptul automat:
1. Verifică `SHA256SUMS` pentru `db.dump` și `blobs.tar`.
2. Oprește serviciul `bonuri-sync`.
3. Restaurează baza de date (`pg_restore --clean --if-exists`).
4. Restaurează `BLOBS_DIR` și permisiunile `bonuri:bonuri`.
5. Rulează `bonuri-sync --verify-blobs` pentru a confirma că fiecare `blob_id` din DB există pe disc cu dimensiune și SHA-256 valide.
6. Repornește serviciul `bonuri-sync`.

---

## 6. Monitorizare, Loguri & Interogări utile

### Loguri
```bash
# Bare-metal (systemd)
journalctl -u bonuri-sync -f

# Docker
docker compose logs -f bonuri-sync
```

### Healthcheck extern
Configurează un monitor HTTP (ex. Uptime Kuma / Healthchecks.io) pe `GET https://sync.domeniul-tau.ro/v1/health`:
- `200 OK` + `"status":"ok"` → serverul și PostgreSQL sunt sănătoase;
- `503 Service Unavailable` → baza de date nu răspunde.

### Interogări SQL utile de administrare

```sql
-- Statistici generale
SELECT
    COUNT(*) AS total_vaults,
    COALESCE(SUM(used_bytes) / (1024 * 1024), 0) AS total_used_mb,
    COUNT(*) FILTER (WHERE last_seen_at > NOW() - INTERVAL '30 days') AS active_30d
FROM vaults;

-- Top 10 vault-uri după spațiu ocupat (complet anonime)
SELECT left(vault_id, 12) AS vault_prefix,
       round(used_bytes / 1048576.0, 2) AS used_mb,
       latest_seq,
       last_seen_at
FROM vaults
ORDER BY used_bytes DESC
LIMIT 10;

-- Verificare migrări aplicate
SELECT * FROM schema_migrations ORDER BY applied_at;
```

Verificare spațiu pe disc pentru blobs:
```bash
du -sh /var/lib/bonuri-sync/blobs
```

---

## 7. Troubleshooting

| Simptom | Cauză probabilă | Rezolvare |
| :--- | :--- | :--- |
| Serverul iese la startup cu `postgres_connect_failed` | `DATABASE_URL` greșit sau PostgreSQL nu rulează | Verifică `systemctl status postgresql` și testează conexiunea cu `psql "$DATABASE_URL" -c "SELECT 1"`. |
| `blobfs_init_failed` / `permission denied` la upload | Utilizatorul `bonuri` nu are drept de scriere pe `BLOBS_DIR` | Rulează `sudo chown -R bonuri:bonuri /var/lib/bonuri-sync/blobs` și verifică `ReadWritePaths` în `bonuri-sync.service`. |
| Mulți utilizatori primesc `429 rate_limited` simultan | Proxy-ul local este singurul IP văzut de aplicație sau tabela de limitare a ajuns la capacitate | Verifică configurația proxy conform referinței `TRUST_PROXY` și sursa traficului. |
| Clientul primește `401 invalid_server_key` | `SERVER_ACCESS_KEY` este setat pe server, dar lipsește sau diferă în aplicație | Verifică valoarea din `.env` și header-ul `X-Server-Key` configurat pe client. |
| Clientul primește `413 blob_too_large` | Imaginea criptată depășește `MAX_BLOB_KB` | Crește `MAX_BLOB_KB` (ex. `4096`) în `.env` și repornește serviciul. |
| Clientul primește `507 quota_exceeded` | Vault-ul a atins `MAX_VAULT_MB` | Utilizatorul poate șterge bonuri/imagini vechi sau administratorul poate mări `MAX_VAULT_MB`. |
| `--verify-blobs` raportează fișiere lipsă după migrare VPS | `BLOBS_DIR` nu a fost copiat complet sau are permisiuni greșite | Re-sincronizează `BLOBS_DIR` din backup (`restore.sh`) și verifică `chown -R bonuri:bonuri`. |
