package config

import (
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	neonDirect = "postgresql://neondb_owner:owner-pass-123@ep-x.us-east-2.aws.neon.tech/neondb?channel_binding=require&sslmode=require"
	neonPooled = "postgresql://neondb_owner:owner-pass-123@ep-x-pooler.us-east-2.aws.neon.tech/neondb?channel_binding=require&sslmode=require"
)

// ADR-0031: Neon's variables alone configure the database; the app login is derived.
func TestLoadNeonDatabaseURLs(t *testing.T) {
	clean(t)
	t.Setenv("DATABASE_URL", neonPooled)
	t.Setenv("DATABASE_URL_UNPOOLED", neonDirect)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBOwnerURL != neonDirect || c.Embedded() {
		t.Fatalf("owner %q embedded=%v: want the direct (unpooled) URL", c.DBOwnerURL, c.Embedded())
	}
	app, err := url.Parse(c.DBAppURL)
	if err != nil {
		t.Fatal(err)
	}
	pw, _ := app.User.Password()
	if app.User.Username() != "erp_app" || app.Host != "ep-x.us-east-2.aws.neon.tech" || app.Path != "/neondb" ||
		app.Query().Get("sslmode") != "require" || app.Query().Get("channel_binding") != "require" {
		t.Fatalf("app URL %s", c.DBAppURL)
	}
	if len(pw) < 32 || pw == "owner-pass-123" {
		t.Fatalf("derived password %q", pw)
	}
	again, _ := Load()
	if again.DBAppURL != c.DBAppURL {
		t.Fatal("the derived password must be the same on every start")
	}

	// Only the pooled URL: it is used as given.
	clean(t)
	t.Setenv("DATABASE_URL", neonPooled)
	if c, err = Load(); err != nil || c.DBOwnerURL != neonPooled {
		t.Fatalf("pooled only: %q %v", c.DBOwnerURL, err)
	}

	// An explicit app password, an explicit app URL, and the ERP variables win.
	clean(t)
	t.Setenv("DATABASE_URL_UNPOOLED", neonDirect)
	t.Setenv("ERP_DB_APP_PASSWORD", "chosen-pass-1")
	if c, _ = Load(); !strings.Contains(c.DBAppURL, "erp_app:chosen-pass-1@") {
		t.Fatalf("app password: %s", c.DBAppURL)
	}
	t.Setenv("ERP_DB_URL", "postgres://erp_app:x@db/erp")
	t.Setenv("ERP_DB_OWNER_URL", "postgres://owner:y@db/erp")
	if c, _ = Load(); c.DBAppURL != "postgres://erp_app:x@db/erp" || c.DBOwnerURL != "postgres://owner:y@db/erp" {
		t.Fatalf("explicit URLs: %+v", c)
	}

	// No password to derive from.
	clean(t)
	t.Setenv("DATABASE_URL", "postgres://owner@db/erp")
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), "ERP_DB_APP_PASSWORD") {
		t.Fatalf("owner without password: %v", err)
	}
}

func TestLoadEnvFile(t *testing.T) {
	clean(t)
	t.Setenv("NEON_BRANCH", "")
	t.Setenv("ERP_ADMIN_NAME", "From Environment")
	p := filepath.Join(t.TempDir(), ".env.local")
	body := "# written by neon env pull\n\nDATABASE_URL_UNPOOLED=\"" + neonDirect + "\"\nexport NEON_BRANCH='production'\nERP_ADMIN_NAME=From File\n"
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ERP_ENV_FILE", p)
	c, err := Load()
	if err != nil {
		t.Fatal(err)
	}
	if c.DBOwnerURL != neonDirect || os.Getenv("NEON_BRANCH") != "production" {
		t.Fatalf("file values not loaded: owner %q branch %q", c.DBOwnerURL, os.Getenv("NEON_BRANCH"))
	}
	if c.AdminName != "From Environment" {
		t.Fatalf("the environment must win over the file: %q", c.AdminName)
	}
	if err := os.WriteFile(p, []byte("not a pair\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(); err == nil || !strings.Contains(err.Error(), ":1:") {
		t.Fatalf("bad line: %v", err)
	}
	t.Setenv("ERP_ENV_FILE", filepath.Join(t.TempDir(), "missing"))
	if _, err := Load(); err == nil {
		t.Fatal("a missing ERP_ENV_FILE must be an error")
	}
}
