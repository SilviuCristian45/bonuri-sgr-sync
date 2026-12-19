package store

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"sort"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"bonuri-sgr-sync/migrations"
)

var (
	ErrVaultNotFound        = errors.New("vault not found")
	ErrBlobNotFound         = errors.New("blob not found")
	ErrQuotaExceeded        = errors.New("vault storage quota exceeded")
	ErrServerQuotaExceeded  = errors.New("server storage quota exceeded")
	ErrVaultLimitExceeded   = errors.New("server vault count limit exceeded")
	ErrBlobLimitExceeded    = errors.New("vault blob count limit exceeded")
	ErrVoucherLimitExceeded = errors.New("vault voucher count limit exceeded")
	ErrRegistrationClosed   = errors.New("new vault registration is closed")
	ErrInvalidID            = errors.New("invalid identifier")
	ErrBlobTooLarge         = errors.New("blob exceeds maximum allowed size")
)

// VaultStatus represents the current storage and sync state of a vault.
type VaultStatus struct {
	UsedBytes    int64 `json:"usedBytes"`
	MaxBytes     int64 `json:"maxBytes"`
	VoucherCount int64 `json:"voucherCount"`
	BlobCount    int64 `json:"blobCount"`
	LatestSeq    int64 `json:"latestSeq"`
}

// VoucherRecord is a single encrypted voucher row stored in PostgreSQL.
type VoucherRecord struct {
	ID          string
	Seq         int64
	UpdatedAtMs int64
	Deleted     bool
	Payload     []byte
}

// IncomingChange is an encrypted voucher item pushed by a client.
type IncomingChange struct {
	ID          string
	UpdatedAtMs int64
	Deleted     bool
	Payload     []byte
}

// PushConflict describes an item rejected because the server holds a newer updatedAtMs.
type PushConflict struct {
	ID                string `json:"id"`
	ServerUpdatedAtMs int64  `json:"serverUpdatedAtMs"`
	Reason            string `json:"reason"`
}

// PushResult is the outcome of a batch push transaction.
type PushResult struct {
	LatestSeq     int64          `json:"latestSeq"`
	AcceptedCount int            `json:"acceptedCount"`
	Conflicts     []PushConflict `json:"conflicts"`
}

// BlobRecord is the metadata row for an encrypted blob stored on disk.
type BlobRecord struct {
	VaultID   string
	BlobID    string
	SizeBytes int64
	SHA256    string
}

// PostgresStore manages all PostgreSQL operations for vaults, voucher records, and blob metadata.
type StorageLimits struct {
	TotalBytes    int64
	Vaults        int
	BlobsPerVault int
}

type PostgresStore struct {
	pool   *pgxpool.Pool
	limits StorageLimits
}

// NewPostgres opens a pgxpool connection pool and verifies connectivity.
func NewPostgres(ctx context.Context, databaseURL string, limits StorageLimits) (*PostgresStore, error) {
	cfg, err := pgxpool.ParseConfig(databaseURL)
	if err != nil {
		return nil, errors.New("invalid PostgreSQL connection configuration")
	}
	cfg.MaxConnLifetime = 30 * time.Minute
	cfg.MaxConnIdleTime = 5 * time.Minute

	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create pgx pool: %w", err)
	}

	pingCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	if err := pool.Ping(pingCtx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database: %w", err)
	}

	return &PostgresStore{pool: pool, limits: limits}, nil
}

// Close shuts down the underlying connection pool.
func (s *PostgresStore) Close() {
	if s != nil && s.pool != nil {
		s.pool.Close()
	}
}

// Ping checks database reachability with SELECT 1.
func (s *PostgresStore) Ping(ctx context.Context) error {
	var one int
	return s.pool.QueryRow(ctx, "SELECT 1").Scan(&one)
}

