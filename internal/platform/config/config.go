// Package config reads configuration from environment variables.
package config

import (
	"errors"
	"fmt"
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

	// Metrics (Prometheus text format, GET /metrics). ERP_METRICS=off turns them off.
	MetricsEnabled bool
	// MetricsAddr (ERP_METRICS_ADDR, e.g. 127.0.0.1:9090) serves /metrics on a separate, internal
	// listener instead of the public one.
	MetricsAddr string
	// MetricsToken (ERP_METRICS_TOKEN) lets a scraper read /metrics on the public listener with
	// "Authorization: Bearer <token>". Without it the public /metrics answers only loopback callers
	// outside production, and nobody in production.
	MetricsToken string

	// Cache (ERP_CACHE): "memory" (default, one instance) or "redis" (ERP_REDIS_URL), which also
	// holds the rate-limit buckets so every instance shares them (ADR-0030).
	Cache    string
	RedisURL string
	// Bus (ERP_BUS): "inprocess" (default) or "nats": NATS JetStream at ERP_NATS_URL, stream
	// ERP_NATS_STREAM (default ERP_EVENTS).
	Bus        string
	NATSURL    string
	NATSStream string
	// Rate limits (docs/16 §9). ERP_RATE_LIMITS=off turns them off. ERP_RATE_LIMIT_IP and
	// ERP_RATE_LIMIT_USER are requests a minute per client address and per signed-in user (API
	// keys have their own limit, set per key).
	RateLimits     bool
	RateIPPerMin   int
	RateUserPerMin int

	// First sign-in of a new deployment (ADR-0031). When ERP_ADMIN_EMAIL and ERP_ADMIN_PASSWORD are
	// set, the API creates, right after the migrations and only if missing: the company account
	// ERP_ADMIN_TENANT (default "main") with an owner user, and a platform operator, both with that
	// email and password. ERP_ADMIN_NAME, ERP_ADMIN_COMPANY, ERP_ADMIN_CURRENCY and
	// ERP_ADMIN_TIMEZONE are optional.
	AdminEmail    string
	AdminPassword string
	AdminTenant   string
	AdminName     string
	AdminCompany  string
	AdminCurrency string
	AdminTimezone string

	// PatchData (ERP_PATCH_DATA, default on) adds missing reference data (units, reason codes, accounts,
	// built-in roles, the current fiscal year) to every existing company on start (ADR-0033).
	PatchData bool
}

// SeedAdmin reports whether the first sign-in should be seeded.
func (c Config) SeedAdmin() bool { return c.AdminEmail != "" }

// Embedded reports whether the process should start its own PostgreSQL.
func (c Config) Embedded() bool { return c.DBAppURL == "" }

// Production reports whether ERP_ENV is production.
func (c Config) Production() bool { return c.Env == "production" }

const devSecret = "dev-only-secret-change-me-0123456789abcdef"

