package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"bonuri-sgr-sync/internal/api"
	"bonuri-sgr-sync/internal/config"
	"bonuri-sgr-sync/internal/store"
)

func main() {
	migrateOnly := flag.Bool("migrate", false, "Run PostgreSQL migrations and exit")
	verifyBlobs := flag.Bool("verify-blobs", false, "Verify every blob_records entry exists on disk with matching size and SHA-256, then exit")
	showVersion := flag.Bool("version", false, "Print server version and exit")
	flag.Parse()

	if *showVersion {
		fmt.Printf("bonuri-sync %s\n", config.Version)
		return
	}

	logger := slog.New(slog.NewTextHandler(os.Stdout, &slog.HandlerOptions{
		Level: slog.LevelInfo,
	}))

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config_load_failed", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	db, err := store.NewPostgres(ctx, cfg.DatabaseURL, store.StorageLimits{
		TotalBytes:    cfg.MaxTotalMB * 1024 * 1024,
		Vaults:        cfg.MaxVaults,
		BlobsPerVault: cfg.MaxBlobsPerVault,
	})
	if err != nil {
		logger.Error("postgres_connect_failed", "err", err)
		os.Exit(1)
	}
	defer db.Close()

	if *migrateOnly {
		if err := db.Migrate(ctx); err != nil {
			logger.Error("migrate_failed", "err", err)
			os.Exit(1)
		}
		logger.Info("migrations_applied")
		return
	}

	blobs, err := store.NewBlobFS(cfg.BlobsDir)
	if err != nil {
		logger.Error("blobfs_init_failed", "err", err)
		os.Exit(1)
	}

	if *verifyBlobs {
		os.Exit(runVerifyBlobs(ctx, db, blobs, logger))
	}

	// Ensure schema is up to date on startup (idempotent).
	if err := db.Migrate(ctx); err != nil {
		logger.Error("startup_migrate_failed", "err", err)
		os.Exit(1)
	}

	// Start inactive vault TTL cleanup worker if enabled.
	if cfg.InactiveTTLDays > 0 {
		go runTTLCleanupLoop(ctx, db, blobs, cfg.InactiveTTLDays, logger)
	}

	apiServer := api.NewServer(cfg, db, blobs, logger)
	defer apiServer.Close()

	httpServer := &http.Server{
		Addr:              cfg.ListenAddr,
		Handler:           apiServer.Handler(),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       60 * time.Second,
		WriteTimeout:      60 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    16 * 1024,
	}

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server_starting",
			"version", config.Version,
			"listen", cfg.ListenAddr,
			"blobs_dir", cfg.BlobsDir,
			"registration_open", cfg.RegistrationOpen,
			"max_vault_mb", cfg.MaxVaultMB,
			"max_blob_kb", cfg.MaxBlobKB,
			"inactive_ttl_days", cfg.InactiveTTLDays,
			"server_key_enabled", cfg.ServerAccessKey != "",
		)
		if err := httpServer.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
		close(errCh)
	}()

	select {
	case <-ctx.Done():
		logger.Info("shutdown_signal_received")
	case err := <-errCh:
		if err != nil {
			logger.Error("server_error", "err", err)
			os.Exit(1)
		}
	}

	shutdownCtx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	if err := httpServer.Shutdown(shutdownCtx); err != nil {
		logger.Error("server_shutdown_failed", "err", err)
		os.Exit(1)
	}
	logger.Info("server_stopped")
}

func runVerifyBlobs(ctx context.Context, db *store.PostgresStore, blobs *store.BlobFS, logger *slog.Logger) int {
	records, err := db.ListAllBlobs(ctx)
	if err != nil {
		logger.Error("verify_list_blobs_failed", "err", err)
		return 1
	}

	var failed int
	for _, rec := range records {
		if err := blobs.VerifyBlob(rec.VaultID, rec.BlobID, rec.SizeBytes, rec.SHA256); err != nil {
			failed++
			logger.Error("blob_verification_failed",
				"vault_id", rec.VaultID,
				"blob_id", rec.BlobID,
				"err", err,
			)
		}
	}

	logger.Info("verify_blobs_complete", "total", len(records), "ok", len(records)-failed, "failed", failed)
	if failed > 0 {
		return 1
	}
	return 0
}

func runTTLCleanupLoop(ctx context.Context, db *store.PostgresStore, blobs *store.BlobFS, inactiveDays int, logger *slog.Logger) {
	runOnce := func() {
		cleanupCtx, cancel := context.WithTimeout(ctx, 2*time.Minute)
		defer cancel()

		deletedIDs, err := db.DeleteInactiveVaults(cleanupCtx, inactiveDays)
		if err != nil {
			logger.Error("ttl_cleanup_db_failed", "err", err)
			return
		}
		for _, id := range deletedIDs {
			if err := blobs.DeleteVault(id); err != nil {
				logger.Warn("ttl_cleanup_blobs_failed", "vault_id", id, "err", err)
			}
		}
		if len(deletedIDs) > 0 {
			logger.Info("ttl_cleanup_completed", "deleted_vaults", len(deletedIDs), "inactive_days", inactiveDays)
		}
	}

	// Delay first pass slightly so startup stays snappy.
	initialTimer := time.NewTimer(1 * time.Minute)
	defer initialTimer.Stop()

	select {
	case <-ctx.Done():
		return
	case <-initialTimer.C:
		runOnce()
	}

	ticker := time.NewTicker(24 * time.Hour)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			runOnce()
		}
	}
}