// Migrate executes all embedded SQL migrations in lexicographical order inside transactions,
// recording applied filenames in schema_migrations.
func (s *PostgresStore) Migrate(ctx context.Context) error {
	const createTableSQL = `
		CREATE TABLE IF NOT EXISTS schema_migrations (
			filename   TEXT PRIMARY KEY,
			applied_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		);
	`
	if _, err := s.pool.Exec(ctx, createTableSQL); err != nil {
		return fmt.Errorf("ensure schema_migrations: %w", err)
	}

	entries, err := fs.ReadDir(migrations.FS, ".")
	if err != nil {
		return fmt.Errorf("read embedded migrations: %w", err)
	}

	var files []string
	for _, e := range entries {
		if !e.IsDir() {
			files = append(files, e.Name())
		}
	}
	sort.Strings(files)

	for _, name := range files {
		var alreadyApplied bool
		err := s.pool.QueryRow(ctx,
			`SELECT EXISTS(SELECT 1 FROM schema_migrations WHERE filename = $1)`,
			name,
		).Scan(&alreadyApplied)
		if err != nil {
			return fmt.Errorf("check migration %s: %w", name, err)
		}
		if alreadyApplied {
			continue
		}

		sqlBytes, err := migrations.FS.ReadFile(name)
		if err != nil {
			return fmt.Errorf("read migration %s: %w", name, err)
		}

		tx, err := s.pool.Begin(ctx)
		if err != nil {
			return fmt.Errorf("begin migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, string(sqlBytes)); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("exec migration %s: %w", name, err)
		}
		if _, err := tx.Exec(ctx, `INSERT INTO schema_migrations (filename) VALUES ($1)`, name); err != nil {
			_ = tx.Rollback(ctx)
			return fmt.Errorf("record migration %s: %w", name, err)
		}
		if err := tx.Commit(ctx); err != nil {
			return fmt.Errorf("commit migration %s: %w", name, err)
		}
	}
	return nil
}

// CreateOrGetVault idempotently creates the vault for vaultID (when registrationOpen is true)
// and returns its current status. Existing vaults always succeed even if registration is closed.
func (s *PostgresStore) CreateOrGetVault(ctx context.Context, vaultID string, registrationOpen bool, maxVaultBytes int64) (VaultStatus, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return VaultStatus{}, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var usedBytes, latestSeq int64
	err = tx.QueryRow(ctx,
		`SELECT used_bytes, latest_seq FROM vaults WHERE vault_id = $1 FOR UPDATE`,
		vaultID,
	).Scan(&usedBytes, &latestSeq)

	created := false
	if errors.Is(err, pgx.ErrNoRows) {
		if !registrationOpen {
			return VaultStatus{}, false, ErrRegistrationClosed
		}
		// Serialize new registrations across all processes using this database.
		if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1731355993, 1)`); err != nil {
			return VaultStatus{}, false, err
		}
		tag, insErr := tx.Exec(ctx,
			`INSERT INTO vaults (vault_id)
			 SELECT $1 WHERE (SELECT COUNT(*) FROM vaults) < $2
			 ON CONFLICT (vault_id) DO NOTHING`,
			vaultID, s.limits.Vaults,
		)
		if insErr != nil {
			return VaultStatus{}, false, insErr
		}
		created = tag.RowsAffected() > 0

		if err := tx.QueryRow(ctx,
			`SELECT used_bytes, latest_seq FROM vaults WHERE vault_id = $1 FOR UPDATE`,
			vaultID,
		).Scan(&usedBytes, &latestSeq); err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return VaultStatus{}, false, ErrVaultLimitExceeded
			}
			return VaultStatus{}, false, err
		}
	} else if err != nil {
		return VaultStatus{}, false, err
	} else {
		if _, err := tx.Exec(ctx, `UPDATE vaults SET last_seen_at = NOW() WHERE vault_id = $1`, vaultID); err != nil {
			return VaultStatus{}, false, err
		}
	}

	var voucherCount, blobCount int64
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM voucher_records WHERE vault_id = $1`, vaultID).Scan(&voucherCount); err != nil {
		return VaultStatus{}, false, err
	}
	if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM blob_records WHERE vault_id = $1`, vaultID).Scan(&blobCount); err != nil {
		return VaultStatus{}, false, err
	}

	if err := tx.Commit(ctx); err != nil {
		return VaultStatus{}, false, err
	}

	return VaultStatus{
		UsedBytes:    usedBytes,
		MaxBytes:     maxVaultBytes,
		VoucherCount: voucherCount,
		BlobCount:    blobCount,
		LatestSeq:    latestSeq,
	}, created, nil
}

// GetVaultStatus returns quota and sync metadata for an existing vault.
func (s *PostgresStore) GetVaultStatus(ctx context.Context, vaultID string, maxVaultBytes int64) (VaultStatus, error) {
	var usedBytes, latestSeq int64
	err := s.pool.QueryRow(ctx,
		`UPDATE vaults SET last_seen_at = NOW() WHERE vault_id = $1 RETURNING used_bytes, latest_seq`,
		vaultID,
	).Scan(&usedBytes, &latestSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return VaultStatus{}, ErrVaultNotFound
	}
	if err != nil {
		return VaultStatus{}, err
	}

	var voucherCount, blobCount int64
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM voucher_records WHERE vault_id = $1`, vaultID).Scan(&voucherCount); err != nil {
		return VaultStatus{}, err
	}
	if err := s.pool.QueryRow(ctx, `SELECT COUNT(*) FROM blob_records WHERE vault_id = $1`, vaultID).Scan(&blobCount); err != nil {
		return VaultStatus{}, err
	}

	return VaultStatus{
		UsedBytes:    usedBytes,
		MaxBytes:     maxVaultBytes,
		VoucherCount: voucherCount,
		BlobCount:    blobCount,
		LatestSeq:    latestSeq,
	}, nil
}

