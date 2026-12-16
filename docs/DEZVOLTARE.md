# Ghid de Dezvoltare, Arhitectură și Mentenanță (`bonuri-sgr-sync`)

Acest ghid acoperă structura codului, rularea și testarea locală, contractul HTTP `/v1`, invarianții critici și rețetele pas-cu-pas pentru extinderea serviciului.

---

## 1. Arhitectura proiectului și harta fișierelor

Serviciul este un monolit Go mic, explicit, fără framework-uri grele și fără CGO:

```text
bonuri-sgr-sync/
├── cmd/server/main.go             # Entrypoint, CLI flags (--migrate, --verify-blobs, --version),
│                                  # graceful shutdown, goroutine TTL cleanup
├── migrations/
│   ├── embed.go                   # //go:embed *.sql (încorporare migrări în binar)
│   └── 001_init.sql               # Schema inițială PostgreSQL (vaults, voucher_records, blob_records)
├── internal/
│   ├── config/config.go           # Parsare variabile din OS env + opțional .env local
│   ├── store/
│   │   ├── postgres.go            # Pool pgx/v5, migrator, tranzacții vaults/changes/blobs
│   │   ├── blobfs.go              # Stocare atomică pe disc (Stage -> Commit/Abort) + SHA-256
│   │   └── blobfs_test.go         # Teste unitare filesystem, limite și anti path-traversal
│   └── api/
│       ├── router.go              # ServeMux (Go 1.22+), interfața MetadataStore, middleware
│       ├── auth.go                # X-Server-Key (constant-time) + derivare vault_id din Bearer
│       ├── ratelimit.go           # Token-bucket rate limiter per IP și per vault_id
│       ├── handlers_vault.go      # /v1/health, /v1/vaults, /v1/vault/status, /v1/vault/changes, DELETE
│       ├── handlers_blobs.go      # PUT / GET / DELETE /v1/vault/blobs/{blobId}
│       └── api_test.go            # Teste end-to-end HTTP API cu memStore in-memory
├── deploy/                        # Unit systemd, Caddyfile, scripturi backup/restore
├── Dockerfile                     # Multi-stage build (binar static ~11-15 MB)
└── docker-compose.yml             # Stack local/self-hosted: bonuri-sync + postgres:17-alpine
```

### Fluxul unei cereri HTTP

```text
Request
  └─▶ recoverMiddleware (prinde panic -> 500 JSON)
        └─▶ loggingMiddleware (log structurat slog: method, path, status, bytes, duration_ms)
              └─▶ corsMiddleware (doar dacă CORS_ALLOWED_ORIGIN != "")
                    └─▶ ipRateLimitMiddleware (skip pe /v1/health; folosește X-Forwarded-For dacă TRUST_PROXY=true)
                          └─▶ ServeMux (routing Go 1.22+ cu metodă și path params)
                                ├─ GET /v1/health (public)
                                └─ Rute protejate:
                                     └─▶ requireServerKey (dacă SERVER_ACCESS_KEY != "")
                                           └─▶ requireAuth (Bearer base64url -> vault_id = hex(SHA256(raw)) + vault rate-limit)
                                                 └─▶ Handler (PostgresStore + BlobFS)
```

---

## 2. Setup local de dezvoltare

### Cerințe
- **Go 1.24+** (recomandat versiunea din `go.mod`).
- **PostgreSQL 16/17** local sau prin Docker.

### Pornirea rapidă a PostgreSQL local cu Docker

```bash
docker run --name bonuri-pg-dev \
  -e POSTGRES_USER=bonuri \
  -e POSTGRES_PASSWORD=devpass \
  -e POSTGRES_DB=bonuri_sync \
  -p 5432:5432 \
  -d postgres:17-alpine
```

Creează `.env` în rădăcina proiectului (este ignorat de `.gitignore`):

```env
LISTEN_ADDR=:8080
DATABASE_URL=postgres://bonuri:devpass@localhost:5432/bonuri_sync?sslmode=disable
BLOBS_DIR=./data/blobs
SERVER_ACCESS_KEY=
REGISTRATION_OPEN=true
MAX_VAULT_MB=50
MAX_BLOB_KB=2048
INACTIVE_TTL_DAYS=0
RATE_LIMIT_RPS=0
```

> **Notă:** `config.Load()` încarcă `.env` doar pentru cheile care **nu** sunt deja definite în mediul OS. Variabilele de mediu ale procesului au întotdeauna prioritate.

### Comenzi zilnice

