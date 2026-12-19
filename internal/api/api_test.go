package api

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync"
	"testing"

	"bonuri-sgr-sync/internal/config"
	"bonuri-sgr-sync/internal/store"
)

func TestProxyClientIP(t *testing.T) {
	tests := []struct {
		name, peer, forwarded, want string
		trust                       bool
	}{
		{"direct peer", "192.0.2.1:1234", "203.0.113.1", "192.0.2.1", true},
		{"loopback proxy", "127.0.0.1:1234", "203.0.113.1, ::ffff:192.0.2.2", "192.0.2.2", true},
		{"invalid forwarding", "[::1]:1234", "unknown", "::1", true},
		{"proxy disabled", "127.0.0.1:1234", "192.0.2.2", "127.0.0.1", false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodGet, "/", nil)
			r.RemoteAddr = tt.peer
			r.Header.Set("X-Forwarded-For", tt.forwarded)
			r.Header.Set("X-Real-IP", "203.0.113.2")
			if got := clientIP(r, tt.trust); got != tt.want {
				t.Fatalf("clientIP = %q, want %q", got, tt.want)
			}
		})
	}
}

// memStore is an in-memory implementation of MetadataStore for fast, deterministic API tests.
type memStore struct {
	mu     sync.Mutex
	vaults map[string]*memVault
}

type memVault struct {
	latestSeq int64
	usedBytes int64
	vouchers  map[string]store.VoucherRecord
	blobs     map[string]store.BlobRecord
}

func newMemStore() *memStore {
	return &memStore{vaults: make(map[string]*memVault)}
}

func (m *memStore) Ping(context.Context) error { return nil }

func (m *memStore) CreateOrGetVault(_ context.Context, vaultID string, registrationOpen bool, maxVaultBytes int64) (store.VaultStatus, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	created := false
	if !ok {
		if !registrationOpen {
			return store.VaultStatus{}, false, store.ErrRegistrationClosed
		}
		v = &memVault{
			vouchers: make(map[string]store.VoucherRecord),
			blobs:    make(map[string]store.BlobRecord),
		}
		m.vaults[vaultID] = v
		created = true
	}
	return store.VaultStatus{
		UsedBytes:    v.usedBytes,
		MaxBytes:     maxVaultBytes,
		VoucherCount: int64(len(v.vouchers)),
		BlobCount:    int64(len(v.blobs)),
		LatestSeq:    v.latestSeq,
	}, created, nil
}

func (m *memStore) GetVaultStatus(_ context.Context, vaultID string, maxVaultBytes int64) (store.VaultStatus, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return store.VaultStatus{}, store.ErrVaultNotFound
	}
	return store.VaultStatus{
		UsedBytes:    v.usedBytes,
		MaxBytes:     maxVaultBytes,
		VoucherCount: int64(len(v.vouchers)),
		BlobCount:    int64(len(v.blobs)),
		LatestSeq:    v.latestSeq,
	}, nil
}

func (m *memStore) GetChanges(_ context.Context, vaultID string, sinceSeq int64, limit int) ([]store.VoucherRecord, int64, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return nil, 0, false, store.ErrVaultNotFound
	}
	var out []store.VoucherRecord
	for _, rec := range v.vouchers {
		if rec.Seq > sinceSeq {
			out = append(out, rec)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Seq < out[j].Seq })
	hasMore := false
	if len(out) > limit {
		hasMore = true
		out = out[:limit]
	}
	return out, v.latestSeq, hasMore, nil
}

func (m *memStore) PushChanges(_ context.Context, vaultID string, items []store.IncomingChange, maxVaultBytes int64, maxVouchers int) (store.PushResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return store.PushResult{}, store.ErrVaultNotFound
	}
	conflicts := make([]store.PushConflict, 0)
	accepted := 0
	for _, item := range items {
		existing, exists := v.vouchers[item.ID]
		if exists && existing.UpdatedAtMs > item.UpdatedAtMs {
			conflicts = append(conflicts, store.PushConflict{
				ID:                item.ID,
				ServerUpdatedAtMs: existing.UpdatedAtMs,
				Reason:            "stale",
			})
			continue
		}
		var oldBytes int64
		if exists {
			oldBytes = int64(len(existing.Payload))
		}
		delta := int64(len(item.Payload)) - oldBytes
		if maxVaultBytes > 0 && v.usedBytes+delta > maxVaultBytes {
			return store.PushResult{}, store.ErrQuotaExceeded
		}
		if !exists && maxVouchers > 0 && len(v.vouchers)+1 > maxVouchers {
			return store.PushResult{}, store.ErrVoucherLimitExceeded
		}
		v.latestSeq++
		v.usedBytes += delta
		v.vouchers[item.ID] = store.VoucherRecord{
			ID:          item.ID,
			Seq:         v.latestSeq,
			UpdatedAtMs: item.UpdatedAtMs,
			Deleted:     item.Deleted,
			Payload:     append([]byte(nil), item.Payload...),
		}
		accepted++
	}
	return store.PushResult{
		LatestSeq:     v.latestSeq,
		AcceptedCount: accepted,
		Conflicts:     conflicts,
	}, nil
}