// Load reads the environment. In production (ERP_ENV=production) secrets must be set explicitly.
// A variable that is set but cannot be parsed is an error, not a silent default.
func Load() (Config, error) {
	// ERP_ENV_FILE (e.g. ../.env.local written by `neon deploy`) fills variables that are not set yet.
	// Opt-in, so a plain local run keeps the embedded database (ADR-0031).
	if f := os.Getenv("ERP_ENV_FILE"); f != "" {
		if err := LoadEnvFile(f); err != nil {
			return Config{}, fmt.Errorf("config: ERP_ENV_FILE: %w", err)
		}
	}
	var errs []error
	p := parser{errs: &errs}
	ownerURL, appURL, dbErr := databaseURLs()
	if dbErr != nil {
		errs = append(errs, dbErr)
	}
	c := Config{
		DBOwnerURL:     ownerURL,
		DBAppURL:       appURL,
		EmbeddedDir:    env("ERP_EMBEDDED_DIR", ".data/pg"),
		HTTPAddr:       env("ERP_HTTP_ADDR", listenAddr()),
		JWTSecret:      []byte(env("ERP_JWT_SECRET", devSecret)),
		AccessTTL:      p.dur("ERP_ACCESS_TTL", 15*time.Minute),
		RefreshTTL:     p.dur("ERP_REFRESH_TTL", 30*24*time.Hour),
		PlatformToken:  os.Getenv("ERP_PLATFORM_TOKEN"),
		Env:            env("ERP_ENV", "development"),
		OutboxInterval: p.dur("ERP_OUTBOX_INTERVAL", 2*time.Second),
		FilesDir:       env("ERP_FILES_DIR", ".data/files"),
		MetricsEnabled: p.boolean("ERP_METRICS", true),
		MetricsAddr:    os.Getenv("ERP_METRICS_ADDR"),
		MetricsToken:   os.Getenv("ERP_METRICS_TOKEN"),
		Cache:          env("ERP_CACHE", "memory"),
		RedisURL:       os.Getenv("ERP_REDIS_URL"),
		Bus:            env("ERP_BUS", "inprocess"),
		NATSURL:        os.Getenv("ERP_NATS_URL"),
		NATSStream:     env("ERP_NATS_STREAM", "ERP_EVENTS"),
		RateLimits:     p.boolean("ERP_RATE_LIMITS", true),
		RateIPPerMin:   p.integer("ERP_RATE_LIMIT_IP", 1200),
		RateUserPerMin: p.integer("ERP_RATE_LIMIT_USER", 600),
		AdminEmail:     strings.TrimSpace(os.Getenv("ERP_ADMIN_EMAIL")),
		AdminPassword:  os.Getenv("ERP_ADMIN_PASSWORD"),
		AdminTenant:    env("ERP_ADMIN_TENANT", "main"),
		AdminName:      env("ERP_ADMIN_NAME", "Super Admin"),
		AdminCompany:   env("ERP_ADMIN_COMPANY", "My Company"),
		AdminCurrency:  os.Getenv("ERP_ADMIN_CURRENCY"),
		AdminTimezone:  os.Getenv("ERP_ADMIN_TIMEZONE"),
		PatchData:      p.boolean("ERP_PATCH_DATA", true),
	}
	if (c.AdminEmail == "") != (c.AdminPassword == "") {
		errs = append(errs, errors.New("ERP_ADMIN_EMAIL and ERP_ADMIN_PASSWORD must be set together"))
	}
	switch {
	case c.Cache != "memory" && c.Cache != "redis":
		errs = append(errs, fmt.Errorf("ERP_CACHE must be memory or redis, got %q", c.Cache))
	case c.Cache == "redis" && c.RedisURL == "":
		errs = append(errs, errors.New("ERP_REDIS_URL is required when ERP_CACHE=redis"))
	}
	switch {
	case c.Bus != "inprocess" && c.Bus != "nats":
		errs = append(errs, fmt.Errorf("ERP_BUS must be inprocess or nats, got %q", c.Bus))
	case c.Bus == "nats" && c.NATSURL == "":
		errs = append(errs, errors.New("ERP_NATS_URL is required when ERP_BUS=nats"))
	}
	if c.RateIPPerMin < 1 || c.RateUserPerMin < 1 {
		errs = append(errs, errors.New("ERP_RATE_LIMIT_IP and ERP_RATE_LIMIT_USER must be at least 1 a minute"))
	}
	port := p.integer("ERP_EMBEDDED_PORT", 54330)
	if port < 1 || port > 65535 {
		errs = append(errs, fmt.Errorf("ERP_EMBEDDED_PORT must be between 1 and 65535, got %d", port))
	}
	c.EmbeddedPort = uint32(port)
	mb := p.integer("ERP_UPLOAD_MAX_MB", 20)
	if mb < 1 || mb > 1024 {
		errs = append(errs, errors.New("ERP_UPLOAD_MAX_MB must be between 1 and 1024"))
	}
	c.UploadMaxBytes = int64(mb) << 20
	for _, d := range []struct {
		name string
		v    time.Duration
	}{{"ERP_ACCESS_TTL", c.AccessTTL}, {"ERP_REFRESH_TTL", c.RefreshTTL}, {"ERP_OUTBOX_INTERVAL", c.OutboxInterval}} {
		if d.v <= 0 {
			errs = append(errs, fmt.Errorf("%s must be positive, got %s", d.name, d.v))
		}
	}
	if c.RefreshTTL > 0 && c.AccessTTL > c.RefreshTTL {
		errs = append(errs, errors.New("ERP_ACCESS_TTL must not be longer than ERP_REFRESH_TTL"))
	}
	switch c.Env {
	case "development", "test", "staging", "production":
	default:
		errs = append(errs, fmt.Errorf("ERP_ENV must be development, test, staging or production, got %q", c.Env))
	}
	if c.MetricsToken != "" && len(c.MetricsToken) < 16 {
		errs = append(errs, errors.New("ERP_METRICS_TOKEN must be at least 16 characters"))
	}
	if len(errs) > 0 {
		return c, fmt.Errorf("config: %w", errors.Join(errs...))
	}

	for _, o := range strings.Split(env("ERP_ALLOWED_ORIGINS", "http://localhost:4200"), ",") {
		if o = strings.TrimSpace(o); o != "" {
			c.AllowedOrigins = append(c.AllowedOrigins, o)
		}
	}
	if c.DBAppURL != "" && c.DBOwnerURL == "" {
		return c, errors.New("config: ERP_DB_OWNER_URL is required when ERP_DB_URL is set (migrations run as the owner role)")
	}
	if c.Production() {
		// Every missing setting at once, so a hosted service (Render) needs one redeploy, not three.
		var missing []error
		if c.Embedded() {
			missing = append(missing, errors.New("a database is required in production: set DATABASE_URL_UNPOOLED "+
				"(Neon's direct connection string), or ERP_DB_OWNER_URL and ERP_DB_URL"))
		}
		if string(c.JWTSecret) == devSecret || len(c.JWTSecret) < 32 {
			missing = append(missing, errors.New("ERP_JWT_SECRET must be set to at least 32 characters in production"))
		}
		if os.Getenv("ERP_MFA_KEYS") == "" {
			missing = append(missing, errors.New("ERP_MFA_KEYS must be set in production (k1:<32 random bytes, base64>)"))
		}
		if len(missing) > 0 {
			return c, fmt.Errorf("config: %w", errors.Join(missing...))
		}
	} else if c.PlatformToken == "" {
		c.PlatformToken = "dev-platform-token"
	}
	if len(c.JWTSecret) < 32 {
		return c, errors.New("config: ERP_JWT_SECRET must be at least 32 characters")
	}
	return c, nil
}

