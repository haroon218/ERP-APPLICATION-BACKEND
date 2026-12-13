package config

import (
	"strings"
	"testing"
	"time"
)

// vars lists every variable Load reads, so each test starts from a clean environment.
var vars = []string{
	"ERP_DB_OWNER_URL", "ERP_DB_URL", "ERP_EMBEDDED_DIR", "ERP_EMBEDDED_PORT", "ERP_HTTP_ADDR", "ERP_JWT_SECRET",
	"ERP_ACCESS_TTL", "ERP_REFRESH_TTL", "ERP_PLATFORM_TOKEN", "ERP_ENV", "ERP_OUTBOX_INTERVAL", "ERP_FILES_DIR",
	"ERP_UPLOAD_MAX_MB", "ERP_ALLOWED_ORIGINS", "ERP_METRICS", "ERP_METRICS_ADDR", "ERP_METRICS_TOKEN",
	"ERP_CACHE", "ERP_REDIS_URL", "ERP_BUS", "ERP_NATS_URL", "ERP_NATS_STREAM", "ERP_RATE_LIMITS", "ERP_RATE_LIMIT_IP",
	"ERP_RATE_LIMIT_USER", "ERP_ADMIN_EMAIL", "ERP_ADMIN_PASSWORD", "ERP_ADMIN_TENANT", "ERP_ADMIN_NAME",
	"ERP_ADMIN_COMPANY", "ERP_ADMIN_CURRENCY", "ERP_ADMIN_TIMEZONE", "DATABASE_URL", "DATABASE_URL_UNPOOLED",
	"ERP_DB_APP_PASSWORD", "ERP_ENV_FILE", "ERP_MFA_KEYS", "PORT", "ERP_PATCH_DATA",
}

func clean(t *testing.T) {
	t.Helper()
	for _, k := range vars {
		t.Setenv(k, "") // empty is "not set" for every variable Load reads
	}
}

const secret = "0123456789abcdef0123456789abcdef-test"

func TestLoadDefaults(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if !c.Embedded() || c.EmbeddedDir != ".data/pg" || c.EmbeddedPort != 54330 {
		t.Errorf("embedded db: %v %q %d", c.Embedded(), c.EmbeddedDir, c.EmbeddedPort)
	}
	if c.HTTPAddr != ":8080" || c.Env != "development" || c.Production() {
		t.Errorf("addr %q env %q", c.HTTPAddr, c.Env)
	}
	if c.AccessTTL != 15*time.Minute || c.RefreshTTL != 30*24*time.Hour || c.OutboxInterval != 2*time.Second {
		t.Errorf("durations: %s %s %s", c.AccessTTL, c.RefreshTTL, c.OutboxInterval)
	}
	if c.UploadMaxBytes != 20<<20 || c.FilesDir != ".data/files" {
		t.Errorf("files: %d %q", c.UploadMaxBytes, c.FilesDir)
	}
	if len(c.AllowedOrigins) != 1 || c.AllowedOrigins[0] != "http://localhost:4200" {
		t.Errorf("origins: %v", c.AllowedOrigins)
	}
	if c.PlatformToken != "dev-platform-token" || string(c.JWTSecret) != devSecret {
		t.Errorf("dev secrets: %q", c.PlatformToken)
	}
	if !c.MetricsEnabled || c.MetricsAddr != "" || c.MetricsToken != "" {
		t.Errorf("metrics: %v %q", c.MetricsEnabled, c.MetricsAddr)
	}
	if c.Cache != "memory" || c.Bus != "inprocess" || c.NATSStream != "ERP_EVENTS" || !c.RateLimits || c.RateIPPerMin != 1200 || c.RateUserPerMin != 600 {
		t.Errorf("cache/bus/rate limits: %q %q %q %v %d %d", c.Cache, c.Bus, c.NATSStream, c.RateLimits, c.RateIPPerMin, c.RateUserPerMin)
	}
}

