package auth

import (
	"crypto/rand"
	"encoding/base64"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/erp/erp/internal/shared/apperr"
)

// RFC 6238 appendix B, SHA-1 secret "12345678901234567890"; six-digit codes are the last six digits.
func TestTOTPRFC6238Vectors(t *testing.T) {
	secret := []byte("12345678901234567890")
	for unix, want := range map[int64]string{
		59: "287082", 1111111109: "081804", 1111111111: "050471", 1234567890: "005924", 2000000000: "279037", 20000000000: "353130",
	} {
		if got := totpAt(secret, totpStepAt(time.Unix(unix, 0))); got != want {
			t.Errorf("T=%d: %s, want %s", unix, got, want)
		}
	}
	b32secret := b32.EncodeToString(secret)
	if code, _ := TOTPCode(strings.ToLower(b32secret), time.Unix(59, 0)); code != "287082" {
		t.Errorf("TOTPCode: %s", code)
	}
}

func TestTOTPWindowAndReplay(t *testing.T) {
	secret, _ := newTOTPSecret()
	now := time.Unix(1_800_000_015, 0)
	step := totpStepAt(now)
	at := func(d time.Duration) string { return totpAt(secret, totpStepAt(now.Add(d))) }

	for _, d := range []time.Duration{-30 * time.Second, 0, 30 * time.Second} {
		if got, ok := verifyTOTP(secret, at(d), now, 0); !ok || got != totpStepAt(now.Add(d)) {
			t.Errorf("offset %v refused", d)
		}
	}
	for _, d := range []time.Duration{-60 * time.Second, 60 * time.Second, 10 * time.Minute} {
		if _, ok := verifyTOTP(secret, at(d), now, 0); ok {
			t.Errorf("offset %v accepted", d)
		}
	}
	// A used step (or an older one) is refused; a later one is still fine.
	if _, ok := verifyTOTP(secret, at(0), now, step); ok {
		t.Error("code of an already used step accepted")
	}
	if _, ok := verifyTOTP(secret, at(-30*time.Second), now, step); ok {
		t.Error("code older than the last used step accepted")
	}
	if _, ok := verifyTOTP(secret, at(30*time.Second), now, step); !ok {
		t.Error("next step refused after a use")
	}
	for _, bad := range []string{"", "12345", "1234567", "abcdef"} {
		if _, ok := verifyTOTP(secret, bad, now, 0); ok {
			t.Errorf("%q accepted", bad)
		}
	}
	if !isTOTPCode(" 123456 ") || isTOTPCode("abcde-fghij") || isTOTPCode("12345") {
		t.Error("isTOTPCode")
	}
}

func TestOTPAuthURI(t *testing.T) {
	u := otpauthURI("ERP (Acme & Co)", "a@b.test @ acme", []byte("12345678901234567890"))
	for _, part := range []string{"otpauth://totp/ERP%20%28Acme%20&%20Co%29:a@b.test%20@%20acme?", "secret=GEZDGNBVGY3TQOJQGEZDGNBVGY3TQOJQ",
		"issuer=ERP+%28Acme+%26+Co%29", "algorithm=SHA1", "digits=6", "period=30"} {
		if !strings.Contains(u, part) {
			t.Errorf("URI %q lacks %q", u, part)
		}
	}
}

func TestRecoveryCodes(t *testing.T) {
	codes, err := newRecoveryCodes()
	if err != nil {
		t.Fatal(err)
	}
	seen := map[string]bool{}
	for _, c := range codes {
		if len(c) != 11 || c[5] != '-' || seen[c] {
			t.Fatalf("bad or repeated code %q", c)
		}
		seen[c] = true
	}
	if len(codes) != 10 {
		t.Fatalf("%d codes", len(codes))
	}
	owner := uuid.New()
	h := hashRecoveryCode(owner, codes[0])
	if hashRecoveryCode(owner, strings.ToUpper(strings.ReplaceAll(codes[0], "-", " "))) != h {
		t.Error("hash depends on case or separators")
	}
	if hashRecoveryCode(uuid.New(), codes[0]) == h {
		t.Error("hash is not bound to the owner")
	}
}

func key32() string {
	b := make([]byte, 32)
	_, _ = rand.Read(b)
	return base64.StdEncoding.EncodeToString(b)
}