// GetChanges returns encrypted voucher records with seq > sinceSeq ordered ascending,
// along with the vault's current latestSeq and whether more records remain.
func (s *PostgresStore) GetChanges(ctx context.Context, vaultID string, sinceSeq int64, limit int) ([]VoucherRecord, int64, bool, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return nil, 0, false, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var latestSeq int64
	err = tx.QueryRow(ctx,
		`UPDATE vaults SET last_seen_at = NOW() WHERE vault_id = $1 RETURNING latest_seq`,
		vaultID,
	).Scan(&latestSeq)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, 0, false, ErrVaultNotFound
	}
	if err != nil {
		return nil, 0, false, err
	}

	rows, err := tx.Query(ctx, `
		SELECT voucher_id::text, seq, updated_at_ms, is_deleted, payload
		FROM voucher_records
		WHERE vault_id = $1 AND seq > $2
		ORDER BY seq ASC
		LIMIT $3
	`, vaultID, sinceSeq, limit+1)
	if err != nil {
		return nil, 0, false, err
	}
	defer rows.Close()

	records := make([]VoucherRecord, 0, limit)
	for rows.Next() {
		var rec VoucherRecord
		if err := rows.Scan(&rec.ID, &rec.Seq, &rec.UpdatedAtMs, &rec.Deleted, &rec.Payload); err != nil {
			return nil, 0, false, err
		}
		records = append(records, rec)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, false, err
	}

	hasMore := false
	if len(records) > limit {
		hasMore = true
		records = records[:limit]
	}

	if err := tx.Commit(ctx); err != nil {
		return nil, 0, false, err
	}
	return records, latestSeq, hasMore, nil
}