**Windows PowerShell:**
```powershell
# Pornire server local (aplică automat migrările SQL la startup)
go run ./cmd/server

# Rulare doar migrări
go run ./cmd/server --migrate

# Audit integritate blobs (DB vs. disc)
go run ./cmd/server --verify-blobs

# Analiză statică + teste
go vet ./...
go test -v ./...

# Build binar Windows
go build -o bonuri-sync.exe ./cmd/server

# Cross-compile binar static Linux amd64 (pentru VPS)
$env:CGO_ENABLED="0"; $env:GOOS="linux"; $env:GOARCH="amd64"
go build -trimpath -ldflags="-s -w -X bonuri-sgr-sync/internal/config.Version=1.0.0" -o bonuri-sync ./cmd/server
```

**Linux / macOS (Bash):**
```bash
go run ./cmd/server
go vet ./...
go test -race -v ./...

# Cross-compile Linux amd64 sau arm64 (ex. Raspberry Pi / Hetzner CAX)
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -trimpath -ldflags="-s -w -X bonuri-sgr-sync/internal/config.Version=1.0.0" -o bonuri-sync ./cmd/server
CGO_ENABLED=0 GOOS=linux GOARCH=arm64 go build -trimpath -ldflags="-s -w -X bonuri-sgr-sync/internal/config.Version=1.0.0" -o bonuri-sync-arm64 ./cmd/server
```

---

## 3. Contract HTTP API (`/v1`) & Testare manuală cu `curl`

### Autentificare
- Clientul derivă `authToken` (32 bytes) prin `HKDF-SHA256` și îl trimite ca:
  `Authorization: Bearer <base64url(authToken)>` (cu sau fără padding `=`).
- Serverul decodează base64url (acceptă între 16 și 128 bytes raw) și calculează:
  `vault_id = hex(SHA256(authToken))` (64 caractere hex lowercase).
- Dacă `SERVER_ACCESS_KEY` este setat pe server, toate rutele (cu excepția `GET /v1/health`) cer și `X-Server-Key: <valoare>`.

### Exemplu flux complet cu `curl`

```bash
# 1. Generează un authToken random de 32 bytes (base64url)
TOKEN=$(openssl rand -base64 32 | tr '+/' '-_' | tr -d '=')
BASE="http://localhost:8080"

# 2. Health check
curl -s "$BASE/v1/health"

# 3. Creează vault-ul (idempotent: 201 prima dată, 200 ulterior)
curl -i -X POST "$BASE/v1/vaults" \
  -H "Authorization: Bearer $TOKEN"

# 4. Push modificări criptate (LWW pe updatedAtMs)
curl -s -X POST "$BASE/v1/vault/changes" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/json" \
  -d '{
    "items": [
      {
        "id": "11111111-2222-3333-4444-555555555555",
        "updatedAtMs": 1765900000000,
        "deleted": false,
        "payloadB64": "AQIDBAUGBwgJCgsMDQ4PEA=="
      }
    ]
  }'

# 5. Pull modificări incrementale
curl -s "$BASE/v1/vault/changes?since=0&limit=200" \
  -H "Authorization: Bearer $TOKEN"

# 6. Upload & download blob criptat
BLOB_ID="550e8400-e29b-41d4-a716-446655440000"
curl -s -X PUT "$BASE/v1/vault/blobs/$BLOB_ID" \
  -H "Authorization: Bearer $TOKEN" \
  -H "Content-Type: application/octet-stream" \
  --data-binary "encrypted-image-bytes"

curl -i "$BASE/v1/vault/blobs/$BLOB_ID" \
  -H "Authorization: Bearer $TOKEN" \
  -o /tmp/downloaded.enc

# 7. Status vault
curl -s "$BASE/v1/vault/status" \
  -H "Authorization: Bearer $TOKEN"

# 8. Ștergere definitivă vault (DB + blobs)
curl -i -X DELETE "$BASE/v1/vault" \
  -H "Authorization: Bearer $TOKEN"
```

### Coduri de eroare HTTP standardizate

Toate erorile returnează JSON în formatul `{"error": "cod", "message": "detalii"}`:

| HTTP Status | Coduri `error` | Când apare |
| :---: | :--- | :--- |
| `400` | `invalid_json`, `invalid_since`, `invalid_limit`, `invalid_item_id`, `invalid_updated_at`, `invalid_payload`, `invalid_blob_id`, `invalid_blob`, `batch_too_large` | Parametri sau payload invalid. |
| `401` | `invalid_server_key`, `missing_auth`, `invalid_auth`, `invalid_token` | Lipsă sau token/cheie invalidă. |
| `403` | `registration_closed` | `REGISTRATION_OPEN=false` și vault-ul nu există încă. |
| `404` | `vault_not_found`, `blob_not_found`, `blob_file_missing` | Resursa nu există (sau nu aparține vault-ului). |
| `413` | `request_too_large`, `payload_too_large`, `blob_too_large` | Depășește `MAX_BLOB_KB`, `MAX_PAYLOAD_KB` sau dimensiunea maximă a cererii. |
| `429` | `rate_limited` | Depășire rate limit per IP sau per `vault_id`. |
| `503` | `database_unavailable` | PostgreSQL nu răspunde la `/v1/health`. |
| `507` | `quota_exceeded`, `voucher_limit_exceeded` | Vault-ul a atins `MAX_VAULT_MB` sau `MAX_VOUCHERS_PER_VAULT`. |

