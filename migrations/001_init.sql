CREATE TABLE IF NOT EXISTS vaults (
    vault_id       CHAR(64) PRIMARY KEY,                    -- SHA256(authToken) hex lowercase
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    last_seen_at   TIMESTAMPTZ NOT NULL DEFAULT NOW(),      -- Pentru TTL curatare inactivi
    latest_seq     BIGINT NOT NULL DEFAULT 0,               -- Secventa monotona per vault
    used_bytes     BIGINT NOT NULL DEFAULT 0                -- Total payload + blobs (pentru cote)
);

CREATE TABLE IF NOT EXISTS voucher_records (
    vault_id       CHAR(64) NOT NULL REFERENCES vaults(vault_id) ON DELETE CASCADE,
    voucher_id     UUID NOT NULL,
    seq            BIGINT NOT NULL,
    updated_at_ms  BIGINT NOT NULL,                         -- Epoch ms UTC (rezolvare LWW)
    is_deleted     BOOLEAN NOT NULL DEFAULT FALSE,
    payload        BYTEA NOT NULL,                          -- JSON criptat AES-256-GCM
    payload_bytes  INTEGER NOT NULL,
    PRIMARY KEY (vault_id, voucher_id)
);

CREATE TABLE IF NOT EXISTS blob_records (
    vault_id       CHAR(64) NOT NULL REFERENCES vaults(vault_id) ON DELETE CASCADE,
    blob_id        UUID NOT NULL,
    size_bytes     BIGINT NOT NULL,
    sha256         CHAR(64) NOT NULL,                       -- Integritate verificabila la restore
    created_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (vault_id, blob_id)
);

-- Indecsi esentiali
CREATE INDEX IF NOT EXISTS idx_voucher_records_vault_seq
    ON voucher_records (vault_id, seq ASC);

CREATE INDEX IF NOT EXISTS idx_vaults_last_seen
    ON vaults (last_seen_at ASC);

CREATE INDEX IF NOT EXISTS idx_blob_records_vault
    ON blob_records (vault_id);
