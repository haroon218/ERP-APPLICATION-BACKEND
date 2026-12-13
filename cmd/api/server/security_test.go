package server_test

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/shopspring/decimal"

	"github.com/erp/erp/internal/modules/core"
	"github.com/erp/erp/internal/platform/auth"
	"github.com/erp/erp/internal/platform/tenancy"
	"github.com/erp/erp/internal/shared/apperr"
)

// clock is a controllable time source for the auth service, so TOTP steps can be stepped through.
type clock struct {
	mu sync.Mutex
	t  time.Time
}

func (c *clock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.t
}

func (c *clock) advance(d time.Duration) {
	c.mu.Lock()
	c.t = c.t.Add(d)
	c.mu.Unlock()
}

func (a *api) withClock() *clock {
	c := &clock{t: time.Now()}
	a.authSvc.Now = c.now
	return c
}

func totp(t *testing.T, secret string, at time.Time) string {
	t.Helper()
	code, err := auth.TOTPCode(secret, at)
	if err != nil {
		t.Fatal(err)
	}
	return code
}

// loginResult signs in and returns the raw result (tokens or an MFA challenge).
func (a *api) loginResult(slug, email, pw string) (auth.LoginResult, resp) {
	a.t.Helper()
	r := a.do(http.MethodPost, "/api/v1/auth/login", map[string]string{"tenant": slug, "email": email, "password": pw}, nil)
	var out auth.LoginResult
	if r.status == http.StatusOK {
		r.json(a.t, &out)
	}
	return out, r
}

func (a *api) verifyMFA(mfaToken, code string) (auth.Tokens, resp) {
	a.t.Helper()
	r := a.do(http.MethodPost, "/api/v1/auth/mfa/verify", map[string]string{"mfa_token": mfaToken, "code": code}, nil)
	var out auth.Tokens
	if r.status == http.StatusOK {
		r.json(a.t, &out)
	}
	return out, r
}

