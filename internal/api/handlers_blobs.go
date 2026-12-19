package api

import (
	"errors"
	"io"
	"net/http"
	"strconv"

	"bonuri-sgr-sync/internal/store"
)

type putBlobResponse struct {
	BlobID    string `json:"blobId"`
	SizeBytes int64  `json:"sizeBytes"`
	SHA256    string `json:"sha256"`
}

func (s *Server) handlePutBlob(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	blobID, err := store.ParseCanonicalUUID(r.PathValue("blobId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_blob_id", "blobId must be a valid UUID")
		return
	}

	if limit := s.cfg.MaxBlobBytes(); r.ContentLength > limit {
		writeError(w, http.StatusRequestEntityTooLarge, "blob_too_large", "blob exceeds MAX_BLOB_KB limit")
		return
	}
	staged, err := s.blobs.Stage(vaultID, blobID, r.Body, s.cfg.MaxBlobBytes())
	if err != nil {
		if errors.Is(err, store.ErrBlobTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "blob_too_large", "blob exceeds MAX_BLOB_KB limit")
			return
		}
		s.logger.Warn("stage_blob_failed", "err", err)
		writeError(w, http.StatusBadRequest, "invalid_blob", "failed to read or stage blob")
		return
	}
	defer staged.Abort()

	err = s.db.PutBlobRecord(
		r.Context(),
		vaultID,
		blobID,
		staged.SizeBytes,
		staged.SHA256,
		s.cfg.MaxVaultBytes(),
		staged.Commit,
	)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrVaultNotFound):
			writeError(w, http.StatusNotFound, "vault_not_found", "vault does not exist")
		case errors.Is(err, store.ErrQuotaExceeded):
			writeError(w, http.StatusInsufficientStorage, "quota_exceeded", "vault storage quota exceeded")
		case errors.Is(err, store.ErrServerQuotaExceeded):
			writeError(w, http.StatusInsufficientStorage, "server_quota_exceeded", "server storage quota exceeded")
		case errors.Is(err, store.ErrBlobLimitExceeded):
			writeError(w, http.StatusInsufficientStorage, "blob_limit_exceeded", "maximum blobs per vault reached")
		default:
			s.logger.Error("put_blob_failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to store blob")
		}
		return
	}

	writeJSON(w, http.StatusOK, putBlobResponse{
		BlobID:    blobID,
		SizeBytes: staged.SizeBytes,
		SHA256:    staged.SHA256,
	})
}

func (s *Server) handleGetBlob(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	blobID, err := store.ParseCanonicalUUID(r.PathValue("blobId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_blob_id", "blobId must be a valid UUID")
		return
	}

	rec, err := s.db.GetBlobRecord(r.Context(), vaultID, blobID)
	if err != nil {
		if errors.Is(err, store.ErrBlobNotFound) {
			writeError(w, http.StatusNotFound, "blob_not_found", "blob does not exist")
			return
		}
		s.logger.Error("get_blob_record_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to lookup blob")
		return
	}

	f, info, err := s.blobs.Open(vaultID, blobID)
	if err != nil {
		if errors.Is(err, store.ErrBlobNotFound) {
			writeError(w, http.StatusNotFound, "blob_file_missing", "blob file not found on disk")
			return
		}
		s.logger.Error("open_blob_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to open blob")
		return
	}
	defer f.Close()

	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.FormatInt(info.Size(), 10))
	w.Header().Set("ETag", `"`+rec.SHA256+`"`)
	w.Header().Set("X-Content-SHA256", rec.SHA256)
	w.WriteHeader(http.StatusOK)

	if _, err := io.Copy(w, f); err != nil {
		s.logger.Warn("stream_blob_interrupted", "blob_id", blobID, "err", err)
	}
}

func (s *Server) handleDeleteBlob(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	blobID, err := store.ParseCanonicalUUID(r.PathValue("blobId"))
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid_blob_id", "blobId must be a valid UUID")
		return
	}

	if err := s.db.DeleteBlobRecord(r.Context(), vaultID, blobID); err != nil {
		switch {
		case errors.Is(err, store.ErrVaultNotFound):
			writeError(w, http.StatusNotFound, "vault_not_found", "vault does not exist")
		case errors.Is(err, store.ErrBlobNotFound):
			writeError(w, http.StatusNotFound, "blob_not_found", "blob does not exist")
		default:
			s.logger.Error("delete_blob_db_failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete blob")
		}
		return
	}

	if err := s.blobs.Delete(vaultID, blobID); err != nil {
		s.logger.Warn("delete_blob_file_failed", "blob_id", blobID, "err", err)
	}

	w.WriteHeader(http.StatusNoContent)
}
