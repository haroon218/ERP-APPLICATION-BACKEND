// Package webhook signs and sends outgoing webhook calls safely (docs/16 §8, docs/15 §9 A08/A10).
//
//   - Sign / Verify: X-ERP-Signature: t=<unix seconds>,v1=<hex HMAC-SHA256(secret, t + "." + body)>,
//     with one v1 per valid secret while a rotated secret overlaps the new one.
//   - CheckURL: https only, no user info, and every address the host resolves to must be public
//     (no loopback, private, link-local, CGNAT, multicast or reserved ranges).
//   - NewClient: an HTTP client that re-checks the address it actually connects to (so a DNS answer
//     that changes after CheckURL cannot reach an internal host), uses no proxy, follows no
//     redirects and gives up after a timeout.
//
// Tests that deliver to an httptest TLS server on 127.0.0.1 open a hole with AllowForTest.
package webhook

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// Header names of a delivery.
const (
	HeaderSignature = "X-ERP-Signature"
	HeaderEventID   = "X-ERP-Event-Id"
	HeaderEventType = "X-ERP-Event-Type"
	HeaderAttempt   = "X-ERP-Delivery-Attempt"
	// DefaultTolerance is how old a signature timestamp receivers should accept.
	DefaultTolerance = 5 * time.Minute
)

// NewSecret returns a random signing secret, shown to the user once.
func NewSecret() (string, error) {
	b := make([]byte, 32)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "whsec_" + base64.RawURLEncoding.EncodeToString(b), nil
}

func mac(secret []byte, ts string, body []byte) string {
	m := hmac.New(sha256.New, secret)
	m.Write([]byte(ts))
	m.Write([]byte{'.'})
	m.Write(body)
	return hex.EncodeToString(m.Sum(nil))
}

// Sign returns the X-ERP-Signature value of body at time t, with one v1 per secret.
func Sign(t time.Time, body []byte, secrets ...[]byte) string {
	ts := strconv.FormatInt(t.Unix(), 10)
	var b strings.Builder
	b.WriteString("t=" + ts)
	for _, s := range secrets {
		b.WriteString(",v1=" + mac(s, ts, body))
	}
	return b.String()
}

// Errors of Verify.
var (
	ErrBadSignature = errors.New("webhook: signature does not match")
	ErrStale        = errors.New("webhook: signature timestamp outside the tolerance")
)

// Verify checks a signature header the way a receiver should: the timestamp is within tolerance
// of now and one v1 matches HMAC-SHA256(secret, t + "." + body).
func Verify(header string, body, secret []byte, now time.Time, tolerance time.Duration) error {
	var ts string
	var sigs []string
	for _, part := range strings.Split(header, ",") {
		k, v, ok := strings.Cut(strings.TrimSpace(part), "=")
		if !ok {
			continue
		}
		switch k {
		case "t":
			ts = v
		case "v1":
			sigs = append(sigs, v)
		}
	}
	sec, err := strconv.ParseInt(ts, 10, 64)
	if err != nil || len(sigs) == 0 {
		return ErrBadSignature
	}
	if d := now.Sub(time.Unix(sec, 0)); d > tolerance || d < -tolerance {
		return ErrStale
	}
	want := mac(secret, ts, body)
	for _, s := range sigs {
		if hmac.Equal([]byte(s), []byte(want)) {
			return nil
		}
	}
	return ErrBadSignature
}

// ---- SSRF guard ----

var blocked = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8",       // "this network"
		"100.64.0.0/10",   // carrier-grade NAT
		"192.0.0.0/24",    // IETF protocol assignments
		"192.0.2.0/24",    // TEST-NET-1
		"198.18.0.0/15",   // benchmarking
		"198.51.100.0/24", // TEST-NET-2
		"203.0.113.0/24",  // TEST-NET-3
		"240.0.0.0/4",     // reserved, broadcast
		"64:ff9b::/96",    // NAT64: could reach a private IPv4 address
		"64:ff9b:1::/48",  // local-use NAT64
		"100::/64",        // discard
		"2001:db8::/32",   // documentation
		"2002::/16",       // 6to4: embeds an IPv4 address
		"fec0::/10",       // deprecated site-local
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

// PublicAddr reports whether a webhook may be sent to addr.
func PublicAddr(addr netip.Addr) bool {
	addr = addr.Unmap()
	if !addr.IsValid() || addr.IsLoopback() || addr.IsPrivate() || addr.IsLinkLocalUnicast() || addr.IsLinkLocalMulticast() ||
		addr.IsInterfaceLocalMulticast() || addr.IsMulticast() || addr.IsUnspecified() {
		return false
	}
	for _, p := range blocked {
		if p.Contains(addr) {
			return false
		}
	}
	return true
}

var (
	testMu    sync.RWMutex
	testAllow []netip.Prefix
)

// Cleaner is satisfied by *testing.T: AllowForTest needs it so the hole is closed after the test.
type Cleaner interface{ Cleanup(func()) }

// AllowForTest lets webhooks reach the given ranges (an httptest server on 127.0.0.1) until the
// test ends. Production code never calls it.
func AllowForTest(t Cleaner, prefixes ...netip.Prefix) {
	testMu.Lock()
	prev := testAllow
	testAllow = append(append([]netip.Prefix(nil), prev...), prefixes...)
	testMu.Unlock()
	t.Cleanup(func() {
		testMu.Lock()
		testAllow = prev
		testMu.Unlock()
	})
}

