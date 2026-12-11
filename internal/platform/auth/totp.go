package auth

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha1"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base32"
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"net/url"
	"strings"
	"time"

	"github.com/google/uuid"
)

// TOTP parameters (RFC 6238 defaults, which every authenticator app supports).
const (
	totpStep        = 30 // seconds
	totpDigits      = 6
	totpSkew        = 1 // accept codes one step before and after the current one
	totpSecretBytes = 20
	recoveryCodes   = 10
)

var b32 = base32.StdEncoding.WithPadding(base32.NoPadding)

// newTOTPSecret returns a random 160-bit secret.
func newTOTPSecret() ([]byte, error) {
	b := make([]byte, totpSecretBytes)
	_, err := rand.Read(b)
	return b, err
}

// totpAt is the RFC 4226 HOTP value of counter step, as a zero-padded decimal string.
func totpAt(secret []byte, step int64) string {
	var msg [8]byte
	binary.BigEndian.PutUint64(msg[:], uint64(step))
	m := hmac.New(sha1.New, secret)
	m.Write(msg[:])
	sum := m.Sum(nil)
	off := sum[len(sum)-1] & 0x0f
	v := binary.BigEndian.Uint32(sum[off:off+4]) & 0x7fffffff
	return fmt.Sprintf("%0*d", totpDigits, v%1_000_000)
}

// totpStepAt is the time step that contains t.
func totpStepAt(t time.Time) int64 { return t.Unix() / totpStep }

// TOTPCode returns the code an authenticator shows at time t for a base32 secret. Tests and
// operator tooling use it; the server never needs it.
func TOTPCode(base32Secret string, t time.Time) (string, error) {
	secret, err := b32.DecodeString(strings.ToUpper(strings.TrimSpace(base32Secret)))
	if err != nil {
		return "", err
	}
	return totpAt(secret, totpStepAt(t)), nil
}

// verifyTOTP checks code against the steps around now. Steps at or before lastStep are refused, so
// a code cannot be used twice (and an older code cannot follow a newer one). It returns the step
// that matched.
func verifyTOTP(secret []byte, code string, now time.Time, lastStep int64) (int64, bool) {
	code = strings.TrimSpace(code)
	if len(code) != totpDigits {
		return 0, false
	}
	cur := totpStepAt(now)
	matched, ok := int64(0), false
	for off := int64(-totpSkew); off <= totpSkew; off++ {
		step := cur + off
		// Compare every candidate, in constant time, so timing does not reveal which step matched.
		if subtle.ConstantTimeCompare([]byte(totpAt(secret, step)), []byte(code)) == 1 && step > lastStep && !ok {
			matched, ok = step, true
		}
	}
	return matched, ok
}

// isTOTPCode reports whether s looks like a TOTP code rather than a recovery code.
func isTOTPCode(s string) bool {
	s = strings.TrimSpace(s)
	if len(s) != totpDigits {
		return false
	}
	for _, c := range s {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// otpauthURI is the key-URI format authenticator apps read from a QR code.
func otpauthURI(issuer, account string, secret []byte) string {
	label := url.PathEscape(issuer + ":" + account)
	q := url.Values{}
	q.Set("secret", b32.EncodeToString(secret))
	q.Set("issuer", issuer)
	q.Set("algorithm", "SHA1")
	q.Set("digits", fmt.Sprint(totpDigits))
	q.Set("period", fmt.Sprint(totpStep))
	return "otpauth://totp/" + label + "?" + q.Encode()
}

// Recovery codes are ten characters from the base32 alphabet (50 bits each), shown as xxxxx-xxxxx.
// They are random and long, so a salted SHA-256 is enough to store them (a slow hash would make
// checking ten of them slow without adding protection).
const recoveryAlphabet = "abcdefghijklmnopqrstuvwxyz234567"

func newRecoveryCodes() ([]string, error) {
	out := make([]string, recoveryCodes)
	buf := make([]byte, 10)
	for i := range out {
		if _, err := rand.Read(buf); err != nil {
			return nil, err
		}
		var sb strings.Builder
		for j, b := range buf {
			if j == 5 {
				sb.WriteByte('-')
			}
			sb.WriteByte(recoveryAlphabet[int(b)%len(recoveryAlphabet)]) // 256 % 32 == 0: no bias
		}
		out[i] = sb.String()
	}
	return out, nil
}

func normaliseRecoveryCode(s string) string {
	s = strings.ToLower(s)
	return strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' || r == '\t' {
			return -1
		}
		return r
	}, s)
}

// hashRecoveryCode binds the hash to the owner, so equal codes of two users hash differently.
func hashRecoveryCode(owner uuid.UUID, code string) string {
	sum := sha256.Sum256([]byte("erp-recovery:" + owner.String() + ":" + normaliseRecoveryCode(code)))
	return hex.EncodeToString(sum[:])
}

func hashRecoveryCodes(owner uuid.UUID, codes []string) []string {
	out := make([]string, len(codes))
	for i, c := range codes {
		out[i] = hashRecoveryCode(owner, c)
	}
	return out
}
