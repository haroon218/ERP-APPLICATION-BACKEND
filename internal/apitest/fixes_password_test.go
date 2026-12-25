package apitest

import (
	"net/http"
	"strings"
	"testing"
)

type tokens struct {
	Access  string `json:"access_token"`
	Refresh string `json:"refresh_token"`
}

func (a *api) login(t *testing.T, slug, email, pw string, want int) tokens {
	t.Helper()
	r := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": pw}, nil)
	if r.status != want {
		t.Fatalf("login: status %d, want %d; body %s", r.status, want, r.body)
	}
	var out tokens
	if want == http.StatusOK {
		r.decode(t, &out)
	}
	return out
}

// A signed-in user changes their own password: the current one is needed, their other sessions end, the
// one that made the change goes on, and only the new password signs in.
func TestChangeOwnPassword(t *testing.T) {
	a := newAPI(t)
	_, p := a.signUp("Changer")
	email := "owner@" + p.Slug + ".test"
	here, there := a.login(t, p.Slug, email, password, 200), a.login(t, p.Slug, email, password, 200)
	me := session{a: a, token: here.Access, company: p.CompanyID.String()}
	const next = "another-strong-pass-2"
	put := func(cur, pw string) resp {
		return me.do(http.MethodPost, "/api/v1/auth/password", map[string]string{"current_password": cur, "password": pw})
	}
	expectProblem(t, put("not-the-password", next), http.StatusUnprocessableEntity, "invalid_password")
	expectProblem(t, put(password, password), http.StatusUnprocessableEntity, "same_password")
	if r := put(password, "short"); r.status != http.StatusUnprocessableEntity {
		t.Fatalf("weak password: %d %s", r.status, r.body)
	}
	if r := a.do(http.MethodPost, "/api/v1/auth/password", map[string]string{"current_password": password, "password": next}, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("not signed in: %d %s", r.status, r.body)
	}
	if r := put(password, next); r.status != http.StatusNoContent {
		t.Fatalf("change: %d %s", r.status, r.body)
	}
	refresh := func(tok string) int {
		return a.do(http.MethodPost, "/api/v1/auth/refresh", map[string]string{"refresh_token": tok}, nil).status
	}
	if s := refresh(there.Refresh); s != http.StatusUnauthorized {
		t.Errorf("the other session is still alive: %d", s)
	}
	if s := refresh(here.Refresh); s != http.StatusOK {
		t.Errorf("the session that changed the password ended: %d", s)
	}
	a.login(t, p.Slug, email, password, http.StatusUnauthorized)
	now := a.login(t, p.Slug, email, next, http.StatusOK)
	me.token = now.Access
	r := me.do(http.MethodGet, "/api/v1/audit/log?limit=20", nil)
	if r.status != http.StatusOK || !strings.Contains(string(r.body), "password_changed") || strings.Contains(string(r.body), next) {
		t.Errorf("audit log: %d %s", r.status, r.body)
	}
}