func allowed(addr netip.Addr) bool {
	addr = addr.Unmap()
	testMu.RLock()
	for _, p := range testAllow {
		if p.Contains(addr) {
			testMu.RUnlock()
			return true
		}
	}
	testMu.RUnlock()
	return PublicAddr(addr)
}

// ErrUnsafeURL is wrapped by every CheckURL refusal.
var ErrUnsafeURL = errors.New("webhook: unsafe URL")

// Resolver looks up a host's addresses; net.DefaultResolver satisfies it.
type Resolver interface {
	LookupNetIP(ctx context.Context, network, host string) ([]netip.Addr, error)
}

// CheckURL validates a target URL at save time and before each delivery: absolute https URL, no
// user info, a host name or address, and every address the host resolves to is public.
func CheckURL(ctx context.Context, raw string, res Resolver) error {
	if len(raw) > 2000 {
		return fmt.Errorf("%w: longer than 2000 characters", ErrUnsafeURL)
	}
	u, err := url.Parse(raw)
	if err != nil || !u.IsAbs() || u.Opaque != "" {
		return fmt.Errorf("%w: not an absolute URL", ErrUnsafeURL)
	}
	if u.Scheme != "https" {
		return fmt.Errorf("%w: only https URLs are allowed", ErrUnsafeURL)
	}
	if u.User != nil {
		return fmt.Errorf("%w: user names and passwords in the URL are not allowed", ErrUnsafeURL)
	}
	host := u.Hostname()
	if host == "" {
		return fmt.Errorf("%w: no host", ErrUnsafeURL)
	}
	if p := u.Port(); p != "" {
		if n, err := strconv.Atoi(p); err != nil || n < 1 || n > 65535 {
			return fmt.Errorf("%w: bad port", ErrUnsafeURL)
		}
	}
	var addrs []netip.Addr
	if a, err := netip.ParseAddr(host); err == nil {
		addrs = []netip.Addr{a}
	} else {
		if res == nil {
			res = net.DefaultResolver
		}
		lctx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		addrs, err = res.LookupNetIP(lctx, "ip", host)
		if err != nil || len(addrs) == 0 {
			return fmt.Errorf("%w: the host %s does not resolve", ErrUnsafeURL, host)
		}
	}
	for _, a := range addrs {
		if !allowed(a) {
			return fmt.Errorf("%w: %s resolves to a private or reserved address", ErrUnsafeURL, host)
		}
	}
	return nil
}

// errBlockedDial is returned when the connection would reach a non-public address.
var errBlockedDial = errors.New("webhook: connection to a private or reserved address refused")

func dialControl(_, address string, _ syscall.RawConn) error {
	host, _, err := net.SplitHostPort(address)
	if err != nil {
		return errBlockedDial
	}
	a, err := netip.ParseAddr(host)
	if err != nil || !allowed(a) {
		return errBlockedDial
	}
	return nil
}

// NewClient returns the client deliveries use. tlsConfig is nil in production (system roots);
// tests pass the httptest server's.
func NewClient(timeout time.Duration, tlsConfig *tls.Config) *http.Client {
	if timeout <= 0 {
		timeout = 10 * time.Second
	}
	d := &net.Dialer{Timeout: 5 * time.Second, Control: dialControl}
	tr := &http.Transport{
		Proxy:                 nil, // a proxy would hide the target address from dialControl
		DialContext:           d.DialContext,
		TLSClientConfig:       tlsConfig,
		TLSHandshakeTimeout:   5 * time.Second,
		ResponseHeaderTimeout: timeout,
		MaxIdleConns:          20,
		IdleConnTimeout:       30 * time.Second,
		ForceAttemptHTTP2:     true,
	}
	return &http.Client{
		Transport:     tr,
		Timeout:       timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// Delivery is one call to make.
type Delivery struct {
	URL       string
	Body      []byte
	EventID   string
	EventType string
	Attempt   int
	Secrets   [][]byte // current first; a rotated-out secret still in its overlap second
}

// Result is what came back. Success is any 2xx (redirects are not followed, so 3xx fails).
type Result struct {
	StatusCode int
	Duration   time.Duration
	Response   string // the first 1 KiB of the answer, for the delivery log
	Err        error
}

// OK reports whether the receiver accepted the delivery.
func (r Result) OK() bool { return r.Err == nil && r.StatusCode >= 200 && r.StatusCode < 300 }

// Send checks the URL again, signs the body and posts it.
func Send(ctx context.Context, c *http.Client, d Delivery, now time.Time) Result {
	start := time.Now()
	res := Result{}
	if err := CheckURL(ctx, d.URL, nil); err != nil {
		res.Err = err
		return res
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, d.URL, bytes.NewReader(d.Body))
	if err != nil {
		res.Err = err
		return res
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "ERP-Webhooks/1.0")
	req.Header.Set(HeaderSignature, Sign(now, d.Body, d.Secrets...))
	req.Header.Set(HeaderEventID, d.EventID)
	req.Header.Set(HeaderEventType, d.EventType)
	req.Header.Set(HeaderAttempt, strconv.Itoa(d.Attempt))
	resp, err := c.Do(req)
	res.Duration = time.Since(start)
	if err != nil {
		res.Err = err
		return res
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 64<<10))
	res.StatusCode, res.Response = resp.StatusCode, string(b)
	if !res.OK() {
		res.Err = fmt.Errorf("webhook: receiver answered HTTP %d", resp.StatusCode)
	}
	return res
}