// jwtClaims decodes the payload of a JWT without checking it (the server already did).
func jwtClaims(t *testing.T, tok string) map[string]any {
	t.Helper()
	parts := strings.Split(tok, ".")
	if len(parts) != 3 {
		t.Fatalf("not a JWT: %q", tok)
	}
	b, err := base64.RawURLEncoding.DecodeString(parts[1])
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(b, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func wantCode(t *testing.T, r resp, status int, code string) {
	t.Helper()
	want(t, r, status)
	if p := r.problem(t); p.Code != code {
		t.Fatalf("problem code %q, want %q: %s", p.Code, code, r.body)
	}
}

func TestMFAEnrolmentLoginRecoveryAndDisable(t *testing.T) {
	a := newAPI(t)
	clk := a.withClock()
	tn := a.provision("Mfa")
	s := a.ownerSession(tn)
	other := a.ownerSession(tn) // a second device, signed in with the password only
	otherTok, _ := a.login(tn.Slug, tn.email, password)

	var st auth.SecurityStatus
	r := s.do(http.MethodGet, "/api/v1/auth/security", nil)
	want(t, r, http.StatusOK)
	r.json(t, &st)
	if st.MFA.Enabled || st.MFA.Pending || st.MFA.Required || st.PIN.Set {
		t.Fatalf("fresh user: %s", r.body)
	}

	// Enrol: QR URI, secret, ten recovery codes; nothing changes at sign-in until confirmed.
	r = s.do(http.MethodPost, "/api/v1/auth/mfa/enroll", nil)
	want(t, r, http.StatusOK)
	var enr auth.Enrollment
	r.json(t, &enr)
	if !strings.HasPrefix(enr.OTPAuthURI, "otpauth://totp/") || !strings.Contains(enr.OTPAuthURI, "secret="+enr.Secret) ||
		!strings.Contains(enr.OTPAuthURI, "period=30") || enr.Digits != 6 || enr.Period != 30 {
		t.Fatalf("enrolment: %s", r.body)
	}
	if len(enr.RecoveryCodes) != 10 {
		t.Fatalf("%d recovery codes, want 10", len(enr.RecoveryCodes))
	}
	uniq := map[string]bool{}
	for _, c := range enr.RecoveryCodes {
		uniq[c] = true
	}
	if len(uniq) != 10 {
		t.Fatal("recovery codes repeat")
	}
	// At rest: the secret is sealed with a key id, the recovery codes are hashed.
	var sealed string
	var hashes []string
	if err := a.db.Owner.QueryRow(context.Background(), `
		SELECT u.totp_secret, m.recovery_codes_hash FROM core.users u JOIN core.user_mfa m ON m.user_id = u.id WHERE u.id = $1`,
		tn.OwnerUserID).Scan(&sealed, &hashes); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "v1:dev:") || strings.Contains(sealed, enr.Secret) {
		t.Fatalf("TOTP secret is not sealed: %q", sealed)
	}
	for _, h := range hashes {
		for _, c := range enr.RecoveryCodes {
			if strings.Contains(h, c) || strings.Contains(h, strings.ReplaceAll(c, "-", "")) {
				t.Fatal("a recovery code is stored in clear")
			}
		}
	}
	if res, _ := a.loginResult(tn.Slug, tn.email, password); res.MFARequired {
		t.Fatal("an unconfirmed enrolment already requires a code")
	}

	// Confirm: a wrong code is refused (422, not 401), the right one turns it on.
	wantCode(t, s.do(http.MethodPost, "/api/v1/auth/mfa/confirm", map[string]string{"code": "000000"}), http.StatusUnprocessableEntity, "mfa_code_invalid")
	r = s.do(http.MethodPost, "/api/v1/auth/mfa/confirm", map[string]string{"code": totp(t, enr.Secret, clk.now())})
	want(t, r, http.StatusOK)
	r.json(t, &st)
	if !st.MFA.Enabled || st.MFA.RecoveryCodesRemaining != 10 {
		t.Fatalf("after confirm: %s", r.body)
	}
	wantCode(t, s.do(http.MethodPost, "/api/v1/auth/mfa/enroll", nil), http.StatusConflict, "mfa_already_enabled")
	// Sessions opened with the password alone are ended; the confirming session goes on.
	if r := a.do(http.MethodPost, "/api/v1/auth/refresh", map[string]string{"refresh_token": otherTok.RefreshToken}, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("another password-only session survived enabling 2FA: %d", r.status)
	}
	_ = other

	// Sign-in now stops at mfa_required with a 5-minute MFA token that is not an access token.
	clk.advance(30 * time.Second)
	res, r := a.loginResult(tn.Slug, tn.email, password)
	want(t, r, http.StatusOK)
	if !res.MFARequired || res.MFAToken == "" || res.AccessToken != "" || res.RefreshToken != "" || res.MFAExpiresIn != 300 ||
		res.EnrollmentRequired || strings.Join(res.Methods, ",") != "totp,recovery_code" {
		t.Fatalf("login with 2FA: %s", r.body)
	}
	want(t, session{a: a, token: res.MFAToken}.do(http.MethodGet, "/api/v1/auth/me", nil), http.StatusUnauthorized)
	_, r = a.verifyMFA(res.MFAToken, "123456")
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	_, r = a.verifyMFA("not-a-token", "123456")
	wantCode(t, r, http.StatusUnauthorized, "mfa_token_invalid")
	code := totp(t, enr.Secret, clk.now())
	tok, r := a.verifyMFA(res.MFAToken, code)
	want(t, r, http.StatusOK)
	if amr := jwtClaims(t, tok.AccessToken)["amr"]; amr == nil || !strings.Contains(strings.Join(toStrings(amr), ","), "otp") {
		t.Fatalf("access token after 2FA lacks amr otp: %v", amr)
	}
	want(t, session{a: a, token: tok.AccessToken}.do(http.MethodGet, "/api/v1/auth/me", nil), http.StatusOK)
	// A refreshed token keeps the second factor in amr.
	r = a.do(http.MethodPost, "/api/v1/auth/refresh", map[string]string{"refresh_token": tok.RefreshToken}, nil)
	want(t, r, http.StatusOK)
	var refreshed auth.Tokens
	r.json(t, &refreshed)
	if strings.Join(toStrings(jwtClaims(t, refreshed.AccessToken)["amr"]), ",") != "pwd,otp" {
		t.Fatalf("refreshed token amr: %v", jwtClaims(t, refreshed.AccessToken)["amr"])
	}

	// The same code cannot be used twice, even within its 30 seconds.
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	_, r = a.verifyMFA(res.MFAToken, code)
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")

	// Window: one step back and one step ahead are accepted, two steps are not.
	clk.advance(5 * time.Minute)
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	_, r = a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now().Add(-60*time.Second)))
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	_, r = a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now().Add(-30*time.Second)))
	want(t, r, http.StatusOK)
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	_, r = a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now().Add(60*time.Second)))
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	_, r = a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now().Add(30*time.Second)))
	want(t, r, http.StatusOK)

	// A recovery code works once, typed in any case and with or without the dash.
	rc := enr.RecoveryCodes[3]
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	tok, r = a.verifyMFA(res.MFAToken, strings.ToUpper(strings.ReplaceAll(rc, "-", "")))
	want(t, r, http.StatusOK)
	s2 := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	_, r = a.verifyMFA(res.MFAToken, rc)
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	r = s2.do(http.MethodGet, "/api/v1/auth/security", nil)
	r.json(t, &st)
	if st.MFA.RecoveryCodesRemaining != 9 {
		t.Fatalf("recovery codes remaining %d, want 9", st.MFA.RecoveryCodesRemaining)
	}

	// New recovery codes need an authenticator code, and replace the old ones. (The last code used
	// was one step ahead, so move two steps on.)
	clk.advance(60 * time.Second)
	wantCode(t, s2.do(http.MethodPost, "/api/v1/auth/mfa/recovery-codes", map[string]string{"code": enr.RecoveryCodes[4]}),
		http.StatusUnprocessableEntity, "mfa_code_invalid")
	r = s2.do(http.MethodPost, "/api/v1/auth/mfa/recovery-codes", map[string]string{"code": totp(t, enr.Secret, clk.now())})
	want(t, r, http.StatusOK)
	var fresh auth.RecoveryCodes
	r.json(t, &fresh)
	if len(fresh.RecoveryCodes) != 10 {
		t.Fatalf("regenerated %d codes", len(fresh.RecoveryCodes))
	}
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	_, r = a.verifyMFA(res.MFAToken, enr.RecoveryCodes[5])
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	_, r = a.verifyMFA(res.MFAToken, fresh.RecoveryCodes[0])
	want(t, r, http.StatusOK)

	// Sign-in history records each step.
	reasons := map[string]int{}
	rows, err := a.db.Owner.Query(context.Background(), `SELECT coalesce(reason, 'ok') FROM audit.login_history WHERE user_id = $1`, tn.OwnerUserID)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var reason string
		if err := rows.Scan(&reason); err != nil {
			rows.Close()
			t.Fatal(err)
		}
		reasons[reason]++
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"mfa_pending", "wrong_mfa_code", "recovery_code", "ok"} {
		if reasons[k] == 0 {
			t.Errorf("no login_history row with reason %q: %v", k, reasons)
		}
	}

	// Turning it off needs a code; then sign-in gives tokens straight away.
	clk.advance(30 * time.Second)
	wantCode(t, s2.do(http.MethodPost, "/api/v1/auth/mfa/disable", map[string]string{"code": "999999"}), http.StatusUnprocessableEntity, "mfa_code_invalid")
	want(t, s2.do(http.MethodPost, "/api/v1/auth/mfa/disable", map[string]string{"code": totp(t, enr.Secret, clk.now())}), http.StatusNoContent)
	res, r = a.loginResult(tn.Slug, tn.email, password)
	want(t, r, http.StatusOK)
	if res.MFARequired || res.AccessToken == "" {
		t.Fatalf("after disabling: %s", r.body)
	}
}