func (m *memStore) PutBlobRecord(_ context.Context, vaultID, blobID string, sizeBytes int64, sha256Hex string, maxVaultBytes int64, onBeforeCommit func() error) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return store.ErrVaultNotFound
	}
	var oldSize int64
	if existing, exists := v.blobs[blobID]; exists {
		oldSize = existing.SizeBytes
	}
	delta := sizeBytes - oldSize
	if maxVaultBytes > 0 && v.usedBytes+delta > maxVaultBytes {
		return store.ErrQuotaExceeded
	}
	if onBeforeCommit != nil {
		if err := onBeforeCommit(); err != nil {
			return err
		}
	}
	v.usedBytes += delta
	v.blobs[blobID] = store.BlobRecord{
		VaultID:   vaultID,
		BlobID:    blobID,
		SizeBytes: sizeBytes,
		SHA256:    sha256Hex,
	}
	return nil
}

func (m *memStore) GetBlobRecord(_ context.Context, vaultID, blobID string) (store.BlobRecord, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return store.BlobRecord{}, store.ErrBlobNotFound
	}
	rec, exists := v.blobs[blobID]
	if !exists {
		return store.BlobRecord{}, store.ErrBlobNotFound
	}
	return rec, nil
}

func (m *memStore) DeleteBlobRecord(_ context.Context, vaultID, blobID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	v, ok := m.vaults[vaultID]
	if !ok {
		return store.ErrVaultNotFound
	}
	rec, exists := v.blobs[blobID]
	if !exists {
		return store.ErrBlobNotFound
	}
	delete(v.blobs, blobID)
	v.usedBytes -= rec.SizeBytes
	if v.usedBytes < 0 {
		v.usedBytes = 0
	}
	return nil
}

func (m *memStore) DeleteVault(_ context.Context, vaultID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, ok := m.vaults[vaultID]
	delete(m.vaults, vaultID)
	return ok, nil
}

func testBearerToken() string {
	raw := bytes.Repeat([]byte{0x42}, 32)
	return base64.RawURLEncoding.EncodeToString(raw)
}

