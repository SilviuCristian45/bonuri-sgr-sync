package api

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"bonuri-sgr-sync/internal/config"
	"bonuri-sgr-sync/internal/store"
)

type healthResponse struct {
	Status           string `json:"status"`
	Version          string `json:"version"`
	RegistrationOpen bool   `json:"registrationOpen"`
	MaxVaultMB       int64  `json:"maxVaultMb"`
	MaxBlobKB        int64  `json:"maxBlobKb"`
}

func (s *Server) handleHealth(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()
	if err := s.db.Ping(ctx); err != nil {
		s.logger.Error("health_db_failed", "err", err)
		writeError(w, http.StatusServiceUnavailable, "database_unavailable", "database connection check failed")
		return
	}
	writeJSON(w, http.StatusOK, healthResponse{
		Status:           "ok",
		Version:          config.Version,
		RegistrationOpen: s.cfg.RegistrationOpen,
		MaxVaultMB:       s.cfg.MaxVaultMB,
		MaxBlobKB:        s.cfg.MaxBlobBytes() / 1024,
	})
}

func (s *Server) handleCreateVault(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	status, created, err := s.db.CreateOrGetVault(r.Context(), vaultID, s.cfg.RegistrationOpen, s.cfg.MaxVaultBytes())
	if err != nil {
		if errors.Is(err, store.ErrRegistrationClosed) {
			writeError(w, http.StatusForbidden, "registration_closed", "new vault registration is disabled on this server")
			return
		}
		if errors.Is(err, store.ErrVaultLimitExceeded) {
			writeError(w, http.StatusInsufficientStorage, "vault_limit_exceeded", "server vault limit reached")
			return
		}
		s.logger.Error("create_vault_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to create vault")
		return
	}

	code := http.StatusOK
	if created {
		code = http.StatusCreated
	}
	writeJSON(w, code, status)
}

func (s *Server) handleVaultStatus(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	status, err := s.db.GetVaultStatus(r.Context(), vaultID, s.cfg.MaxVaultBytes())
	if err != nil {
		if errors.Is(err, store.ErrVaultNotFound) {
			writeError(w, http.StatusNotFound, "vault_not_found", "vault does not exist")
			return
		}
		s.logger.Error("vault_status_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to query vault status")
		return
	}

	writeJSON(w, http.StatusOK, status)
}

type changeItemDTO struct {
	ID          string `json:"id"`
	Seq         int64  `json:"seq,omitempty"`
	UpdatedAtMs int64  `json:"updatedAtMs"`
	Deleted     bool   `json:"deleted"`
	PayloadB64  string `json:"payloadB64"`
}

type getChangesResponse struct {
	Items     []changeItemDTO `json:"items"`
	LatestSeq int64           `json:"latestSeq"`
	HasMore   bool            `json:"hasMore"`
}

func (s *Server) handleGetChanges(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	var sinceSeq int64
	if raw := strings.TrimSpace(r.URL.Query().Get("since")); raw != "" {
		parsed, err := strconv.ParseInt(raw, 10, 64)
		if err != nil || parsed < 0 {
			writeError(w, http.StatusBadRequest, "invalid_since", "since must be a non-negative integer")
			return
		}
		sinceSeq = parsed
	}

	limit := s.cfg.MaxChangesBatch
	if raw := strings.TrimSpace(r.URL.Query().Get("limit")); raw != "" {
		parsed, err := strconv.Atoi(raw)
		if err != nil || parsed <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_limit", "limit must be a positive integer")
			return
		}
		if parsed < limit {
			limit = parsed
		}
	}

	records, latestSeq, hasMore, err := s.db.GetChanges(r.Context(), vaultID, sinceSeq, limit)
	if err != nil {
		if errors.Is(err, store.ErrVaultNotFound) {
			writeError(w, http.StatusNotFound, "vault_not_found", "vault does not exist")
			return
		}
		s.logger.Error("get_changes_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to fetch changes")
		return
	}

	items := make([]changeItemDTO, len(records))
	for i, rec := range records {
		items[i] = changeItemDTO{
			ID:          rec.ID,
			Seq:         rec.Seq,
			UpdatedAtMs: rec.UpdatedAtMs,
			Deleted:     rec.Deleted,
			PayloadB64:  base64.StdEncoding.EncodeToString(rec.Payload),
		}
	}

	writeJSON(w, http.StatusOK, getChangesResponse{
		Items:     items,
		LatestSeq: latestSeq,
		HasMore:   hasMore,
	})
}