func TestLoadOverrides(t *testing.T) {
	clean(t)
	t.Setenv("ERP_DB_OWNER_URL", "postgres://owner@db/erp")
	t.Setenv("ERP_DB_URL", "postgres://app@db/erp")
	t.Setenv("ERP_EMBEDDED_PORT", "55000")
	t.Setenv("ERP_HTTP_ADDR", "127.0.0.1:9000")
	t.Setenv("ERP_JWT_SECRET", secret)
	t.Setenv("ERP_ACCESS_TTL", "5m")
	t.Setenv("ERP_REFRESH_TTL", "72h")
	t.Setenv("ERP_PLATFORM_TOKEN", "platform-token-xyz")
	t.Setenv("ERP_ENV", "production")
	t.Setenv("ERP_MFA_KEYS", "k1:test")
	t.Setenv("ERP_OUTBOX_INTERVAL", "500ms")
	t.Setenv("ERP_UPLOAD_MAX_MB", "5")
	t.Setenv("ERP_ALLOWED_ORIGINS", " https://erp.example.com , ,https://admin.example.com")
	t.Setenv("ERP_METRICS", "off")
	t.Setenv("ERP_METRICS_ADDR", "127.0.0.1:9090")
	t.Setenv("ERP_METRICS_TOKEN", "scrape-token-0123456789")
	t.Setenv("ERP_CACHE", "redis")
	t.Setenv("ERP_REDIS_URL", "redis://cache:6379/0")
	t.Setenv("ERP_BUS", "nats")
	t.Setenv("ERP_NATS_URL", "nats://bus:4222")
	t.Setenv("ERP_RATE_LIMITS", "off")
	t.Setenv("ERP_RATE_LIMIT_IP", "300")
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.Embedded() || c.DBOwnerURL != "postgres://owner@db/erp" || c.EmbeddedPort != 55000 || c.HTTPAddr != "127.0.0.1:9000" {
		t.Errorf("db/addr: %+v", c)
	}
	if !c.Production() || c.AccessTTL != 5*time.Minute || c.RefreshTTL != 72*time.Hour || c.OutboxInterval != 500*time.Millisecond {
		t.Errorf("env/durations: %+v", c)
	}
	if c.PlatformToken != "platform-token-xyz" || string(c.JWTSecret) != secret || c.UploadMaxBytes != 5<<20 {
		t.Errorf("secrets/upload: %+v", c)
	}
	if len(c.AllowedOrigins) != 2 || c.AllowedOrigins[1] != "https://admin.example.com" {
		t.Errorf("origins: %q", c.AllowedOrigins)
	}
	if c.MetricsEnabled || c.MetricsAddr != "127.0.0.1:9090" || c.MetricsToken != "scrape-token-0123456789" {
		t.Errorf("metrics: %+v", c)
	}
	if c.Cache != "redis" || c.RedisURL != "redis://cache:6379/0" || c.Bus != "nats" || c.NATSURL != "nats://bus:4222" || c.RateLimits || c.RateIPPerMin != 300 {
		t.Errorf("cache/bus/rate limits: %+v", c)
	}
}