func TestEndToEndSyncFlow(t *testing.T) {
	cfg := config.Config{
		RegistrationOpen:    true,
		ServerAccessKey:     "secret-key-123",
		MaxVaultMB:          50,
		MaxBlobKB:           64,
		MaxVouchersPerVault: 100,
		MaxChangesBatch:     200,
		MaxPayloadKB:        64,
		RateLimitRPS:        0,
		RateLimitBurst:      10,
	}

	bfs, err := store.NewBlobFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewBlobFS: %v", err)
	}
	ms := newMemStore()
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	srv := NewServer(cfg, ms, bfs, logger)
	defer srv.Close()

	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	token := testBearerToken()
	doReq := func(method, path string, body io.Reader, withKey, withAuth bool) *http.Response {
		t.Helper()
		req, err := http.NewRequest(method, ts.URL+path, body)
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		if withKey {
			req.Header.Set("X-Server-Key", cfg.ServerAccessKey)
		}
		if withAuth {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatalf("Do %s %s: %v", method, path, err)
		}
		return resp
	}

	// 1. Health endpoint does not require auth or server key.
	resp := doReq(http.MethodGet, "/v1/health", nil, false, false)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/health status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 2. Missing X-Server-Key rejected.
	resp = doReq(http.MethodPost, "/v1/vaults", nil, false, true)
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("POST /v1/vaults without key status = %d, want 401", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 3. Create vault (201 Created), then idempotent re-create (200 OK).
	resp = doReq(http.MethodPost, "/v1/vaults", nil, true, true)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /v1/vaults status = %d, want 201", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodPost, "/v1/vaults", nil, true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/vaults second call status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// A second JSON value must be rejected before the first can change vault state.
	resp = doReq(http.MethodPost, "/v1/vault/changes", strings.NewReader(`{"items":[]} {}`), true, true)
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST with trailing JSON status = %d, want 400", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 4. Push voucher changes + verify LWW conflict rejection.
	voucherID := "11111111-2222-3333-4444-555555555555"
	pushBody := map[string]any{
		"items": []map[string]any{
			{
				"id":          voucherID,
				"updatedAtMs": 2000,
				"deleted":     false,
				"payloadB64":  base64.StdEncoding.EncodeToString([]byte("ciphertext-v2")),
			},
		},
	}
	buf, _ := json.Marshal(pushBody)
	resp = doReq(http.MethodPost, "/v1/vault/changes", bytes.NewReader(buf), true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /v1/vault/changes status = %d, want 200", resp.StatusCode)
	}
	var pushRes store.PushResult
	_ = json.NewDecoder(resp.Body).Decode(&pushRes)
	_ = resp.Body.Close()
	if pushRes.LatestSeq != 1 || pushRes.AcceptedCount != 1 || len(pushRes.Conflicts) != 0 {
		t.Fatalf("unexpected pushRes: %+v", pushRes)
	}

	// Push stale update (updatedAtMs=1000 < 2000) -> conflict.
	staleBody := map[string]any{
		"items": []map[string]any{
			{
				"id":          voucherID,
				"updatedAtMs": 1000,
				"deleted":     false,
				"payloadB64":  base64.StdEncoding.EncodeToString([]byte("ciphertext-v1-stale")),
			},
		},
	}
	buf, _ = json.Marshal(staleBody)
	resp = doReq(http.MethodPost, "/v1/vault/changes", bytes.NewReader(buf), true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST stale changes status = %d, want 200", resp.StatusCode)
	}
	pushRes = store.PushResult{}
	_ = json.NewDecoder(resp.Body).Decode(&pushRes)
	_ = resp.Body.Close()
	if pushRes.AcceptedCount != 0 || len(pushRes.Conflicts) != 1 || pushRes.Conflicts[0].ServerUpdatedAtMs != 2000 {
		t.Fatalf("expected 1 stale conflict, got: %+v", pushRes)
	}

	// 5. Pull changes since=0.
	resp = doReq(http.MethodGet, "/v1/vault/changes?since=0&limit=10", nil, true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /v1/vault/changes status = %d, want 200", resp.StatusCode)
	}
	var pullRes getChangesResponse
	_ = json.NewDecoder(resp.Body).Decode(&pullRes)
	_ = resp.Body.Close()
	if len(pullRes.Items) != 1 || pullRes.LatestSeq != 1 || pullRes.HasMore {
		t.Fatalf("unexpected pullRes: %+v", pullRes)
	}

	// 6. Upload, download, and delete encrypted blob.
	blobID := "550e8400-e29b-41d4-a716-446655440000"
	blobBytes := []byte("0x01-nonce-ciphertext-tag")
	resp = doReq(http.MethodPut, "/v1/vault/blobs/"+blobID, bytes.NewReader(blobBytes), true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT blob status = %d, want 200", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/v1/vault/blobs/"+blobID, nil, true, true)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET blob status = %d, want 200", resp.StatusCode)
	}
	if got := resp.Header.Get("Cache-Control"); got != "no-store" {
		t.Fatalf("GET blob Cache-Control = %q, want no-store", got)
	}
	gotBlob, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if !bytes.Equal(gotBlob, blobBytes) {
		t.Fatalf("GET blob mismatch: got %q", string(gotBlob))
	}

	resp = doReq(http.MethodDelete, "/v1/vault/blobs/"+blobID, nil, true, true)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE blob status = %d, want 204", resp.StatusCode)
	}
	_ = resp.Body.Close()

	// 7. Delete entire vault.
	resp = doReq(http.MethodDelete, "/v1/vault", nil, true, true)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("DELETE /v1/vault status = %d, want 204", resp.StatusCode)
	}
	_ = resp.Body.Close()

	resp = doReq(http.MethodGet, "/v1/vault/status", nil, true, true)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET /v1/vault/status after delete = %d, want 404", resp.StatusCode)
	}
	_ = resp.Body.Close()
}

func TestSwaggerDocsEndpoints(t *testing.T) {
	blobs, err := store.NewBlobFS(t.TempDir())
	if err != nil {
		t.Fatalf("NewBlobFS: %v", err)
	}

	// Enabled
	srvOn := NewServer(config.Config{EnableDocs: true}, newMemStore(), blobs, nil)
	defer srvOn.Close()
	tsOn := httptest.NewServer(srvOn.Handler())
	defer tsOn.Close()

	resp, err := http.Get(tsOn.URL + "/v1/openapi.yaml")
	if err != nil {
		t.Fatalf("GET /v1/openapi.yaml: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("openapi: 3.0.3")) {
		t.Fatalf("unexpected /v1/openapi.yaml response: status=%d len=%d", resp.StatusCode, len(body))
	}

	resp, err = http.Get(tsOn.URL + "/docs")
	if err != nil {
		t.Fatalf("GET /docs: %v", err)
	}
	body, _ = io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK || !bytes.Contains(body, []byte("/docs/init.js")) {
		t.Fatalf("unexpected /docs response: status=%d", resp.StatusCode)
	}

	// Disabled
	srvOff := NewServer(config.Config{EnableDocs: false}, newMemStore(), blobs, nil)
	defer srvOff.Close()
	tsOff := httptest.NewServer(srvOff.Handler())
	defer tsOff.Close()

	resp, err = http.Get(tsOff.URL + "/docs")
	if err != nil {
		t.Fatalf("GET /docs (disabled): %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 when EnableDocs=false, got %d", resp.StatusCode)
	}
}