func toStrings(v any) []string {
	arr, _ := v.([]any)
	out := make([]string, 0, len(arr))
	for _, x := range arr {
		s, _ := x.(string)
		out = append(out, s)
	}
	return out
}

func TestMFAEnforcementLockoutAndAdminReset(t *testing.T) {
	a := newAPI(t)
	clk := a.withClock()
	tn := a.provision("Enforce")
	owner := a.ownerSession(tn)
	acct, acctEmail := a.createUser(owner, tn, "accountant")
	_, mgrEmail := a.createUser(owner, tn, "manager")
	_, cashierEmail := a.createUser(owner, tn, "cashier")

	// Policy: accountants must use 2FA. Only core.settings.manage may change it.
	acctRole := roleID(t, owner, "accountant")
	ctok, _ := a.login(tn.Slug, cashierEmail, password)
	cashier := session{a: a, token: ctok.AccessToken, company: tn.CompanyID.String()}
	want(t, cashier.do(http.MethodPut, "/api/v1/security/mfa-policy", map[string]any{"tenant_wide": true}), http.StatusForbidden)
	wantCode(t, owner.do(http.MethodPut, "/api/v1/security/mfa-policy", map[string]any{"role_ids": []uuid.UUID{uuid.New()}}),
		http.StatusUnprocessableEntity, "invalid_input")
	r := owner.do(http.MethodPut, "/api/v1/security/mfa-policy", map[string]any{"tenant_wide": false, "role_ids": []uuid.UUID{acctRole}})
	want(t, r, http.StatusOK)
	var pol core.MFAPolicy
	r = owner.do(http.MethodGet, "/api/v1/security/mfa-policy", nil)
	want(t, r, http.StatusOK)
	r.json(t, &pol)
	if pol.TenantWide || len(pol.RoleIDs) != 1 || pol.RoleIDs[0] != acctRole {
		t.Fatalf("policy: %s", r.body)
	}
	var roles page[core.Role]
	owner.do(http.MethodGet, "/api/v1/roles", nil).json(t, &roles)
	for _, role := range roles.Items {
		if role.RequireMFA != (role.ID == acctRole) {
			t.Fatalf("role %s require_mfa = %v", role.Code, role.RequireMFA)
		}
	}

	// The accountant has no authenticator: sign-in asks for enrolment first.
	res, r := a.loginResult(tn.Slug, acctEmail, password)
	want(t, r, http.StatusOK)
	if !res.MFARequired || !res.EnrollmentRequired || strings.Join(res.Methods, ",") != "totp" {
		t.Fatalf("enforced login: %s", r.body)
	}
	_, r = a.verifyMFA(res.MFAToken, "123456")
	wantCode(t, r, http.StatusUnauthorized, "mfa_token_invalid") // nothing to verify against yet
	r = a.do(http.MethodPost, "/api/v1/auth/mfa/setup", map[string]string{"mfa_token": res.MFAToken}, nil)
	want(t, r, http.StatusOK)
	var enr auth.Enrollment
	r.json(t, &enr)
	_, r = a.verifyMFA(res.MFAToken, enr.RecoveryCodes[0]) // recovery codes do not complete an enrolment
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	tok, r := a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now()))
	want(t, r, http.StatusOK)
	acctS := session{a: a, token: tok.AccessToken, company: tn.CompanyID.String()}
	var st auth.SecurityStatus
	acctS.do(http.MethodGet, "/api/v1/auth/security", nil).json(t, &st)
	if !st.MFA.Enabled || !st.MFA.Required {
		t.Fatalf("after enforced enrolment: %+v", st)
	}
	clk.advance(30 * time.Second)
	wantCode(t, acctS.do(http.MethodPost, "/api/v1/auth/mfa/disable", map[string]string{"code": totp(t, enr.Secret, clk.now())}),
		http.StatusConflict, "mfa_enforced")
	// A setup call with a token that did not ask for enrolment is refused.
	res, _ = a.loginResult(tn.Slug, acctEmail, password)
	wantCode(t, a.do(http.MethodPost, "/api/v1/auth/mfa/setup", map[string]string{"mfa_token": res.MFAToken}, nil),
		http.StatusUnauthorized, "mfa_token_invalid")

	// Ten wrong codes lock the account: then even the right code fails, and so does the password step.
	for i := 0; i < 10; i++ {
		_, r := a.verifyMFA(res.MFAToken, "000000")
		wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	}
	clk.advance(30 * time.Second)
	_, r = a.verifyMFA(res.MFAToken, totp(t, enr.Secret, clk.now()))
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	if _, r := a.loginResult(tn.Slug, acctEmail, password); r.status != http.StatusUnauthorized {
		t.Fatalf("locked account passed the password step: %d", r.status)
	}

	// Lost device: an administrator resets 2FA (and the lock goes with a password reset);
	// the next sign-in asks for enrolment again because the role still enforces it.
	_, mgrRes := a.login(tn.Slug, mgrEmail, password)
	var mtok auth.Tokens
	mgrRes.json(t, &mtok)
	manager := session{a: a, token: mtok.AccessToken, company: tn.CompanyID.String()}
	wantCode(t, manager.do(http.MethodDelete, "/api/v1/users/"+tn.OwnerUserID.String()+"/mfa", nil), http.StatusForbidden, "forbidden")
	// Credentials are the super admin's (ADR-0032): the account owner is refused, the super admin resets.
	wantCode(t, owner.do(http.MethodDelete, "/api/v1/users/"+acct.ID.String()+"/mfa", nil), http.StatusForbidden, "forbidden")
	admin := a.adminSession(tn)
	want(t, admin.do(http.MethodDelete, "/api/v1/users/"+acct.ID.String()+"/mfa", nil), http.StatusNoContent)
	want(t, admin.do(http.MethodPost, "/api/v1/users/"+acct.ID.String()+"/reset-password", map[string]string{"password": "another-password-9"}), http.StatusNoContent)
	res, r = a.loginResult(tn.Slug, acctEmail, "another-password-9")
	want(t, r, http.StatusOK)
	if !res.EnrollmentRequired {
		t.Fatalf("after reset: %s", r.body)
	}

	// Credential resets cannot reach a user with more permissions than the caller, nor the caller itself.
	mgrRole := roleID(t, owner, "manager")
	want(t, admin.do(http.MethodPost, "/api/v1/roles", map[string]any{"code": "helpdesk", "name": "Helpdesk",
		"permissions": []string{core.PermUserView, core.PermUserResetPassword}}), http.StatusCreated)
	hd, hdEmail := a.createUser(owner, tn, "helpdesk")
	htok, _ := a.login(tn.Slug, hdEmail, password)
	helpdesk := session{a: a, token: htok.AccessToken, company: tn.CompanyID.String()}
	wantCode(t, helpdesk.do(http.MethodDelete, "/api/v1/users/"+hd.ID.String()+"/mfa", nil), http.StatusConflict, "self_reset")
	wantCode(t, helpdesk.do(http.MethodPost, "/api/v1/users/"+tn.OwnerUserID.String()+"/reset-password", map[string]string{"password": "taken-over-123"}),
		http.StatusForbidden, "privilege_escalation")
	wantCode(t, helpdesk.do(http.MethodDelete, "/api/v1/users/"+acct.ID.String()+"/mfa", nil), http.StatusForbidden, "privilege_escalation")
	_ = mgrRole

	// Tenant-wide: every user, the owner included, must enrol at the next sign-in.
	want(t, owner.do(http.MethodPut, "/api/v1/security/mfa-policy", map[string]any{"tenant_wide": true, "role_ids": []uuid.UUID{}}), http.StatusOK)
	res, _ = a.loginResult(tn.Slug, tn.email, password)
	if !res.MFARequired || !res.EnrollmentRequired {
		t.Fatalf("tenant-wide policy did not apply to the owner: %+v", res)
	}
	res, _ = a.loginResult(tn.Slug, cashierEmail, password)
	if !res.MFARequired {
		t.Fatal("tenant-wide policy did not apply to the cashier")
	}
	// The audit log has the policy change.
	var n int
	if err := a.db.Owner.QueryRow(context.Background(),
		`SELECT count(*) FROM audit.audit_log WHERE tenant_id = $1 AND entity = 'core.mfa_policy'`, tn.TenantID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("%d policy audit rows, want 2", n)
	}
}

