package api

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"time"

	"bonuri-sgr-sync/internal/config"
	"bonuri-sgr-sync/internal/store"
)

// MetadataStore defines the database operations required by the HTTP API.
type MetadataStore interface {
	Ping(ctx context.Context) error
	CreateOrGetVault(ctx context.Context, vaultID string, registrationOpen bool, maxVaultBytes int64) (store.VaultStatus, bool, error)
	GetVaultStatus(ctx context.Context, vaultID string, maxVaultBytes int64) (store.VaultStatus, error)
	GetChanges(ctx context.Context, vaultID string, sinceSeq int64, limit int) ([]store.VoucherRecord, int64, bool, error)
	PushChanges(ctx context.Context, vaultID string, items []store.IncomingChange, maxVaultBytes int64, maxVouchers int) (store.PushResult, error)
	PutBlobRecord(ctx context.Context, vaultID, blobID string, sizeBytes int64, sha256Hex string, maxVaultBytes int64, onBeforeCommit func() error) error
	GetBlobRecord(ctx context.Context, vaultID, blobID string) (store.BlobRecord, error)
	DeleteBlobRecord(ctx context.Context, vaultID, blobID string) error
	DeleteVault(ctx context.Context, vaultID string) (bool, error)
}

// Server wires HTTP routes, middleware, storage, and configuration.
type Server struct {
	cfg          config.Config
	db           MetadataStore
	blobs        *store.BlobFS
	logger       *slog.Logger
	ipLimiter    *KeyedRateLimiter
	vaultLimiter *KeyedRateLimiter
	requestSlots chan struct{}
	changeSlots  chan struct{}
	healthProbe  chan struct{}
}

// NewServer creates a new API server instance.
func NewServer(cfg config.Config, db MetadataStore, blobs *store.BlobFS, logger *slog.Logger) *Server {
	if logger == nil {
		logger = slog.Default()
	}
	return &Server{
		cfg:          cfg,
		db:           db,
		blobs:        blobs,
		logger:       logger,
		ipLimiter:    NewKeyedRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
		vaultLimiter: NewKeyedRateLimiter(cfg.RateLimitRPS, cfg.RateLimitBurst),
		requestSlots: make(chan struct{}, 8),
		changeSlots:  make(chan struct{}, 2),
		healthProbe:  make(chan struct{}, 1),
	}
}

// Close releases background resources owned by the API server (rate limiter cleaners).
func (s *Server) Close() {
	s.ipLimiter.Stop()
	s.vaultLimiter.Stop()
}

// Handler builds the Go 1.22+ ServeMux wrapped with recovery, logging, CORS, and IP rate limiting.
func (s *Server) Handler() http.Handler {
	mux := http.NewServeMux()

	// Public health check
	mux.HandleFunc("GET /v1/health", s.handleHealth)

	// Optional interactive Swagger UI & OpenAPI 3.0.3 spec (controlled by ENABLE_DOCS)
	if s.cfg.EnableDocs {
		mux.HandleFunc("GET /v1/openapi.yaml", s.handleOpenAPISpec)
		mux.HandleFunc("GET /docs", s.handleSwaggerUI)
		mux.HandleFunc("GET /docs/{$}", s.handleSwaggerUI)
		mux.HandleFunc("GET /docs/init.js", s.handleSwaggerInit)
	}

	// Protected vault endpoints
	mux.Handle("POST /v1/vaults", s.requireAuth(http.HandlerFunc(s.handleCreateVault)))
	mux.Handle("GET /v1/vault/status", s.requireAuth(http.HandlerFunc(s.handleVaultStatus)))
	mux.Handle("GET /v1/vault/changes", s.requireAuth(http.HandlerFunc(s.handleGetChanges)))
	mux.Handle("POST /v1/vault/changes", s.requireAuth(http.HandlerFunc(s.handlePushChanges)))
	mux.Handle("DELETE /v1/vault", s.requireAuth(http.HandlerFunc(s.handleDeleteVault)))

	// Protected blob endpoints
	mux.Handle("PUT /v1/vault/blobs/{blobId}", s.requireAuth(http.HandlerFunc(s.handlePutBlob)))
	mux.Handle("GET /v1/vault/blobs/{blobId}", s.requireAuth(http.HandlerFunc(s.handleGetBlob)))
	mux.Handle("DELETE /v1/vault/blobs/{blobId}", s.requireAuth(http.HandlerFunc(s.handleDeleteBlob)))

	var h http.Handler = mux
	h = s.limitConcurrency(h)
	h = s.corsMiddleware(h)
	h = s.ipRateLimitMiddleware(h)
	h = s.loggingMiddleware(h)
	h = s.recoverMiddleware(h)
	return h
}

func (s *Server) ipRateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "no-store")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		if s.ipLimiter != nil {
			ip := clientIP(r, s.cfg.TrustProxy)
			if !s.ipLimiter.Allow(ip) {
				writeError(w, http.StatusTooManyRequests, "rate_limited", "too many requests from this IP")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) limitConcurrency(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		slots := s.requestSlots
		if r.Method == http.MethodGet && r.URL.Path == "/v1/health" {
			slots = s.healthProbe
		}
		select {
		case slots <- struct{}{}:
			defer func() { <-slots }()
		default:
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusServiceUnavailable, "server_busy", "too many requests in progress")
			return
		}
		if r.URL.Path == "/v1/vault/changes" {
			select {
			case s.changeSlots <- struct{}{}:
				defer func() { <-s.changeSlots }()
			default:
				w.Header().Set("Retry-After", "1")
				writeError(w, http.StatusServiceUnavailable, "server_busy", "too many sync batches in progress")
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) corsMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.cfg.CORSAllowedOrigin != "" {
			w.Header().Set("Access-Control-Allow-Origin", s.cfg.CORSAllowedOrigin)
			w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, X-Server-Key")
			w.Header().Set("Access-Control-Allow-Methods", "GET, POST, PUT, DELETE, OPTIONS")
			if r.Method == http.MethodOptions {
				w.WriteHeader(http.StatusNoContent)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

type statusRecorder struct {
	http.ResponseWriter
	status int
	bytes  int
}

func (sr *statusRecorder) WriteHeader(code int) {
	sr.status = code
	sr.ResponseWriter.WriteHeader(code)
}

func (sr *statusRecorder) Write(b []byte) (int, error) {
	if sr.status == 0 {
		sr.status = http.StatusOK
	}
	n, err := sr.ResponseWriter.Write(b)
	sr.bytes += n
	return n, err
}

func (s *Server) loggingMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		rec := &statusRecorder{ResponseWriter: w, status: http.StatusOK}
		next.ServeHTTP(rec, r)
		s.logger.Info("http_request",
			"method", r.Method,
			"path", r.URL.Path,
			"status", rec.status,
			"bytes", rec.bytes,
			"duration_ms", time.Since(start).Milliseconds(),
		)
	})
}

func (s *Server) recoverMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		defer func() {
			if rec := recover(); rec != nil {
				s.logger.Error("http_panic", "panic", rec, "path", r.URL.Path)
				writeError(w, http.StatusInternalServerError, "internal_error", "internal server error")
			}
		}()
		next.ServeHTTP(w, r)
	})
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeError(w http.ResponseWriter, status int, code, message string) {
	writeJSON(w, status, map[string]string{
		"error":   code,
		"message": message,
	})
}
