// Package config reads configuration from environment variables.
package config

import (
	"errors"
	"os"
	"strconv"
	"strings"
	"time"
)

// Config is the process configuration.
type Config struct {
	// DBOwnerURL and DBAppURL are empty when the embedded PostgreSQL is used (ADR-0001).
	DBOwnerURL string
	DBAppURL   string
	// EmbeddedDir and EmbeddedPort apply when no database URL is given.
	EmbeddedDir  string
	EmbeddedPort uint32

	HTTPAddr       string
	JWTSecret      []byte
	AccessTTL      time.Duration
	RefreshTTL     time.Duration
	PlatformToken  string
	AllowedOrigins []string
	Env            string
	OutboxInterval time.Duration
	// FilesDir is where attachments are kept on the local disk (ERP_FILES_DIR), outside any web root.
	FilesDir string
	// UploadMaxBytes limits one uploaded file (ERP_UPLOAD_MAX_MB, default 20).
	UploadMaxBytes int64
}

// Embedded reports whether the process should start its own PostgreSQL.
func (c Config) Embedded() bool { return c.DBAppURL == "" }

const devSecret = "dev-only-secret-change-me-0123456789abcdef"

// Load reads the environment. In production (ERP_ENV=production) secrets must be set explicitly.
func Load() (Config, error) {
	c := Config{
		DBOwnerURL:     os.Getenv("ERP_DB_OWNER_URL"),
		DBAppURL:       os.Getenv("ERP_DB_URL"),
		EmbeddedDir:    env("ERP_EMBEDDED_DIR", ".data/pg"),
		EmbeddedPort:   uint32(envInt("ERP_EMBEDDED_PORT", 54330)),
		HTTPAddr:       env("ERP_HTTP_ADDR", ":8080"),
		JWTSecret:      []byte(env("ERP_JWT_SECRET", devSecret)),
		AccessTTL:      envDur("ERP_ACCESS_TTL", 15*time.Minute),
		RefreshTTL:     envDur("ERP_REFRESH_TTL", 30*24*time.Hour),
		PlatformToken:  os.Getenv("ERP_PLATFORM_TOKEN"),
		Env:            env("ERP_ENV", "development"),
		OutboxInterval: envDur("ERP_OUTBOX_INTERVAL", 2*time.Second),
		FilesDir:       env("ERP_FILES_DIR", ".data/files"),
		UploadMaxBytes: int64(envInt("ERP_UPLOAD_MAX_MB", 20)) << 20,
	}
	if c.UploadMaxBytes <= 0 || c.UploadMaxBytes > 1<<30 {
		return c, errors.New("config: ERP_UPLOAD_MAX_MB must be between 1 and 1024")
	}
	for _, o := range strings.Split(env("ERP_ALLOWED_ORIGINS", "http://localhost:4200"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.AllowedOrigins = append(c.AllowedOrigins, o)
		}
	}
	if c.DBAppURL != "" && c.DBOwnerURL == "" {
		return c, errors.New("config: ERP_DB_OWNER_URL is required when ERP_DB_URL is set (migrations run as the owner role)")
	}
	if c.Env == "production" {
		if string(c.JWTSecret) == devSecret || len(c.JWTSecret) < 32 {
			return c, errors.New("config: ERP_JWT_SECRET must be set to at least 32 characters in production")
		}
		if c.Embedded() {
			return c, errors.New("config: ERP_DB_URL is required in production")
		}
	} else if c.PlatformToken == "" {
		c.PlatformToken = "dev-platform-token"
	}
	if len(c.JWTSecret) < 32 {
		return c, errors.New("config: ERP_JWT_SECRET must be at least 32 characters")
	}
	return c, nil
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func envInt(k string, def int) int {
	if v, err := strconv.Atoi(os.Getenv(k)); err == nil {
		return v
	}
	return def
}

func envDur(k string, def time.Duration) time.Duration {
	if v, err := time.ParseDuration(os.Getenv(k)); err == nil {
		return v
	}
	return def
}