---

## 4. Invarianți critici de design (de respectat la modificări)

1. **Serializare per vault prin `SELECT ... FOR UPDATE`:**
   Orice operație care modifică `latest_seq` sau `used_bytes` (`CreateOrGetVault`, `PushChanges`, `PutBlobRecord`, `DeleteBlobRecord`) blochează întâi rândul vault-ului în PostgreSQL. Nu modifica `latest_seq` sau `used_bytes` în afara unei tranzacții cu `FOR UPDATE` — altfel două dispozitive care sincronizează simultan pot produce goluri în `seq` sau cote greșite.
2. **Scriere atomică blobs coordonată cu tranzacția DB:**
   `PUT /v1/vault/blobs/{blobId}` scrie întâi într-un fișier temporar (`Stage` + `fsync`), verifică cota în tranzacția Postgres, iar `staged.Commit()` (`os.Rename`) rulează imediat înainte de `tx.Commit()`. Dacă cota este depășită sau DB eșuează, `defer staged.Abort()` șterge `.tmp` fără să atingă un blob existent.
3. **Zero path traversal:**
   Toate căile de pe disc trec prin `ValidateVaultID` (`^[a-f0-9]{64}$`) și `ParseCanonicalUUID` (`uuid.Parse`). Nu construi niciodată căi de fișiere direct din stringuri brute din request.
4. **Zero-Knowledge strict:**
   Nu loga niciodată header-ul `Authorization`, `authToken`, `X-Server-Key` sau conținutul `payload` / blob-urilor.
5. **Interfața `MetadataStore`:**
   Pachetul `internal/api` depinde de interfața `MetadataStore` (nu direct de `*store.PostgresStore`), astfel încât testele API din `internal/api/api_test.go` rulează instant fără bază de date externă.

---

## 5. Rețete pas-cu-pas („Cum fac dacă...”)

### 1. Cum adaug o migrare SQL nouă
1. Creează un fișier nou în `migrations/` cu prefix numeric crescător, ex. `migrations/002_add_feature.sql`.
2. Fișierul este inclus automat în binar de `//go:embed *.sql` din `migrations/embed.go`.
3. La pornire (sau la `--migrate`), `PostgresStore.Migrate` sortează fișierele alfabetic și rulează într-o tranzacție doar pe cele care nu apar încă în tabelul `schema_migrations`.
4. **Important:** Nu edita niciodată o migrare deja aplicată în producție; adaugă mereu un fișier nou.

### 2. Cum adaug un endpoint HTTP nou
1. Dacă necesită interogări noi în DB, adaugă metoda în `internal/store/postgres.go`, declar-o în interfața `MetadataStore` din `internal/api/router.go` și implementeaz-o în `memStore` din `internal/api/api_test.go`.
2. Scrie handler-ul în `internal/api/handlers_vault.go` sau `handlers_blobs.go` (sau un fișier dedicat).
3. Înregistrează ruta în `Server.Handler()` din `internal/api/router.go` folosind `s.requireAuth(...)` pentru rutele protejate.
4. Adaugă un caz de test în `internal/api/api_test.go` și rulează `go test -v ./...`.

### 3. Cum adaug o variabilă de configurare nouă
1. Adaugă câmpul în structura `Config` din `internal/config/config.go` și citește-l în `Load()` cu `envString` / `envInt` / `envInt64` / `envBool`.
2. Documentează variabila cu valoare implicită în `.env.example`, `docker-compose.yml` și `docs/DEVOPS.md`.

---

## 6. Suita de teste

| Fișier | Ce acoperă |
| :--- | :--- |
| `internal/store/blobfs_test.go` | `Stage` + `Commit` + `Open` + `VerifyBlob` (valid & hash greșit) + `Delete`, respingere fișiere peste limita `maxBytes`, respingere path traversal (`../`) în `vault_id` și `blob_id`. |
| `internal/api/api_test.go` | Flux complet end-to-end: `/v1/health` public, verificare `X-Server-Key`, creare idempotentă vault (`201` → `200`), push batch + conflict LWW (`stale`), pull incremental (`since`/`limit`), `PUT`/`GET`/`DELETE` blob, `DELETE /v1/vault` și verificare `404` ulterior. |