// consume runs auth.ConsumeOverride as the given user in its own transaction; fail rolls it back.
func (a *api) consume(tenantID, userID, companyID uuid.UUID, token, action string, doc uuid.UUID, amount string, fail bool) (auth.Override, error) {
	a.t.Helper()
	var out auth.Override
	ctx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tenantID, UserID: userID, CompanyID: companyID,
		Permissions: map[string]bool{"pos.sale.create": true}})
	errRollback := errors.New("rolled back")
	err := tenancy.WithTx(ctx, a.db.App, func(ctx context.Context, tx pgx.Tx) error {
		var err error
		out, err = auth.ConsumeOverride(ctx, tx, token, action, doc, decimal.RequireFromString(amount))
		if err == nil && fail {
			return errRollback
		}
		return err
	})
	if errors.Is(err, errRollback) {
		return out, nil
	}
	return out, err
}

func TestSupervisorPINAndOverrides(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Pin")
	owner := a.ownerSession(tn)
	sup, supEmail := a.createUser(owner, tn, "manager")
	cash, cashEmail := a.createUser(owner, tn, "cashier")
	stok, _ := a.login(tn.Slug, supEmail, password)
	supS := session{a: a, token: stok.AccessToken, company: tn.CompanyID.String()}
	ctok, _ := a.login(tn.Slug, cashEmail, password)
	cashS := session{a: a, token: ctok.AccessToken, company: tn.CompanyID.String()}

	// Setting a PIN needs the password; weak PINs are refused; a set PIN is changed with the old one.
	wantCode(t, supS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": "wrong-password-1", "pin": "4826"}),
		http.StatusUnprocessableEntity, "invalid_password")
	for _, weak := range []string{"123", "1234567", "12a4", "1111", "1234", "9876", "7890"} {
		wantCode(t, supS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": weak}),
			http.StatusUnprocessableEntity, "weak_pin")
	}
	want(t, supS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "4826"}), http.StatusNoContent)
	wantCode(t, supS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "5937"}),
		http.StatusConflict, "pin_already_set")
	wantCode(t, supS.do(http.MethodPut, "/api/v1/auth/pin", map[string]string{"current_pin": "0000", "pin": "5937"}),
		http.StatusUnprocessableEntity, "invalid_pin")
	want(t, supS.do(http.MethodPut, "/api/v1/auth/pin", map[string]string{"current_pin": "4826", "pin": "593716"}), http.StatusNoContent)
	var pinHash string
	if err := a.db.Owner.QueryRow(context.Background(), `SELECT pin_hash FROM core.users WHERE id = $1`, sup.ID).Scan(&pinHash); err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(pinHash, "$argon2id$") {
		t.Fatalf("PIN not stored as argon2id: %q", pinHash)
	}

	doc := uuid.New()
	req := func(extra map[string]any) map[string]any {
		m := map[string]any{"supervisor_email": supEmail, "pin": "593716", "action": "pos.sale.void", "document_id": doc,
			"amount": "150.50", "branch_id": tn.BranchID, "reason": "customer changed mind"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	noCompany := cashS
	noCompany.company = ""
	wantCode(t, noCompany.do(http.MethodPost, "/api/v1/auth/overrides", req(nil)), http.StatusUnprocessableEntity, "company_required")
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"action": "no.such.permission"})), http.StatusUnprocessableEntity, "invalid_input")
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"action": "*"})), http.StatusUnprocessableEntity, "invalid_input")
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"amount": "-1"})), http.StatusUnprocessableEntity, "invalid_input")
	// The supervisor must hold the action's permission: a manager cannot approve closing the year.
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"action": "acct.year.close"})),
		http.StatusForbidden, "supervisor_not_authorized")

	// Issue and consume.
	r := cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(nil))
	want(t, r, http.StatusCreated)
	var g auth.OverrideGrant
	r.json(t, &g)
	if g.Token == "" || g.SupervisorID != sup.ID || g.Action != "pos.sale.void" || !g.Amount.Equal(decimal.RequireFromString("150.5")) ||
		g.ExpiresAt.Sub(time.Now()) > 61*time.Second || g.ExpiresAt.Sub(time.Now()) < 30*time.Second {
		t.Fatalf("grant: %s", r.body)
	}
	codeOf := func(err error) string { return apperr.Code(err) }
	// Binding: user, action, document and amount must all match; a mismatch does not use it up.
	if _, err := a.consume(tn.TenantID, sup.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.50", false); codeOf(err) != "override_mismatch" {
		t.Fatalf("another user: %v", err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.refund", doc, "150.50", false); codeOf(err) != "override_mismatch" {
		t.Fatalf("other action: %v", err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", uuid.New(), "150.50", false); codeOf(err) != "override_mismatch" {
		t.Fatalf("other document: %v", err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.51", false); codeOf(err) != "override_mismatch" {
		t.Fatalf("other amount: %v", err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, "made-up-token", "pos.sale.void", doc, "150.50", false); codeOf(err) != "override_invalid" {
		t.Fatalf("unknown token: %v", err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, "", "pos.sale.void", doc, "150.50", false); codeOf(err) != "override_required" {
		t.Fatalf("no token: %v", err)
	}
	// A rolled-back business transaction leaves the token usable.
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.5", true); err != nil {
		t.Fatalf("consume in a rolled-back transaction: %v", err)
	}
	ov, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.5", false)
	if err != nil || ov.SupervisorID != sup.ID || ov.RequestedBy != cash.ID || ov.DocumentID != doc || ov.BranchID != tn.BranchID {
		t.Fatalf("consume: %+v %v", ov, err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.5", false); codeOf(err) != "override_used" {
		t.Fatalf("second use: %v", err)
	}
	// Audit: one 'override' row on the document, with both users.
	var userID uuid.UUID
	var after map[string]any
	if err := a.db.Owner.QueryRow(context.Background(), `
		SELECT user_id, after FROM audit.audit_log WHERE tenant_id = $1 AND entity = 'core.override' AND action = 'override' AND entity_id = $2`,
		tn.TenantID, doc).Scan(&userID, &after); err != nil {
		t.Fatal(err)
	}
	if userID != cash.ID || after["supervisor_id"] != sup.ID.String() || after["cashier_id"] != cash.ID.String() || after["action"] != "pos.sale.void" {
		t.Fatalf("override audit row: user %v after %v", userID, after)
	}
	// Tokens of another tenant are invisible.
	other := a.provision("PinOther")
	r = cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(nil))
	want(t, r, http.StatusCreated)
	r.json(t, &g)
	if _, err := a.consume(other.TenantID, other.OwnerUserID, other.CompanyID, g.Token, "pos.sale.void", doc, "150.50", false); codeOf(err) != "override_invalid" {
		t.Fatalf("cross-tenant consume: %v", err)
	}
	// Expiry (60 s).
	if _, err := a.db.Owner.Exec(context.Background(), `UPDATE core.override_tokens SET expires_at = created_at + interval '1 millisecond' WHERE token_hash = encode(sha256(convert_to($1::text, 'UTF8')), 'hex')`, g.Token); err != nil {
		t.Fatal(err)
	}
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.sale.void", doc, "150.50", false); codeOf(err) != "override_expired" {
		t.Fatalf("expired token: %v", err)
	}

	// An action without document or amount (open the drawer).
	r = cashS.do(http.MethodPost, "/api/v1/auth/overrides", map[string]any{"supervisor_id": sup.ID, "pin": "593716", "action": "pos.drawer.open", "branch_id": tn.BranchID})
	want(t, r, http.StatusCreated)
	r.json(t, &g)
	if _, err := a.consume(tn.TenantID, cash.ID, tn.CompanyID, g.Token, "pos.drawer.open", uuid.Nil, "0", false); err != nil {
		t.Fatalf("drawer override: %v", err)
	}

	// CheckOrOverride: the caller's own permission is enough without a token.
	ownerCtx := tenancy.WithIdentity(context.Background(), tenancy.Identity{TenantID: tn.TenantID, UserID: tn.OwnerUserID, CompanyID: tn.CompanyID,
		Permissions: map[string]bool{"*": true}})
	if err := tenancy.WithTx(ownerCtx, a.db.App, func(ctx context.Context, tx pgx.Tx) error {
		o, err := auth.CheckOrOverride(ctx, tx, "pos.sale.void", "", doc, decimal.Zero)
		if o != nil {
			return errors.New("an override was used although the caller holds the permission")
		}
		return err
	}); err != nil {
		t.Fatal(err)
	}

	// A user without pos.override.grant cannot approve, even with a correct PIN.
	want(t, cashS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "2468"}), http.StatusNoContent)
	wantCode(t, supS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"supervisor_email": cashEmail, "pin": "2468"})),
		http.StatusForbidden, "supervisor_not_authorized")

	// Branch: a supervisor whose role covers one branch cannot approve in another.
	r = owner.do(http.MethodPost, "/api/v1/branches", map[string]any{"code": "B2", "name": "Second Branch"})
	want(t, r, http.StatusCreated)
	var b2 core.Branch
	r.json(t, &b2)
	r = a.adminSession(tn).do(http.MethodPost, "/api/v1/users", map[string]any{"email": "branchsup@" + tn.Slug + ".test", "full_name": "Branch Sup", "password": password,
		"roles": []map[string]any{{"role_id": roleID(t, owner, "manager"), "company_id": tn.CompanyID, "branch_id": tn.BranchID}}})
	want(t, r, http.StatusCreated)
	btok, _ := a.login(tn.Slug, "branchsup@"+tn.Slug+".test", password)
	bs := session{a: a, token: btok.AccessToken, company: tn.CompanyID.String()}
	want(t, bs.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "8642"}), http.StatusNoContent)
	branchReq := req(map[string]any{"supervisor_email": "branchsup@" + tn.Slug + ".test", "pin": "8642"})
	want(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", branchReq), http.StatusCreated)
	branchReq["branch_id"] = b2.ID
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", branchReq), http.StatusForbidden, "supervisor_not_authorized")
	branchReq["branch_id"] = other.BranchID // a branch of another tenant
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", branchReq), http.StatusUnprocessableEntity, "invalid_input")

	// Lockout: five wrong PINs lock the PIN for 15 minutes; then the right PIN is refused too.
	for i := 1; i <= 5; i++ {
		r := cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"pin": "135790"}))
		code := "invalid_pin"
		if i == 5 {
			code = "pin_locked"
		}
		wantCode(t, r, http.StatusForbidden, code)
	}
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(nil)), http.StatusForbidden, "pin_locked")
	var st auth.SecurityStatus
	supS.do(http.MethodGet, "/api/v1/auth/security", nil).json(t, &st)
	if !st.PIN.Set || st.PIN.LockedUntil == nil || st.PIN.LockedUntil.Sub(time.Now()) < 14*time.Minute {
		t.Fatalf("PIN status while locked: %+v", st.PIN)
	}
	// Unknown supervisor looks the same as a wrong PIN.
	wantCode(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"supervisor_email": "nobody@nowhere.test"})),
		http.StatusForbidden, "invalid_pin")
	// The super admin resets the PIN (credentials are its, ADR-0032); the supervisor sets a new one and can approve again.
	wantCode(t, cashS.do(http.MethodDelete, "/api/v1/users/"+sup.ID.String()+"/pin", nil), http.StatusForbidden, "forbidden")
	want(t, a.adminSession(tn).do(http.MethodDelete, "/api/v1/users/"+sup.ID.String()+"/pin", nil), http.StatusNoContent)
	want(t, supS.do(http.MethodPost, "/api/v1/auth/pin", map[string]string{"password": password, "pin": "7351"}), http.StatusNoContent)
	want(t, cashS.do(http.MethodPost, "/api/v1/auth/overrides", req(map[string]any{"pin": "7351"})), http.StatusCreated)
}