func TestKeyringSealOpenRotateTamper(t *testing.T) {
	k1 := key32()
	old, err := ParseKeyring("k1:" + k1)
	if err != nil {
		t.Fatal(err)
	}
	aad := []byte("core.users.totp_secret:" + uuid.NewString())
	sealed, err := old.Seal([]byte("secret"), aad)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(sealed, "v1:k1:") || strings.Contains(sealed, "secret") {
		t.Fatalf("sealed value %q", sealed)
	}
	if pt, kid, err := old.Open(sealed, aad); err != nil || string(pt) != "secret" || kid != "k1" {
		t.Fatalf("open: %q %q %v", pt, kid, err)
	}
	// Bound to its row.
	if _, _, err := old.Open(sealed, []byte("core.users.totp_secret:"+uuid.NewString())); err == nil {
		t.Fatal("opened with another row's AAD")
	}
	// Tampering is detected.
	b := []byte(sealed)
	b[len(b)-3] ^= 1
	if _, _, err := old.Open(string(b), aad); err == nil {
		t.Fatal("tampered value opened")
	}
	// Rotation: new key first, old key kept for reading.
	rotated, err := ParseKeyring(" k2:" + key32() + " , k1:" + k1)
	if err != nil {
		t.Fatal(err)
	}
	if rotated.ActiveKeyID() != "k2" {
		t.Fatalf("active key %q", rotated.ActiveKeyID())
	}
	if pt, kid, err := rotated.Open(sealed, aad); err != nil || string(pt) != "secret" || kid != "k1" {
		t.Fatalf("old value after rotation: %q %q %v", pt, kid, err)
	}
	s := &Service{Keys: rotated}
	pt, reseal, err := s.openSecret(sealed, aad)
	if err != nil || string(pt) != "secret" || !strings.HasPrefix(reseal, "v1:k2:") {
		t.Fatalf("re-seal on use: %q %v", reseal, err)
	}
	// A key that was dropped cannot open its values.
	dropped, _ := ParseKeyring("k2:" + key32())
	if _, _, err := dropped.Open(sealed, aad); err == nil {
		t.Fatal("opened without its key")
	}
	for _, bad := range []string{"", "k1", "k1:short", "bad id:" + k1, "k1:" + k1 + ",k1:" + k1} {
		if _, err := ParseKeyring(bad); err == nil {
			t.Errorf("ParseKeyring(%q) accepted", bad)
		}
	}
}

func TestKeyringFromEnv(t *testing.T) {
	t.Setenv("ERP_MFA_KEYS", "")
	t.Setenv("ERP_ENV", "production")
	if _, err := KeyringFromEnv([]byte("0123456789abcdef0123456789abcdef")); err == nil {
		t.Fatal("production without ERP_MFA_KEYS accepted")
	}
	t.Setenv("ERP_ENV", "development")
	k, err := KeyringFromEnv([]byte("0123456789abcdef0123456789abcdef"))
	if err != nil || k.ActiveKeyID() != "dev" {
		t.Fatalf("dev keyring: %v", err)
	}
	t.Setenv("ERP_MFA_KEYS", "prod1:"+key32())
	if k, err := KeyringFromEnv(nil); err != nil || k.ActiveKeyID() != "prod1" {
		t.Fatalf("env keyring: %v", err)
	}
}

func TestValidatePIN(t *testing.T) {
	for _, ok := range []string{"4826", "59371", "593716", "1357", "0102"} {
		if err := ValidatePIN(ok); err != nil {
			t.Errorf("%q refused: %v", ok, err)
		}
	}
	for _, bad := range []string{"", "123", "1234567", "12a4", " 1234", "0000", "1234", "4321", "123456", "7890", "3210", "999999"} {
		if err := ValidatePIN(bad); apperr.Code(err) != "weak_pin" {
			t.Errorf("%q accepted", bad)
		}
	}
}

// The short-lived tokens cannot stand in for one another.
func TestTokenKindsAreSeparate(t *testing.T) {
	s := testService(t)
	tenantID, userID := uuid.New(), uuid.New()
	access, _ := s.issueAccess(tenantID, userID, uuid.New(), []string{AMRPassword})
	mfa, _ := s.issueMFA(audMFATenant, tenantID, userID, false)
	pmfa, _ := s.issueMFA(audMFAPlatform, uuid.Nil, userID, true)
	plat, _ := s.issuePlatform(userID)

	if _, _, err := s.ParseAccess(mfa); err == nil {
		t.Error("MFA token accepted as an access token")
	}
	if _, _, err := s.ParseAccess(plat.AccessToken); err == nil {
		t.Error("platform token accepted as an access token")
	}
	if _, _, _, err := s.parseMFA(audMFATenant, access); err == nil {
		t.Error("access token accepted as an MFA token")
	}
	if _, _, _, err := s.parseMFA(audMFATenant, pmfa); err == nil {
		t.Error("operator MFA token accepted for a tenant user")
	}
	if _, err := s.parsePlatform(access); err == nil {
		t.Error("access token accepted as a platform token")
	}
	if _, err := s.parsePlatform(pmfa); err == nil {
		t.Error("MFA token accepted as a platform token")
	}
	if gotT, gotU, enroll, err := s.parseMFA(audMFATenant, mfa); err != nil || gotT != tenantID || gotU != userID || enroll {
		t.Errorf("tenant MFA token: %v %v %v %v", gotT, gotU, enroll, err)
	}
	if _, gotU, enroll, err := s.parseMFA(audMFAPlatform, pmfa); err != nil || gotU != userID || !enroll {
		t.Errorf("operator MFA token: %v %v %v", gotU, enroll, err)
	}
	if id, err := s.parsePlatform(plat.AccessToken); err != nil || id != userID {
		t.Errorf("platform token: %v %v", id, err)
	}
	// MFA tokens last five minutes.
	s.Now = func() time.Time { return time.Now().Add(6 * time.Minute) }
	if _, _, _, err := s.parseMFA(audMFATenant, mfa); apperr.Code(err) != "mfa_token_invalid" {
		t.Errorf("expired MFA token: %v", err)
	}
	// Session id and amr travel in the access token.
	s.Now = time.Now
	sid := uuid.New()
	tok, _ := s.issueAccess(tenantID, userID, sid, []string{AMRPassword, AMROTP})
	_, _, sess, err := s.parseAccess(tok)
	if err != nil || sess.ID != sid || !sess.HasOTP() {
		t.Errorf("session claims: %+v %v", sess, err)
	}
}