// listenAddr is the default for ERP_HTTP_ADDR: the PORT a host such as Render gives the service,
// else :8080.
func listenAddr() string {
	if p := strings.TrimSpace(os.Getenv("PORT")); p != "" {
		return ":" + p
	}
	return ":8080"
}

func env(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// parser reads typed variables and collects the ones that do not parse.
type parser struct{ errs *[]error }

func (p parser) integer(k string, def int) int {
	s := strings.TrimSpace(os.Getenv(k))
	if s == "" {
		return def
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		*p.errs = append(*p.errs, fmt.Errorf("%s=%q is not a whole number", k, s))
		return def
	}
	return v
}

func (p parser) dur(k string, def time.Duration) time.Duration {
	s := strings.TrimSpace(os.Getenv(k))
	if s == "" {
		return def
	}
	v, err := time.ParseDuration(s)
	if err != nil {
		*p.errs = append(*p.errs, fmt.Errorf("%s=%q is not a duration (use e.g. 15m, 2s, 720h)", k, s))
		return def
	}
	return v
}

func (p parser) boolean(k string, def bool) bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv(k))) {
	case "":
		return def
	case "1", "true", "on", "yes":
		return true
	case "0", "false", "off", "no":
		return false
	}
	*p.errs = append(*p.errs, fmt.Errorf("%s=%q must be on or off", k, os.Getenv(k)))
	return def
}