func TestLoadInvalid(t *testing.T) {
	cases := []struct {
		name string
		env  map[string]string
		want string // in the error
	}{
		{"port not a number", map[string]string{"ERP_EMBEDDED_PORT": "abc"}, "ERP_EMBEDDED_PORT"},
		{"port out of range", map[string]string{"ERP_EMBEDDED_PORT": "70000"}, "between 1 and 65535"},
		{"bad duration", map[string]string{"ERP_ACCESS_TTL": "15 minutes"}, "ERP_ACCESS_TTL"},
		{"zero duration", map[string]string{"ERP_OUTBOX_INTERVAL": "0s"}, "ERP_OUTBOX_INTERVAL must be positive"},
		{"access longer than refresh", map[string]string{"ERP_ACCESS_TTL": "48h", "ERP_REFRESH_TTL": "24h"}, "not be longer"},
		{"upload too big", map[string]string{"ERP_UPLOAD_MAX_MB": "4096"}, "ERP_UPLOAD_MAX_MB"},
		{"upload zero", map[string]string{"ERP_UPLOAD_MAX_MB": "0"}, "ERP_UPLOAD_MAX_MB"},
		{"unknown env", map[string]string{"ERP_ENV": "prod"}, "ERP_ENV"},
		{"metrics flag", map[string]string{"ERP_METRICS": "maybe"}, "ERP_METRICS"},
		{"short metrics token", map[string]string{"ERP_METRICS_TOKEN": "short"}, "ERP_METRICS_TOKEN"},
		{"unknown cache", map[string]string{"ERP_CACHE": "memcached"}, "ERP_CACHE"},
		{"redis without url", map[string]string{"ERP_CACHE": "redis"}, "ERP_REDIS_URL"},
		{"unknown bus", map[string]string{"ERP_BUS": "kafka"}, "ERP_BUS"},
		{"nats without url", map[string]string{"ERP_BUS": "nats"}, "ERP_NATS_URL"},
		{"rate limit zero", map[string]string{"ERP_RATE_LIMIT_USER": "0"}, "ERP_RATE_LIMIT_USER"},
		{"app url without owner url", map[string]string{"ERP_DB_URL": "postgres://app@db/erp"}, "ERP_DB_OWNER_URL"},
		{"short secret", map[string]string{"ERP_JWT_SECRET": "too-short"}, "ERP_JWT_SECRET"},
		{"production with the dev secret", map[string]string{"ERP_ENV": "production", "ERP_DB_URL": "x", "ERP_DB_OWNER_URL": "y", "ERP_MFA_KEYS": "k1:test"}, "ERP_JWT_SECRET"},
		{"production without a database", map[string]string{"ERP_ENV": "production", "ERP_JWT_SECRET": secret, "ERP_MFA_KEYS": "k1:test"}, "set DATABASE_URL_UNPOOLED"},
		{"production without MFA keys", map[string]string{"ERP_ENV": "production", "ERP_JWT_SECRET": secret, "DATABASE_URL_UNPOOLED": "postgres://owner:longpassword@db/erp"}, "ERP_MFA_KEYS"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clean(t)
			for k, v := range tc.env {
				t.Setenv(k, v)
			}
			_, err := Load()
			if err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Fatalf("err = %v, want it to mention %q", err, tc.want)
			}
		})
	}

	// Several mistakes are reported together.
	clean(t)
	t.Setenv("ERP_EMBEDDED_PORT", "x")
	t.Setenv("ERP_REFRESH_TTL", "y")
	_, err := Load()
	if err == nil || !strings.Contains(err.Error(), "ERP_EMBEDDED_PORT") || !strings.Contains(err.Error(), "ERP_REFRESH_TTL") {
		t.Fatalf("joined errors: %v", err)
	}
	// A production service with nothing set (a Render service made by hand) hears about every missing
	// setting at once, not about the embedded database it cannot start.
	clean(t)
	t.Setenv("ERP_ENV", "production")
	_, err = Load()
	for _, want := range []string{"DATABASE_URL_UNPOOLED", "ERP_JWT_SECRET", "ERP_MFA_KEYS"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("production with nothing set: %v, want it to mention %s", err, want)
		}
	}
	// Outside production no platform token is needed; in production it stays empty (platform API off).
	clean(t)
	t.Setenv("ERP_ENV", "production")
	t.Setenv("ERP_MFA_KEYS", "k1:test")
	t.Setenv("ERP_JWT_SECRET", secret)
	t.Setenv("ERP_DB_URL", "postgres://app@db/erp")
	t.Setenv("ERP_DB_OWNER_URL", "postgres://owner@db/erp")
	c, err := Load()
	if err != nil || c.PlatformToken != "" {
		t.Fatalf("production without platform token: %v %q", err, c.PlatformToken)
	}
}

// A host such as Render gives the port in PORT; ERP_HTTP_ADDR still wins.
func TestLoadListensOnPORT(t *testing.T) {
	clean(t)
	t.Setenv("PORT", "10000")
	c, err := Load()
	if err != nil || c.HTTPAddr != ":10000" {
		t.Fatalf("PORT: %v %q", err, c.HTTPAddr)
	}
	t.Setenv("ERP_HTTP_ADDR", "127.0.0.1:9000")
	if c, err = Load(); err != nil || c.HTTPAddr != "127.0.0.1:9000" {
		t.Fatalf("ERP_HTTP_ADDR over PORT: %v %q", err, c.HTTPAddr)
	}
}

// ADR-0031: the first sign-in is seeded only when both ERP_ADMIN_EMAIL and ERP_ADMIN_PASSWORD are set.
func TestLoadAdminSeed(t *testing.T) {
	clean(t)
	c, err := Load()
	if err != nil || c.SeedAdmin() {
		t.Fatalf("no admin variables: seed=%v err=%v", c.SeedAdmin(), err)
	}
	t.Setenv("ERP_ADMIN_EMAIL", "admin@example.com")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ERP_ADMIN_PASSWORD") {
		t.Fatalf("email without password: %v", err)
	}
	t.Setenv("ERP_ADMIN_PASSWORD", "a-long-password-1")
	c, err = Load()
	if err != nil || !c.SeedAdmin() {
		t.Fatalf("both set: seed=%v err=%v", c.SeedAdmin(), err)
	}
	if c.AdminTenant != "main" || c.AdminName != "Super Admin" || c.AdminCompany != "My Company" || c.AdminCurrency != "" {
		t.Fatalf("defaults: %+v", c)
	}
	t.Setenv("ERP_ADMIN_TENANT", "acme")
	if c, _ = Load(); c.AdminTenant != "acme" {
		t.Fatalf("tenant override: %q", c.AdminTenant)
	}
}