func TestPlatformAdminsNeedTwoFactor(t *testing.T) {
	a := newAPI(t)
	clk := a.withClock()
	email := "ops-" + uuid.NewString()[:8] + "@platform.test"
	body := map[string]string{"email": email, "full_name": "Ops", "password": password}
	wantCode(t, a.do(http.MethodPost, "/api/v1/platform/admins", body, nil), http.StatusForbidden, "forbidden")
	r := a.do(http.MethodPost, "/api/v1/platform/admins", body, map[string]string{"X-Platform-Token": platformToken})
	want(t, r, http.StatusCreated)
	var admin auth.PlatformAdmin
	r.json(t, &admin)
	wantCode(t, a.do(http.MethodPost, "/api/v1/platform/admins", body, map[string]string{"X-Platform-Token": platformToken}), http.StatusConflict, "duplicate")

	login := func(pw string) (auth.LoginResult, resp) {
		r := a.do(http.MethodPost, "/api/v1/platform/auth/login", map[string]string{"email": email, "password": pw}, nil)
		var out auth.LoginResult
		if r.status == http.StatusOK {
			r.json(t, &out)
		}
		return out, r
	}
	verify := func(tok, code string) (auth.PlatformTokens, resp) {
		r := a.do(http.MethodPost, "/api/v1/platform/auth/mfa/verify", map[string]string{"mfa_token": tok, "code": code}, nil)
		var out auth.PlatformTokens
		if r.status == http.StatusOK {
			r.json(t, &out)
		}
		return out, r
	}
	_, r = login("wrong-password-1")
	want(t, r, http.StatusUnauthorized)

	// First sign-in: always enrolment, never a session from the password alone.
	res, r := login(password)
	want(t, r, http.StatusOK)
	if !res.MFARequired || !res.EnrollmentRequired || res.AccessToken != "" {
		t.Fatalf("first operator sign-in: %s", r.body)
	}
	// The operator's MFA token is not accepted by the tenant endpoints, and vice versa.
	_, r = a.verifyMFA(res.MFAToken, "123456")
	wantCode(t, r, http.StatusUnauthorized, "mfa_token_invalid")
	r = a.do(http.MethodPost, "/api/v1/platform/auth/mfa/setup", map[string]string{"mfa_token": res.MFAToken}, nil)
	want(t, r, http.StatusOK)
	var enr auth.Enrollment
	r.json(t, &enr)
	if len(enr.RecoveryCodes) != 10 || !strings.HasPrefix(enr.OTPAuthURI, "otpauth://totp/") {
		t.Fatalf("operator enrolment: %s", r.body)
	}
	_, r = verify(res.MFAToken, "000000")
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")
	ptok, r := verify(res.MFAToken, totp(t, enr.Secret, clk.now()))
	want(t, r, http.StatusOK)
	if ptok.AccessToken == "" || ptok.ExpiresIn != 900 {
		t.Fatalf("platform tokens: %s", r.body)
	}
	bearer := map[string]string{"Authorization": "Bearer " + ptok.AccessToken}
	r = a.do(http.MethodGet, "/api/v1/platform/auth/me", nil, bearer)
	want(t, r, http.StatusOK)
	var me auth.PlatformAdmin
	r.json(t, &me)
	if me.ID != admin.ID || !me.MFAEnabled {
		t.Fatalf("operator me: %s", r.body)
	}
	// A platform token is not a tenant access token.
	want(t, a.do(http.MethodGet, "/api/v1/auth/me", nil, bearer), http.StatusUnauthorized)

	// The operator provisions a tenant with the bearer token; the audit row names the operator.
	slug := "op-made-" + uuid.NewString()[:8]
	r = a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{"tenant_name": "Op Made", "slug": slug, "owner_name": "O",
		"owner_email": "o@" + slug + ".test", "owner_password": password}, bearer)
	want(t, r, http.StatusCreated)
	var prov core.ProvisionResult
	r.json(t, &prov)
	var after map[string]any
	if err := a.db.Owner.QueryRow(context.Background(), `SELECT after FROM audit.audit_log WHERE tenant_id = $1 AND entity = 'platform.tenant'`,
		prov.TenantID).Scan(&after); err != nil {
		t.Fatal(err)
	}
	if after["created_by_operator"] != admin.ID.String() {
		t.Fatalf("tenant audit row does not name the operator: %v", after)
	}
	// A tenant user's access token is not a platform token.
	ttok, _ := a.login(slug, "o@"+slug+".test", password)
	want(t, a.do(http.MethodPost, "/api/v1/platform/tenants", map[string]any{}, map[string]string{"Authorization": "Bearer " + ttok.AccessToken}),
		http.StatusUnauthorized)

	// Later sign-ins ask for a code; setup is refused; a recovery code works once.
	res, _ = login(password)
	if !res.MFARequired || res.EnrollmentRequired {
		t.Fatalf("second operator sign-in: %+v", res)
	}
	wantCode(t, a.do(http.MethodPost, "/api/v1/platform/auth/mfa/setup", map[string]string{"mfa_token": res.MFAToken}, nil),
		http.StatusUnauthorized, "mfa_token_invalid")
	_, r = verify(res.MFAToken, enr.RecoveryCodes[1])
	want(t, r, http.StatusOK)
	res, _ = login(password)
	_, r = verify(res.MFAToken, enr.RecoveryCodes[1])
	wantCode(t, r, http.StatusUnauthorized, "mfa_code_invalid")

	var okRows, failRows int
	if err := a.db.Owner.QueryRow(context.Background(), `
		SELECT count(*) FILTER (WHERE success), count(*) FILTER (WHERE NOT success) FROM platform.admin_login_history WHERE admin_id = $1`,
		admin.ID).Scan(&okRows, &failRows); err != nil {
		t.Fatal(err)
	}
	if okRows != 2 || failRows < 4 {
		t.Fatalf("operator login history: %d ok, %d failed", okRows, failRows)
	}
	if _, err := a.db.App.Exec(context.Background(), `DELETE FROM platform.admin_login_history`); err == nil {
		t.Fatal("operator login history is not append-only")
	}
}

