package config

import (
	"bufio"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"net/url"
	"os"
	"strings"
)

// AppRole is the login the API and workers use; Row-Level Security applies to it (migration 0001).
const AppRole = "erp_app"

// databaseURLs returns the migration (owner) and application connection strings (ADR-0031).
//
// Owner: ERP_DB_OWNER_URL, else Neon's DATABASE_URL_UNPOOLED, else DATABASE_URL. Neon's direct
// (unpooled) string comes first: migrations and the API's session state need a direct connection.
//
// App: ERP_DB_URL, else the owner URL with the login erp_app and the password ERP_DB_APP_PASSWORD,
// or, without one, a password derived from the owner's (HMAC-SHA256). Whoever knows the owner
// password can already do everything erp_app can, so deriving it adds no exposure, and a hosted
// database needs one variable. db.EnsureAppLogin gives erp_app that password on start.
//
// Both empty means the embedded PostgreSQL.
func databaseURLs() (owner, app string, err error) {
	owner = firstSet("ERP_DB_OWNER_URL", "DATABASE_URL_UNPOOLED", "DATABASE_URL")
	app = os.Getenv("ERP_DB_URL")
	if app != "" || owner == "" {
		return owner, app, nil
	}
	app, err = AppURLFor(owner, os.Getenv("ERP_DB_APP_PASSWORD"))
	return owner, app, err
}

// AppURLFor returns ownerURL with erp_app as the login. An empty password is derived from the owner's.
func AppURLFor(ownerURL, password string) (string, error) {
	u, err := url.Parse(ownerURL)
	if err != nil || u.Scheme == "" || u.Host == "" {
		return "", errors.New("the database URL must look like postgresql://user:password@host/db")
	}
	if password == "" {
		ownerPW, _ := u.User.Password()
		if len(ownerPW) < 8 {
			return "", errors.New("set ERP_DB_URL or ERP_DB_APP_PASSWORD: the owner URL has no password to derive the app login's from")
		}
		m := hmac.New(sha256.New, []byte(ownerPW))
		m.Write([]byte("erp/db/" + AppRole + "/v1"))
		password = base64.RawURLEncoding.EncodeToString(m.Sum(nil))
	}
	u.User = url.UserPassword(AppRole, password)
	return u.String(), nil
}

func firstSet(keys ...string) string {
	for _, k := range keys {
		if v := strings.TrimSpace(os.Getenv(k)); v != "" {
			return v
		}
	}
	return ""
}

// LoadEnvFile sets the KEY=VALUE lines of a dotenv file (as `neon env pull` writes them) that are not
// already set (non-empty) in the environment. Blank lines, # comments and an "export " prefix are
// allowed; values may be wrapped in single or double quotes.
func LoadEnvFile(path string) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	s := bufio.NewScanner(f)
	for n := 1; s.Scan(); n++ {
		line := strings.TrimSpace(s.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		line = strings.TrimPrefix(line, "export ")
		k, v, ok := strings.Cut(line, "=")
		k = strings.TrimSpace(k)
		if !ok || k == "" || strings.ContainsAny(k, " \t") {
			return fmt.Errorf("%s:%d: not KEY=VALUE", path, n)
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && (v[0] == '"' && v[len(v)-1] == '"' || v[0] == '\'' && v[len(v)-1] == '\'') {
			v = v[1 : len(v)-1]
		}
		if os.Getenv(k) != "" { // set and not empty: the environment wins
			continue
		}
		if err := os.Setenv(k, v); err != nil {
			return err
		}
	}
	return s.Err()
}
