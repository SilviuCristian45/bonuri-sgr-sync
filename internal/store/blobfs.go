package store

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"

	"github.com/google/uuid"
)

var vaultIDPattern = regexp.MustCompile(`^[a-f0-9]{64}$`)

// ValidateVaultID verifies vaultID is a 64-char lowercase hex SHA-256 string.
func ValidateVaultID(vaultID string) error {
	if !vaultIDPattern.MatchString(vaultID) {
		return fmt.Errorf("%w: invalid vault_id", ErrInvalidID)
	}
	return nil
}

// ParseCanonicalUUID strictly parses a UUID string and returns its canonical lowercase form.
func ParseCanonicalUUID(raw string) (string, error) {
	u, err := uuid.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: invalid uuid", ErrInvalidID)
	}
	return u.String(), nil
}

// BlobFS manages encrypted blob files on the local filesystem using a 2-char hex shard prefix:
//
//	<baseDir>/<vaultID[:2]>/<vaultID>/<blobID>.enc
type BlobFS struct {
	baseDir string
}

// NewBlobFS ensures baseDir exists and returns a BlobFS instance.
func NewBlobFS(baseDir string) (*BlobFS, error) {
	absDir, err := filepath.Abs(baseDir)
	if err != nil {
		return nil, fmt.Errorf("resolve blobs dir: %w", err)
	}
	if err := os.MkdirAll(absDir, 0o750); err != nil {
		return nil, fmt.Errorf("create blobs dir: %w", err)
	}
	return &BlobFS{baseDir: absDir}, nil
}

// StagedBlob represents a blob written and fsynced to a temporary file on the target filesystem,
// ready to be atomically renamed into its final location via Commit or cleaned up via Abort.
type StagedBlob struct {
	TmpPath   string
	FinalPath string
	SizeBytes int64
	SHA256    string
	committed bool
}

// Commit atomically renames the staged temp file to its final blob path.
func (sb *StagedBlob) Commit() error {
	if sb.committed {
		return nil
	}
	if err := os.MkdirAll(filepath.Dir(sb.FinalPath), 0o750); err != nil {
		return fmt.Errorf("create vault blob dir: %w", err)
	}
	if err := os.Rename(sb.TmpPath, sb.FinalPath); err != nil {
		return fmt.Errorf("rename staged blob: %w", err)
	}
	sb.committed = true
	return nil
}

// Abort removes the temporary file if it has not been committed.
func (sb *StagedBlob) Abort() {
	if sb == nil || sb.committed || sb.TmpPath == "" {
		return
	}
	_ = os.Remove(sb.TmpPath)
}

func (b *BlobFS) vaultDir(vaultID string) (string, error) {
	if err := ValidateVaultID(vaultID); err != nil {
		return "", err
	}
	return filepath.Join(b.baseDir, vaultID[:2], vaultID), nil
}

func (b *BlobFS) blobPath(vaultID, blobID string) (string, string, error) {
	dir, err := b.vaultDir(vaultID)
	if err != nil {
		return "", "", err
	}
	canonicalBlob, err := ParseCanonicalUUID(blobID)
	if err != nil {
		return "", "", err
	}
	return dir, filepath.Join(dir, canonicalBlob+".enc"), nil
}

// Stage writes r to a temporary file in the blob root while computing SHA-256
// and enforcing maxBytes (when > 0). The file is fsynced and closed before returning.
func (b *BlobFS) Stage(vaultID, blobID string, r io.Reader, maxBytes int64) (*StagedBlob, error) {
	_, finalPath, err := b.blobPath(vaultID, blobID)
	if err != nil {
		return nil, err
	}
	tmpFile, err := os.CreateTemp(b.baseDir, ".blob-*.tmp")
	if err != nil {
		return nil, fmt.Errorf("create temp blob file: %w", err)
	}
	tmpPath := tmpFile.Name()

	cleanup := func() {
		_ = tmpFile.Close()
		_ = os.Remove(tmpPath)
	}

	hasher := sha256.New()
	reader := r
	if maxBytes > 0 {
		reader = io.LimitReader(r, maxBytes+1)
	}

	written, err := io.Copy(io.MultiWriter(tmpFile, hasher), reader)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("write temp blob: %w", err)
	}
	if maxBytes > 0 && written > maxBytes {
		cleanup()
		return nil, ErrBlobTooLarge
	}
	if written == 0 {
		cleanup()
		return nil, fmt.Errorf("empty blob payload")
	}

	if err := tmpFile.Sync(); err != nil {
		cleanup()
		return nil, fmt.Errorf("sync temp blob: %w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = os.Remove(tmpPath)
		return nil, fmt.Errorf("close temp blob: %w", err)
	}

	return &StagedBlob{
		TmpPath:   tmpPath,
		FinalPath: finalPath,
		SizeBytes: written,
		SHA256:    hex.EncodeToString(hasher.Sum(nil)),
	}, nil
}

// Open opens an existing blob file for streaming reads.
func (b *BlobFS) Open(vaultID, blobID string) (*os.File, os.FileInfo, error) {
	_, path, err := b.blobPath(vaultID, blobID)
	if err != nil {
		return nil, nil, err
	}
	f, err := os.Open(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, nil, ErrBlobNotFound
		}
		return nil, nil, err
	}
	info, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, info, nil
}

// Delete removes a single blob file from disk (idempotent if already absent).
func (b *BlobFS) Delete(vaultID, blobID string) error {
	_, path, err := b.blobPath(vaultID, blobID)
	if err != nil {
		return err
	}
	if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

// DeleteVault recursively removes all blobs belonging to vaultID.
func (b *BlobFS) DeleteVault(vaultID string) error {
	dir, err := b.vaultDir(vaultID)
	if err != nil {
		return err
	}
	if err := os.RemoveAll(dir); err != nil {
		return err
	}
	// Best-effort cleanup of empty shard parent directory.
	_ = os.Remove(filepath.Dir(dir))
	return nil
}

// VerifyBlob checks that the blob file exists on disk and matches expectedSize and expectedSHA256.
func (b *BlobFS) VerifyBlob(vaultID, blobID string, expectedSize int64, expectedSHA256 string) error {
	f, info, err := b.Open(vaultID, blobID)
	if err != nil {
		return err
	}
	defer f.Close()

	if info.Size() != expectedSize {
		return fmt.Errorf("size mismatch: disk=%d db=%d", info.Size(), expectedSize)
	}

	hasher := sha256.New()
	if _, err := io.Copy(hasher, f); err != nil {
		return fmt.Errorf("read blob for hash: %w", err)
	}
	actualHash := hex.EncodeToString(hasher.Sum(nil))
	if actualHash != expectedSHA256 {
		return fmt.Errorf("sha256 mismatch: disk=%s db=%s", actualHash, expectedSHA256)
	}
	return nil
}