func TestJobRunsList(t *testing.T) {
	a := newAPI(t)
	tn := a.provision("Jobs")
	other := a.provision("JobsOther")
	owner := a.ownerSession(tn)
	sister := a.addCompany(tn, core.CompanyInput{Code: "SIS", Name: "Sister Co"})

	ctx := context.Background()
	base := time.Now().UTC().Truncate(time.Second).Add(-time.Hour)
	insert := func(tenantID uuid.UUID, company *uuid.UUID, job, status string, minute int) uuid.UUID {
		t.Helper()
		id := uuid.New()
		at := base.Add(time.Duration(minute) * time.Minute)
		var finished *time.Time
		if status != "running" {
			f := at.Add(1500 * time.Millisecond)
			finished = &f
		}
		if _, err := a.db.Owner.Exec(ctx, `
			INSERT INTO core.job_runs (id, tenant_id, company_id, job, slot_at, started_at, finished_at, status, error, rows, worker)
			VALUES ($1, $2, $3, $4, $5, $5, $6, $7, CASE WHEN $7 = 'failed' THEN 'boom' END, 3, 'w1')`,
			id, tenantID, company, job, at, finished, status); err != nil {
			t.Fatal(err)
		}
		return id
	}
	c := tn.CompanyID
	mine := []uuid.UUID{
		insert(tn.TenantID, &c, "reports.daily", "succeeded", 1),
		insert(tn.TenantID, &c, "reports.daily", "failed", 2),
		insert(tn.TenantID, &c, "sales.reminders", "succeeded", 3),
		insert(tn.TenantID, nil, "tenant.cleanup", "succeeded", 4),
		insert(tn.TenantID, &c, "sales.reminders", "running", 5),
	}
	insert(tn.TenantID, &sister.ID, "reports.daily", "succeeded", 6) // another company of the tenant
	oc := other.CompanyID
	insert(other.TenantID, &oc, "reports.daily", "succeeded", 7) // another tenant

	var all page[core.JobRun]
	r := owner.do(http.MethodGet, "/api/v1/core/job-runs", nil)
	want(t, r, http.StatusOK)
	r.json(t, &all)
	if len(all.Items) != len(mine) || all.NextCursor != "" {
		t.Fatalf("%d runs, want %d: %s", len(all.Items), len(mine), r.body)
	}
	for i, run := range all.Items { // newest first
		if run.ID != mine[len(mine)-1-i] {
			t.Fatalf("run %d is %v, want %v", i, run.ID, mine[len(mine)-1-i])
		}
	}
	if all.Items[3].Status != "failed" || all.Items[3].Error == nil || *all.Items[3].Error != "boom" ||
		all.Items[3].DurationMS == nil || *all.Items[3].DurationMS != 1500 || all.Items[0].FinishedAt != nil {
		t.Fatalf("run fields: %s", r.body)
	}
	if all.Items[1].CompanyID != nil {
		t.Fatal("tenant-wide run has a company")
	}

	var f page[core.JobRun]
	owner.do(http.MethodGet, "/api/v1/core/job-runs?job=reports.daily", nil).json(t, &f)
	if len(f.Items) != 2 {
		t.Fatalf("job filter: %d runs", len(f.Items))
	}
	owner.do(http.MethodGet, "/api/v1/core/job-runs?status=failed", nil).json(t, &f)
	if len(f.Items) != 1 || f.Items[0].ID != mine[1] {
		t.Fatalf("status filter: %+v", f.Items)
	}
	owner.do(http.MethodGet, "/api/v1/core/job-runs?job=sales.reminders&status=running", nil).json(t, &f)
	if len(f.Items) != 1 || f.Items[0].ID != mine[4] {
		t.Fatalf("job and status filter: %+v", f.Items)
	}

	// Keyset pages of two.
	var got []uuid.UUID
	cursor := ""
	for pages := 0; pages < 5; pages++ {
		path := "/api/v1/core/job-runs?limit=2"
		if cursor != "" {
			path += "&cursor=" + cursor
		}
		var p page[core.JobRun]
		r := owner.do(http.MethodGet, path, nil)
		want(t, r, http.StatusOK)
		r.json(t, &p)
		for _, run := range p.Items {
			got = append(got, run.ID)
		}
		if p.NextCursor == "" {
			break
		}
		cursor = p.NextCursor
	}
	if len(got) != len(mine) {
		t.Fatalf("paged through %d runs, want %d", len(got), len(mine))
	}
	for i := range got {
		if got[i] != all.Items[i].ID {
			t.Fatalf("page order differs at %d", i)
		}
	}

	wantCode(t, owner.do(http.MethodGet, "/api/v1/core/job-runs?status=exploded", nil), http.StatusUnprocessableEntity, "invalid_query")
	wantCode(t, owner.do(http.MethodGet, "/api/v1/core/job-runs?cursor=%21", nil), http.StatusUnprocessableEntity, "invalid_cursor")
	noCompany := owner
	noCompany.company = ""
	wantCode(t, noCompany.do(http.MethodGet, "/api/v1/core/job-runs", nil), http.StatusUnprocessableEntity, "company_required")
	_, cashEmail := a.createUser(owner, tn, "cashier")
	ctok, _ := a.login(tn.Slug, cashEmail, password)
	wantCode(t, session{a: a, token: ctok.AccessToken, company: tn.CompanyID.String()}.do(http.MethodGet, "/api/v1/core/job-runs", nil),
		http.StatusForbidden, "forbidden")
	// Managers see job runs (core.*.view covers core.job_run.view).
	_, mgrEmail := a.createUser(owner, tn, "manager")
	mtok, _ := a.login(tn.Slug, mgrEmail, password)
	want(t, session{a: a, token: mtok.AccessToken, company: tn.CompanyID.String()}.do(http.MethodGet, "/api/v1/core/job-runs", nil), http.StatusOK)
}
