package config

import (
	"bufio"
	"fmt"
	"os"
	"strconv"
	"strings"
)

// Version is overridden at build time via -ldflags "-X bonuri-sgr-sync/internal/config.Version=..."
var Version = "1.0.0"

// Config holds all runtime settings loaded from environment variables (and optional .env file).
type Config struct {
	ListenAddr         string
	DatabaseURL        string
	BlobsDir           string
	ServerAccessKey    string
	RegistrationOpen   bool
	MaxVaultMB         int64 // 0 = unlimited
	MaxBlobKB          int64 // 0 = unlimited
	MaxVouchersPerVault int   // 0 = unlimited
	MaxChangesBatch    int
	MaxPayloadKB       int64
	InactiveTTLDays    int // 0 = disabled
	RateLimitRPS       float64
	RateLimitBurst     int
	TrustProxy         bool
	CORSAllowedOrigin  string
	EnableDocs         bool
}

// MaxVaultBytes returns the vault quota in bytes (0 = unlimited).
func (c Config) MaxVaultBytes() int64 {
	if c.MaxVaultMB <= 0 {
		return 0
	}
	return c.MaxVaultMB * 1024 * 1024
}

// MaxBlobBytes returns the maximum single blob size in bytes (0 = unlimited).
func (c Config) MaxBlobBytes() int64 {
	if c.MaxBlobKB <= 0 {
		return 0
	}
	return c.MaxBlobKB * 1024
}

// MaxPayloadBytes returns the maximum single encrypted voucher payload size in bytes.
func (c Config) MaxPayloadBytes() int64 {
	if c.MaxPayloadKB <= 0 {
		return 64 * 1024
	}
	return c.MaxPayloadKB * 1024
}

// Load reads optional .env file (if present) without overriding existing OS env vars,
// then parses and validates all configuration fields.
func Load() (Config, error) {
	_ = loadDotEnv(".env")

	cfg := Config{
		ListenAddr:          envString("LISTEN_ADDR", ":8080"),
		DatabaseURL:         strings.TrimSpace(os.Getenv("DATABASE_URL")),
		BlobsDir:            envString("BLOBS_DIR", "./data/blobs"),
		ServerAccessKey:     strings.TrimSpace(os.Getenv("SERVER_ACCESS_KEY")),
		RegistrationOpen:    envBool("REGISTRATION_OPEN", true),
		MaxVaultMB:          envInt64("MAX_VAULT_MB", 50),
		MaxBlobKB:           envInt64("MAX_BLOB_KB", 2048),
		MaxVouchersPerVault: envInt("MAX_VOUCHERS_PER_VAULT", 1000),
		MaxChangesBatch:     envInt("MAX_CHANGES_BATCH", 200),
		MaxPayloadKB:        envInt64("MAX_PAYLOAD_KB", 64),
		InactiveTTLDays:     envInt("INACTIVE_TTL_DAYS", 540),
		RateLimitRPS:        envFloat64("RATE_LIMIT_RPS", 10),
		RateLimitBurst:      envInt("RATE_LIMIT_BURST", 30),
		TrustProxy:          envBool("TRUST_PROXY", false),
		CORSAllowedOrigin:   strings.TrimSpace(os.Getenv("CORS_ALLOWED_ORIGIN")),
		EnableDocs:          envBool("ENABLE_DOCS", true),
	}

	if cfg.DatabaseURL == "" {
		return Config{}, fmt.Errorf("DATABASE_URL is required")
	}
	if cfg.BlobsDir == "" {
		return Config{}, fmt.Errorf("BLOBS_DIR cannot be empty")
	}
	if cfg.MaxChangesBatch <= 0 {
		cfg.MaxChangesBatch = 200
	}
	if cfg.RateLimitRPS < 0 {
		cfg.RateLimitRPS = 0
	}
	if cfg.RateLimitBurst < 1 {
		cfg.RateLimitBurst = 1
	}

	return cfg, nil
}

// loadDotEnv parses simple KEY=VALUE lines from path into the process environment
// only for keys that are not already set.
func loadDotEnv(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()

	scanner := bufio.NewScanner(f)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		if key == "" {
			continue
		}
		if _, exists := os.LookupEnv(key); exists {
			continue
		}
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		_ = os.Setenv(key, val)
	}
	return scanner.Err()
}

func envString(key, fallback string) string {
	if v, ok := os.LookupEnv(key); ok && strings.TrimSpace(v) != "" {
		return strings.TrimSpace(v)
	}
	return fallback
}

func envBool(key string, fallback bool) bool {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	parsed, err := strconv.ParseBool(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt(key string, fallback int) int {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	parsed, err := strconv.Atoi(strings.TrimSpace(v))
	if err != nil {
		return fallback
	}
	return parsed
}

func envInt64(key string, fallback int64) int64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	parsed, err := strconv.ParseInt(strings.TrimSpace(v), 10, 64)
	if err != nil {
		return fallback
	}
	return parsed
}

func envFloat64(key string, fallback float64) float64 {
	v, ok := os.LookupEnv(key)
	if !ok || strings.TrimSpace(v) == "" {
		return fallback
	}
	parsed, err := strconv.ParseFloat(strings.TrimSpace(v), 64)
	if err != nil {
		return fallback
	}
	return parsed
}