// PushChanges transactionally applies a batch of encrypted voucher changes using
// Last-Write-Wins (updated_at_ms) conflict resolution while locking the vault row.
func (s *PostgresStore) PushChanges(ctx context.Context, vaultID string, items []IncomingChange, maxVaultBytes int64, maxVouchers int) (PushResult, error) {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return PushResult{}, err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var latestSeq, usedBytes int64
	err = tx.QueryRow(ctx,
		`SELECT latest_seq, used_bytes FROM vaults WHERE vault_id = $1 FOR UPDATE`,
		vaultID,
	).Scan(&latestSeq, &usedBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return PushResult{}, ErrVaultNotFound
	}
	if err != nil {
		return PushResult{}, err
	}

	var voucherCount int
	initialUsedBytes := usedBytes
	if maxVouchers > 0 {
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM voucher_records WHERE vault_id = $1`, vaultID).Scan(&voucherCount); err != nil {
			return PushResult{}, err
		}
	}

	conflicts := make([]PushConflict, 0)
	accepted := 0

	for _, item := range items {
		var existingUpdatedAt int64
		var existingPayloadBytes int64
		exists := true

		err := tx.QueryRow(ctx, `
			SELECT updated_at_ms, payload_bytes
			FROM voucher_records
			WHERE vault_id = $1 AND voucher_id = $2
		`, vaultID, item.ID).Scan(&existingUpdatedAt, &existingPayloadBytes)
		if errors.Is(err, pgx.ErrNoRows) {
			exists = false
			existingPayloadBytes = 0
		} else if err != nil {
			return PushResult{}, err
		}

		if exists && existingUpdatedAt > item.UpdatedAtMs {
			conflicts = append(conflicts, PushConflict{
				ID:                item.ID,
				ServerUpdatedAtMs: existingUpdatedAt,
				Reason:            "stale",
			})
			continue
		}

		newPayloadBytes := int64(len(item.Payload))
		delta := newPayloadBytes - existingPayloadBytes

		if maxVaultBytes > 0 && usedBytes+delta > maxVaultBytes {
			return PushResult{}, ErrQuotaExceeded
		}
		if !exists && maxVouchers > 0 && voucherCount+1 > maxVouchers {
			return PushResult{}, ErrVoucherLimitExceeded
		}

		latestSeq++
		_, err = tx.Exec(ctx, `
			INSERT INTO voucher_records (vault_id, voucher_id, seq, updated_at_ms, is_deleted, payload, payload_bytes)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (vault_id, voucher_id) DO UPDATE SET
				seq = EXCLUDED.seq,
				updated_at_ms = EXCLUDED.updated_at_ms,
				is_deleted = EXCLUDED.is_deleted,
				payload = EXCLUDED.payload,
				payload_bytes = EXCLUDED.payload_bytes
		`, vaultID, item.ID, latestSeq, item.UpdatedAtMs, item.Deleted, item.Payload, len(item.Payload))
		if err != nil {
			return PushResult{}, err
		}

		usedBytes += delta
		if usedBytes < 0 {
			usedBytes = 0
		}
		if !exists {
			voucherCount++
		}
		accepted++
	}

	if err := s.checkStorageGrowth(ctx, tx, usedBytes-initialUsedBytes); err != nil {
		return PushResult{}, err
	}
	if _, err := tx.Exec(ctx,
		`UPDATE vaults SET latest_seq = $2, used_bytes = $3, last_seen_at = NOW() WHERE vault_id = $1`,
		vaultID, latestSeq, usedBytes,
	); err != nil {
		return PushResult{}, err
	}

	if err := tx.Commit(ctx); err != nil {
		return PushResult{}, err
	}

	return PushResult{
		LatestSeq:     latestSeq,
		AcceptedCount: accepted,
		Conflicts:     conflicts,
	}, nil
}

// PutBlobRecord records an uploaded blob in PostgreSQL under a vault lock,
// enforcing maxVaultBytes quota and running onBeforeCommit (e.g. atomic file rename)
// before committing the transaction.
func (s *PostgresStore) PutBlobRecord(
	ctx context.Context,
	vaultID string,
	blobID string,
	sizeBytes int64,
	sha256Hex string,
	maxVaultBytes int64,
	onBeforeCommit func() error,
) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var usedBytes int64
	err = tx.QueryRow(ctx,
		`SELECT used_bytes FROM vaults WHERE vault_id = $1 FOR UPDATE`,
		vaultID,
	).Scan(&usedBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrVaultNotFound
	}
	if err != nil {
		return err
	}

	var oldSize int64
	err = tx.QueryRow(ctx,
		`SELECT size_bytes FROM blob_records WHERE vault_id = $1 AND blob_id = $2`,
		vaultID, blobID,
	).Scan(&oldSize)
	if errors.Is(err, pgx.ErrNoRows) {
		var count int
		if err := tx.QueryRow(ctx, `SELECT COUNT(*) FROM blob_records WHERE vault_id = $1`, vaultID).Scan(&count); err != nil {
			return err
		}
		if count >= s.limits.BlobsPerVault {
			return ErrBlobLimitExceeded
		}
	} else if err != nil {
		return err
	}

	delta := sizeBytes - oldSize
	if maxVaultBytes > 0 && usedBytes+delta > maxVaultBytes {
		return ErrQuotaExceeded
	}
	if err := s.checkStorageGrowth(ctx, tx, delta); err != nil {
		return err
	}

	_, err = tx.Exec(ctx, `
		INSERT INTO blob_records (vault_id, blob_id, size_bytes, sha256)
		VALUES ($1, $2, $3, $4)
		ON CONFLICT (vault_id, blob_id) DO UPDATE SET
			size_bytes = EXCLUDED.size_bytes,
			sha256 = EXCLUDED.sha256,
			created_at = NOW()
	`, vaultID, blobID, sizeBytes, sha256Hex)
	if err != nil {
		return err
	}

	newUsed := usedBytes + delta
	if newUsed < 0 {
		newUsed = 0
	}
	if _, err := tx.Exec(ctx,
		`UPDATE vaults SET used_bytes = $2, last_seen_at = NOW() WHERE vault_id = $1`,
		vaultID, newUsed,
	); err != nil {
		return err
	}

	if onBeforeCommit != nil {
		if err := onBeforeCommit(); err != nil {
			return err
		}
	}

	return tx.Commit(ctx)
}

// checkStorageGrowth serializes increases until commit. Decreases can proceed
// independently because they can only make more capacity available.
func (s *PostgresStore) checkStorageGrowth(ctx context.Context, tx pgx.Tx, delta int64) error {
	if delta <= 0 {
		return nil
	}
	if _, err := tx.Exec(ctx, `SELECT pg_advisory_xact_lock(1731355993, 2)`); err != nil {
		return err
	}
	var fits bool
	if err := tx.QueryRow(ctx,
		`SELECT COALESCE(SUM(used_bytes), 0) <= $1 FROM vaults`,
		s.limits.TotalBytes-delta,
	).Scan(&fits); err != nil {
		return err
	}
	if !fits {
		return ErrServerQuotaExceeded
	}
	return nil
}

// GetBlobRecord verifies that blobID belongs to vaultID and returns its metadata.
func (s *PostgresStore) GetBlobRecord(ctx context.Context, vaultID, blobID string) (BlobRecord, error) {
	var rec BlobRecord
	err := s.pool.QueryRow(ctx, `
		SELECT vault_id, blob_id::text, size_bytes, sha256
		FROM blob_records
		WHERE vault_id = $1 AND blob_id = $2
	`, vaultID, blobID).Scan(&rec.VaultID, &rec.BlobID, &rec.SizeBytes, &rec.SHA256)
	if errors.Is(err, pgx.ErrNoRows) {
		return BlobRecord{}, ErrBlobNotFound
	}
	if err != nil {
		return BlobRecord{}, err
	}

	// Touch last_seen_at best-effort.
	_, _ = s.pool.Exec(ctx, `UPDATE vaults SET last_seen_at = NOW() WHERE vault_id = $1`, vaultID)
	return rec, nil
}

// DeleteBlobRecord removes a blob metadata record and decrements vault used_bytes.
func (s *PostgresStore) DeleteBlobRecord(ctx context.Context, vaultID, blobID string) error {
	tx, err := s.pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()

	var usedBytes int64
	err = tx.QueryRow(ctx,
		`SELECT used_bytes FROM vaults WHERE vault_id = $1 FOR UPDATE`,
		vaultID,
	).Scan(&usedBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrVaultNotFound
	}
	if err != nil {
		return err
	}

	var sizeBytes int64
	err = tx.QueryRow(ctx,
		`DELETE FROM blob_records WHERE vault_id = $1 AND blob_id = $2 RETURNING size_bytes`,
		vaultID, blobID,
	).Scan(&sizeBytes)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrBlobNotFound
	}
	if err != nil {
		return err
	}

	newUsed := usedBytes - sizeBytes
	if newUsed < 0 {
		newUsed = 0
	}
	if _, err := tx.Exec(ctx,
		`UPDATE vaults SET used_bytes = $2, last_seen_at = NOW() WHERE vault_id = $1`,
		vaultID, newUsed,
	); err != nil {
		return err
	}

	return tx.Commit(ctx)
}

// DeleteVault permanently deletes a vault and all its cascaded voucher/blob records.
func (s *PostgresStore) DeleteVault(ctx context.Context, vaultID string) (bool, error) {
	tag, err := s.pool.Exec(ctx, `DELETE FROM vaults WHERE vault_id = $1`, vaultID)
	if err != nil {
		return false, err
	}
	return tag.RowsAffected() > 0, nil
}

// DeleteInactiveVaults removes vaults whose last_seen_at is older than inactiveDays
// and returns the deleted vault IDs so their blob folders can be removed from disk.
func (s *PostgresStore) DeleteInactiveVaults(ctx context.Context, inactiveDays int) ([]string, error) {
	if inactiveDays <= 0 {
		return nil, nil
	}
	cutoff := time.Now().UTC().Add(-time.Duration(inactiveDays) * 24 * time.Hour)
	rows, err := s.pool.Query(ctx,
		`DELETE FROM vaults WHERE last_seen_at < $1 RETURNING vault_id`,
		cutoff,
	)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var deleted []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		deleted = append(deleted, id)
	}
	return deleted, rows.Err()
}

// ListAllBlobs returns all blob metadata rows across all vaults (used by --verify-blobs).
func (s *PostgresStore) ListAllBlobs(ctx context.Context) ([]BlobRecord, error) {
	rows, err := s.pool.Query(ctx, `
		SELECT vault_id, blob_id::text, size_bytes, sha256
		FROM blob_records
		ORDER BY vault_id, blob_id
	`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var blobs []BlobRecord
	for rows.Next() {
		var b BlobRecord
		if err := rows.Scan(&b.VaultID, &b.BlobID, &b.SizeBytes, &b.SHA256); err != nil {
			return nil, err
		}
		blobs = append(blobs, b)
	}
	return blobs, rows.Err()
}