type pushChangesRequest struct {
	Items []changeItemDTO `json:"items"`
}

func (s *Server) handlePushChanges(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	// Bound total JSON request body size to avoid memory exhaustion.
	maxBodyBytes := int64(s.cfg.MaxChangesBatch)*s.cfg.MaxPayloadBytes()*2 + 1024*1024
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	var req pushChangesRequest
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	var trailing json.RawMessage
	err := dec.Decode(&req)
	if err == nil {
		err = dec.Decode(&trailing)
		if err == io.EOF {
			err = nil
		} else if err == nil {
			err = errors.New("unexpected trailing JSON")
		}
	}
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			writeError(w, http.StatusRequestEntityTooLarge, "request_too_large", "request body exceeds maximum allowed size")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_json", "invalid JSON request body")
		return
	}

	if len(req.Items) > s.cfg.MaxChangesBatch {
		writeError(w, http.StatusBadRequest, "batch_too_large", "too many items in a single batch")
		return
	}

	maxPayloadBytes := s.cfg.MaxPayloadBytes()
	incoming := make([]store.IncomingChange, len(req.Items))
	for i, item := range req.Items {
		canonicalID, err := store.ParseCanonicalUUID(item.ID)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_item_id", "item id must be a valid UUID")
			return
		}
		if item.UpdatedAtMs <= 0 {
			writeError(w, http.StatusBadRequest, "invalid_updated_at", "updatedAtMs must be a positive epoch timestamp in ms")
			return
		}
		payload, err := decodeBase64Payload(item.PayloadB64)
		if err != nil || len(payload) == 0 {
			writeError(w, http.StatusBadRequest, "invalid_payload", "payloadB64 must be non-empty valid base64")
			return
		}
		if int64(len(payload)) > maxPayloadBytes {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "item payload exceeds maximum allowed size")
			return
		}
		incoming[i] = store.IncomingChange{
			ID:          canonicalID,
			UpdatedAtMs: item.UpdatedAtMs,
			Deleted:     item.Deleted,
			Payload:     payload,
		}
	}

	res, err := s.db.PushChanges(r.Context(), vaultID, incoming, s.cfg.MaxVaultBytes(), s.cfg.MaxVouchersPerVault)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrVaultNotFound):
			writeError(w, http.StatusNotFound, "vault_not_found", "vault does not exist")
		case errors.Is(err, store.ErrQuotaExceeded):
			writeError(w, http.StatusInsufficientStorage, "quota_exceeded", "vault storage quota exceeded")
		case errors.Is(err, store.ErrServerQuotaExceeded):
			writeError(w, http.StatusInsufficientStorage, "server_quota_exceeded", "server storage quota exceeded")
		case errors.Is(err, store.ErrVoucherLimitExceeded):
			writeError(w, http.StatusInsufficientStorage, "voucher_limit_exceeded", "maximum vouchers per vault reached")
		default:
			s.logger.Error("push_changes_failed", "err", err)
			writeError(w, http.StatusInternalServerError, "internal_error", "failed to apply changes")
		}
		return
	}

	writeJSON(w, http.StatusOK, res)
}

func (s *Server) handleDeleteVault(w http.ResponseWriter, r *http.Request) {
	vaultID, ok := VaultIDFromContext(r.Context())
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "missing vault context")
		return
	}

	if _, err := s.db.DeleteVault(r.Context(), vaultID); err != nil {
		s.logger.Error("delete_vault_db_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "failed to delete vault")
		return
	}

	if err := s.blobs.DeleteVault(vaultID); err != nil {
		s.logger.Error("delete_vault_blobs_failed", "err", err)
		writeError(w, http.StatusInternalServerError, "internal_error", "vault deleted in database, failed to remove blob directory")
		return
	}

	w.WriteHeader(http.StatusNoContent)
}

func decodeBase64Payload(s string) ([]byte, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return nil, errors.New("empty")
	}
	if b, err := base64.StdEncoding.DecodeString(s); err == nil {
		return b, nil
	}
	return base64.RawStdEncoding.DecodeString(s)
}
