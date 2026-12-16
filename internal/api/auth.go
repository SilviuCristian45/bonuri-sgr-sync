package api

import (
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"net/http"
	"strings"
)

type ctxKey int

const vaultIDContextKey ctxKey = 1

// VaultIDFromContext extracts the authenticated vault_id stored by RequireAuth.
func VaultIDFromContext(ctx context.Context) (string, bool) {
	id, ok := ctx.Value(vaultIDContextKey).(string)
	return id, ok && id != ""
}

// DeriveVaultID decodes a base64url-encoded authToken (with or without padding)
// and returns hex(SHA256(authToken)) as a 64-character lowercase hex string.
func DeriveVaultID(bearerToken string) (string, bool) {
	token := strings.TrimSpace(bearerToken)
	if token == "" {
		return "", false
	}
	// Accept both unpadded (RFC 4648 base64url) and padded base64url.
	token = strings.TrimRight(token, "=")
	raw, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil {
		return "", false
	}
	// Spec uses 32-byte HKDF output; reject weak/short tokens (<16 bytes) or oversized (>128 bytes).
	if len(raw) < 16 || len(raw) > 128 {
		return "", false
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), true
}

// requireServerKey validates the optional X-Server-Key header when configured.
func (s *Server) requireServerKey(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.ServerAccessKey != "" {
			provided := r.Header.Get("X-Server-Key")
			if subtle.ConstantTimeCompare([]byte(provided), []byte(s.cfg.ServerAccessKey)) != 1 {
				writeError(w, http.StatusUnauthorized, "invalid_server_key", "missing or invalid X-Server-Key")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// requireAuth validates X-Server-Key (if enabled), parses Authorization: Bearer <token>,
// derives vault_id = hex(SHA256(authToken)), applies per-vault rate limiting,
// and attaches vault_id to the request context.
func (s *Server) requireAuth(next http.Handler) http.Handler {
	return s.requireServerKey(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authHeader := r.Header.Get("Authorization")
		if authHeader == "" {
			writeError(w, http.StatusUnauthorized, "missing_auth", "Authorization header is required")
			return
		}
		scheme, token, ok := strings.Cut(authHeader, " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			writeError(w, http.StatusUnauthorized, "invalid_auth", "Authorization header must use Bearer scheme")
			return
		}

		vaultID, valid := DeriveVaultID(token)
		if !valid {
			writeError(w, http.StatusUnauthorized, "invalid_token", "invalid Bearer token format")
			return
		}

		if s.vaultLimiter != nil && !s.vaultLimiter.Allow(vaultID) {
			writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests for this vault")
			return
		}

		ctx := context.WithValue(r.Context(), vaultIDContextKey, vaultID)
		next.ServeHTTP(w, r.WithContext(ctx))
	}))
}
