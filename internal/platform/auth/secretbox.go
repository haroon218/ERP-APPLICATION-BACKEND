package auth

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strings"
)

// Keyring encrypts small secrets at rest (TOTP secrets) with AES-256-GCM. Every sealed value names
// the key that sealed it, so keys can be rotated: put the new key first in ERP_MFA_KEYS and keep the
// old ones after it. New values use the first key; old values still open and are re-sealed with the
// new key the next time they are used.
type Keyring struct {
	active string
	keys   map[string][]byte
}

var kidRe = regexp.MustCompile(`^[A-Za-z0-9_-]{1,32}$`)

const sealPrefix = "v1"

// ParseKeyring reads "kid:base64key,kid2:base64key". Each key is 32 bytes (standard or URL-safe
// base64). The first key is the active one.
func ParseKeyring(spec string) (*Keyring, error) {
	k := &Keyring{keys: map[string][]byte{}}
	for _, part := range strings.Split(spec, ",") {
		part = strings.TrimSpace(part)
		if part == "" {
			continue
		}
		kid, b64, ok := strings.Cut(part, ":")
		if !ok || !kidRe.MatchString(kid) {
			return nil, fmt.Errorf("auth: key entry %q must be <id>:<base64 key> with an id of letters, digits, '-' or '_'", redact(part))
		}
		key, err := decodeKey(b64)
		if err != nil || len(key) != 32 {
			return nil, fmt.Errorf("auth: key %q must be 32 bytes of base64", kid)
		}
		if _, dup := k.keys[kid]; dup {
			return nil, fmt.Errorf("auth: key id %q appears twice", kid)
		}
		k.keys[kid] = key
		if k.active == "" {
			k.active = kid
		}
	}
	if k.active == "" {
		return nil, errors.New("auth: no encryption key given")
	}
	return k, nil
}

func decodeKey(s string) ([]byte, error) {
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		if b, err := enc.DecodeString(s); err == nil {
			return b, nil
		}
	}
	return nil, errors.New("not base64")
}

func redact(s string) string {
	if kid, _, ok := strings.Cut(s, ":"); ok {
		return kid + ":…"
	}
	return "…"
}

// KeyringFromEnv reads ERP_MFA_KEYS. When it is not set outside production, a development key is
// derived from the JWT secret, so local runs and tests need no setup. In production
// (ERP_ENV=production) the variable is required.
func KeyringFromEnv(jwtSecret []byte) (*Keyring, error) {
	if spec := os.Getenv("ERP_MFA_KEYS"); spec != "" {
		return ParseKeyring(spec)
	}
	if os.Getenv("ERP_ENV") == "production" {
		return nil, errors.New("auth: ERP_MFA_KEYS must be set in production (for example k1:<32 random bytes, base64>)")
	}
	return &Keyring{active: "dev", keys: map[string][]byte{"dev": derive(jwtSecret, "erp/mfa-key/v1")}}, nil
}

// derive returns a 32-byte key for one purpose from a high-entropy secret (HMAC-SHA256 as a KDF).
func derive(secret []byte, purpose string) []byte {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(purpose))
	return m.Sum(nil)
}

// SubKey derives a 32-byte key for another use of the API secret, such as signing download links,
// so no extra secret has to be configured. Each purpose gets an independent key.
func (s *Service) SubKey(purpose string) []byte { return derive(s.Secret, "erp/subkey/"+purpose) }

// ActiveKeyID is the id of the key new values are sealed with.
func (k *Keyring) ActiveKeyID() string { return k.active }

// Seal encrypts plaintext. aad binds the value to where it is stored (for example the table, column
// and row id), so a sealed value copied to another row does not open.
func (k *Keyring) Seal(plaintext, aad []byte) (string, error) {
	gcm, err := newGCM(k.keys[k.active])
	if err != nil {
		return "", err
	}
	nonce := make([]byte, gcm.NonceSize())
	if _, err := rand.Read(nonce); err != nil {
		return "", err
	}
	ct := gcm.Seal(nonce, nonce, plaintext, aad)
	return sealPrefix + ":" + k.active + ":" + base64.RawStdEncoding.EncodeToString(ct), nil
}

// Open decrypts a value made by Seal and returns the id of the key that sealed it.
func (k *Keyring) Open(sealed string, aad []byte) (plaintext []byte, kid string, err error) {
	parts := strings.SplitN(sealed, ":", 3)
	if len(parts) != 3 || parts[0] != sealPrefix {
		return nil, "", errors.New("auth: sealed value has an unknown format")
	}
	kid = parts[1]
	key, ok := k.keys[kid]
	if !ok {
		return nil, kid, fmt.Errorf("auth: sealed value uses key %q, which is not in ERP_MFA_KEYS", kid)
	}
	raw, err := base64.RawStdEncoding.DecodeString(parts[2])
	if err != nil {
		return nil, kid, errors.New("auth: sealed value is not valid base64")
	}
	gcm, err := newGCM(key)
	if err != nil {
		return nil, kid, err
	}
	if len(raw) < gcm.NonceSize()+gcm.Overhead() {
		return nil, kid, errors.New("auth: sealed value is too short")
	}
	pt, err := gcm.Open(nil, raw[:gcm.NonceSize()], raw[gcm.NonceSize():], aad)
	if err != nil {
		return nil, kid, errors.New("auth: sealed value does not open (wrong key or tampered)")
	}
	return pt, kid, nil
}

func newGCM(key []byte) (cipher.AEAD, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	return cipher.NewGCM(block)
}
