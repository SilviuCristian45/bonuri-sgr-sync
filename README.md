# Bonuri Garanție — Sync Server (`bonuri-sgr-sync`)

Server opțional de sincronizare **End-to-End Encrypted (Zero-Knowledge)** pentru aplicația mobilă **Bonuri Garanție**, scris în **Go** (`net/http` + `pgx/v5`) cu **PostgreSQL** pentru metadate/înregistrări criptate și **filesystem local** (fără S3) pentru imaginile criptate ale bonurilor.

- **Fără conturi, emailuri sau parole:** clientul derivă local un `authToken` prin HKDF-SHA256 și îl trimite în `Authorization: Bearer <base64url(authToken)>`. Serverul calculează `vault_id = hex(SHA256(authToken))` și nu stochează niciodată `authToken` sau cheia de criptare.
- **Un singur binar static** (~15 MB, pure Go, `CGO_ENABLED=0`), ~15–25 MB RAM la idle.
- **Self-hostable** atât bare-metal pe VPS (`systemd` + `PostgreSQL` + `Caddy`), cât și prin `Docker Compose`.

---

## Documentație detaliată

- **Swagger UI (interactiv):** `GET /docs` și specificația OpenAPI 3.0.3 la `GET /v1/openapi.yaml` ([`docs/openapi.yaml`](docs/openapi.yaml), activabil prin `ENABLE_DOCS=true`).
- **[Ghid de Dezvoltare & Arhitectură](docs/DEZVOLTARE.md)** — structura codului, setup local, comenzi zilnice, exemple `curl` `/v1`, invarianți critici și rețete de extindere.
- **[Ghid DevOps & Operare](docs/DEVOPS.md)** — referință `.env`, deploy bare-metal pe VPS + firewall + Caddy, Docker Compose, upgrade/rollback, backup automat, monitorizare și troubleshooting.
- **[Utilitare PostgreSQL pentru Oracle VPS](deploy/postgres-ops/GHID.md)** — backupuri logice, restaurări de test și comenzi de diagnostic.

---

## 1. Pornire rapidă cu Docker Compose

```bash
cp .env.example .env
# Editează .env (setează POSTGRES_PASSWORD și opțional SERVER_ACCESS_KEY)
docker compose up -d --build
```

Verificare:
```bash
curl http://localhost:8080/v1/health
```

---

## 2. Instalare Bare-Metal pe VPS (Ubuntu/Debian, fără Docker)

### 2.1 Compilare binar (inclusiv cross-compile de pe Windows)

Pe Windows PowerShell:
```powershell
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w" -o bonuri-sync ./cmd/server
```

Pe Linux:
```bash
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w" -o bonuri-sync ./cmd/server
```

### 2.2 Configurare PostgreSQL și utilizator sistem

```bash
sudo useradd --system --home /var/lib/bonuri-sync --shell /usr/sbin/nologin bonuri
sudo mkdir -p /var/lib/bonuri-sync/blobs /etc/bonuri-sync
sudo chown -R bonuri:bonuri /var/lib/bonuri-sync

sudo -u postgres psql <<'SQL'
CREATE USER bonuri WITH PASSWORD 'parola_puternica';
CREATE DATABASE bonuri_sync OWNER bonuri;
SQL
```

### 2.3 Instalare binar, `.env` și `systemd`

```bash
sudo install -m 0755 bonuri-sync /usr/local/bin/bonuri-sync
sudo cp .env.example /etc/bonuri-sync/bonuri-sync.env
sudo chmod 0600 /etc/bonuri-sync/bonuri-sync.env
sudo chown root:root /etc/bonuri-sync/bonuri-sync.env
# Editează /etc/bonuri-sync/bonuri-sync.env cu DATABASE_URL și setările dorite

sudo cp deploy/bonuri-sync.service /etc/systemd/system/bonuri-sync.service
sudo systemctl daemon-reload
sudo systemctl enable --now bonuri-sync
sudo systemctl status bonuri-sync
```

### 2.4 HTTPS automat cu Caddy

Copiază `deploy/Caddyfile.example` în `/etc/caddy/Caddyfile`, înlocuiește domeniul și reîncarcă Caddy:
```bash
sudo systemctl reload caddy
```

---

## 3. Comenzi CLI

| Flag | Descriere |
| :--- | :--- |
| *(fără flag)* | Rulează migrările SQL (idempotent) și pornește serverul HTTP + worker-ul zilnic de curățare TTL. |
| `--migrate` | Rulează doar migrările PostgreSQL încorporate în binar și iese. |
| `--verify-blobs` | Verifică fiecare rând din `blob_records` că există pe disc în `BLOBS_DIR` și are dimensiunea + SHA-256 valide. |
| `--version` | Afișează versiunea binarului și iese. |

---

## 4. Backup & Restore

- **Backup zilnic** (ex. `cron` la `03:00`):
  ```bash
  sudo chmod +x deploy/backup.sh deploy/restore.sh
  sudo deploy/backup.sh
  ```
  Generează `db.dump` (`pg_dump --format=custom`), `blobs.tar` și `SHA256SUMS` în `/var/backups/bonuri-sync/<timestamp>` și șterge backup-urile mai vechi de `RETENTION_DAYS` (implicit 14 zile).

- **Restore complet**:
  ```bash
  sudo deploy/restore.sh /var/backups/bonuri-sync/20261216T030000Z
  ```
  Verifică `SHA256SUMS`, oprește serviciul, restaurează Postgres și `BLOBS_DIR`, rulează `bonuri-sync --verify-blobs` și repornește serviciul.

---

## 5. Endpoint-uri HTTP (`/v1`)

| Metodă & Rută | Auth | Scop |
| :--- | :---: | :--- |
| `GET /v1/health` | Nu | Healthcheck DB (`SELECT 1`), versiune și limite server. |
| `POST /v1/vaults` | `Bearer` | Creează (idempotent) vault-ul pentru `vault_id` derivat din token. |
| `GET /v1/vault/status` | `Bearer` | Returnează `usedBytes`, `maxBytes`, `voucherCount`, `blobCount`, `latestSeq`. |
| `GET /v1/vault/changes?since=0&limit=200` | `Bearer` | Returnează item-urile criptate cu `seq > since` ordonate `ASC`, plus `latestSeq` și `hasMore`. |
| `POST /v1/vault/changes` | `Bearer` | Upsert batch cu rezolvare LWW (`updatedAtMs`) și secvență monotonă sub `SELECT ... FOR UPDATE`. |
| `PUT /v1/vault/blobs/{blobId}` | `Bearer` | Upload binar criptat (scriere atomică `.tmp` → rename + SHA-256 + cotă). |
| `GET /v1/vault/blobs/{blobId}` | `Bearer` | Download binar streaming cu verificare de apartenență în `blob_records`. |
| `DELETE /v1/vault/blobs/{blobId}` | `Bearer` | Șterge imaginea criptată din DB și de pe disc și scade `used_bytes`. |
| `DELETE /v1/vault` | `Bearer` | Șterge definitiv vault-ul (DB cascade + director blobs de pe disc). |

Dacă `SERVER_ACCESS_KEY` este setat în `.env`, toate endpoint-urile (cu excepția `GET /v1/health`) necesită și header-ul `X-Server-Key: <valoare>`.

---

## 6. Teste

```bash
go test ./...
```
