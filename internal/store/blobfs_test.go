package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"testing"
)

const testVaultID = "a3f80123456789abcdef0123456789abcdef0123456789abcdef0123456789ab"
const testBlobID = "550e8400-e29b-41d4-a716-446655440000"

func TestBlobFSStageCommitOpenVerifyDelete(t *testing.T) {
	bfs, err := NewBlobFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewBlobFS: %v", err)
	}

	payload := []byte("encrypted-aes-256-gcm-image-bytes")
	expectedHash := sha256.Sum256(payload)
	expectedHex := hex.EncodeToString(expectedHash[:])

	staged, err := bfs.Stage(testVaultID, testBlobID, bytes.NewReader(payload), 1024)
	if err != nil {
		t.Fatalf("Stage: %v", err)
	}
	if staged.SizeBytes != int64(len(payload)) {
		t.Fatalf("SizeBytes = %d, want %d", staged.SizeBytes, len(payload))
	}
	if staged.SHA256 != expectedHex {
		t.Fatalf("SHA256 = %s, want %s", staged.SHA256, expectedHex)
	}

	// Before Commit, Open must report ErrBlobNotFound.
	if _, _, err := bfs.Open(testVaultID, testBlobID); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("Open before commit err = %v, want ErrBlobNotFound", err)
	}

	if err := staged.Commit(); err != nil {
		t.Fatalf("Commit: %v", err)
	}

	f, info, err := bfs.Open(testVaultID, testBlobID)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := io.ReadAll(f)
	_ = f.Close()
	if err != nil {
		t.Fatalf("ReadAll: %v", err)
	}
	if info.Size() != int64(len(payload)) || !bytes.Equal(got, payload) {
		t.Fatalf("read back mismatch: got %q", string(got))
	}

	if err := bfs.VerifyBlob(testVaultID, testBlobID, int64(len(payload)), expectedHex); err != nil {
		t.Fatalf("VerifyBlob valid: %v", err)
	}
	if err := bfs.VerifyBlob(testVaultID, testBlobID, int64(len(payload)), strings.Repeat("0", 64)); err == nil {
		t.Fatalf("VerifyBlob expected mismatch error")
	}

	if err := bfs.Delete(testVaultID, testBlobID); err != nil {
		t.Fatalf("Delete: %v", err)
	}
	if _, _, err := bfs.Open(testVaultID, testBlobID); !errors.Is(err, ErrBlobNotFound) {
		t.Fatalf("Open after delete err = %v, want ErrBlobNotFound", err)
	}
}

func TestBlobFSRejectsOversizeAndPathTraversal(t *testing.T) {
	bfs, err := NewBlobFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewBlobFS: %v", err)
	}

	if _, err := bfs.Stage(testVaultID, testBlobID, bytes.NewReader(make([]byte, 20)), 10); !errors.Is(err, ErrBlobTooLarge) {
		t.Fatalf("Stage oversize err = %v, want ErrBlobTooLarge", err)
	}

	if _, err := bfs.Stage("../etc/passwd", testBlobID, bytes.NewReader([]byte("x")), 100); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("Stage bad vaultID err = %v, want ErrInvalidID", err)
	}

	if _, err := bfs.Stage(testVaultID, "../../evil", bytes.NewReader([]byte("x")), 100); !errors.Is(err, ErrInvalidID) {
		t.Fatalf("Stage bad blobID err = %v, want ErrInvalidID", err)
	}
}
