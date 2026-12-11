package webhook

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"testing"
	"time"
)

func TestSignAndVerify(t *testing.T) {
	now := time.Unix(1_800_000_000, 0)
	body := []byte(`{"id":"e1","type":"sales.invoice.posted"}`)
	h := Sign(now, body, []byte("new-secret"), []byte("old-secret"))
	if !strings.HasPrefix(h, "t=1800000000,v1=") || strings.Count(h, "v1=") != 2 {
		t.Fatalf("header %q", h)
	}
	// Known answer: HMAC-SHA256("k", "1800000000.{}").
	if got := Sign(now, []byte("{}"), []byte("k")); got != "t=1800000000,v1="+mac([]byte("k"), "1800000000", []byte("{}")) {
		t.Fatalf("sign %q", got)
	}
	for _, secret := range []string{"new-secret", "old-secret"} {
		if err := Verify(h, body, []byte(secret), now.Add(time.Minute), DefaultTolerance); err != nil {
			t.Fatalf("%s: %v", secret, err)
		}
	}
	if err := Verify(h, body, []byte("other"), now, DefaultTolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("wrong secret: %v", err)
	}
	if err := Verify(h, append(body, ' '), []byte("new-secret"), now, DefaultTolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("changed body: %v", err)
	}
	if err := Verify(h, body, []byte("new-secret"), now.Add(6*time.Minute), DefaultTolerance); !errors.Is(err, ErrStale) {
		t.Fatalf("replayed after 6 minutes: %v", err)
	}
	if err := Verify("v1=abc", body, []byte("new-secret"), now, DefaultTolerance); !errors.Is(err, ErrBadSignature) {
		t.Fatalf("no timestamp: %v", err)
	}
	s1, _ := NewSecret()
	s2, _ := NewSecret()
	if !strings.HasPrefix(s1, "whsec_") || len(s1) < 40 || s1 == s2 {
		t.Fatalf("secrets %q %q", s1, s2)
	}
}

func TestPublicAddr(t *testing.T) {
	for addr, want := range map[string]bool{
		"8.8.8.8": true, "1.1.1.1": true, "2606:4700:4700::1111": true, "203.0.114.1": true,
		"127.0.0.1": false, "127.9.9.9": false, "10.1.2.3": false, "172.16.0.1": false, "172.31.255.255": false,
		"192.168.1.1": false, "169.254.169.254": false, "100.64.0.1": false, "0.0.0.0": false, "0.1.2.3": false,
		"224.0.0.1": false, "255.255.255.255": false, "198.18.0.1": false, "192.0.2.10": false,
		"::1": false, "::": false, "fe80::1": false, "fc00::1": false, "fd12:3456::1": false, "ff02::1": false,
		"::ffff:127.0.0.1": false, "::ffff:10.0.0.1": false, "64:ff9b::a00:1": false, "2002:a00:1::1": false,
	} {
		if got := PublicAddr(netip.MustParseAddr(addr)); got != want {
			t.Errorf("PublicAddr(%s) = %v, want %v", addr, got, want)
		}
	}
}

type fakeResolver map[string][]netip.Addr

func (f fakeResolver) LookupNetIP(_ context.Context, _, host string) ([]netip.Addr, error) {
	if a, ok := f[host]; ok {
		return a, nil
	}
	return nil, errors.New("no such host")
}

func TestCheckURL(t *testing.T) {
	res := fakeResolver{
		"hooks.example.com":   {netip.MustParseAddr("93.184.216.34")},
		"internal.example":    {netip.MustParseAddr("10.0.0.5")},
		"mixed.example":       {netip.MustParseAddr("93.184.216.34"), netip.MustParseAddr("127.0.0.1")},
		"metadata.example":    {netip.MustParseAddr("169.254.169.254")},
		"v6-loopback.example": {netip.MustParseAddr("::1")},
	}
	ctx := context.Background()
	for raw, ok := range map[string]bool{
		"https://hooks.example.com/erp":        true,
		"https://hooks.example.com:8443/x?y=1": true,
		"https://93.184.216.34/hook":           true,
		"http://hooks.example.com/erp":         false, // not https
		"ftp://hooks.example.com/":             false,
		"https://user:pw@hooks.example.com/":   false, // user info
		"https://internal.example/":            false, // private after DNS
		"https://mixed.example/":               false, // one private address is enough to refuse
		"https://metadata.example/latest":      false, // link-local (cloud metadata)
		"https://v6-loopback.example/":         false,
		"https://127.0.0.1/":                   false,
		"https://[::1]:8443/":                  false,
		"https://[::ffff:7f00:1]/":             false,
		"https://10.0.0.1/":                    false,
		"https://unknown.example/":             false, // does not resolve
		"/relative/path":                       false,
		"https:///nohost":                      false,
		"https://hooks.example.com:99999/":     false,
	} {
		err := CheckURL(ctx, raw, res)
		if ok && err != nil {
			t.Errorf("%s refused: %v", raw, err)
		}
		if !ok && !errors.Is(err, ErrUnsafeURL) {
			t.Errorf("%s accepted (err %v)", raw, err)
		}
	}
}

func TestClientRefusesPrivateTargetsAndRedirects(t *testing.T) {
	var got http.Header
	var gotBody []byte
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/moved" {
			http.Redirect(w, r, "https://169.254.169.254/latest", http.StatusFound)
			return
		}
		got = r.Header.Clone()
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusAccepted)
		_, _ = io.WriteString(w, "thanks")
	}))
	defer srv.Close()
	tlsCfg := srv.Client().Transport.(*http.Transport).TLSClientConfig
	c := NewClient(5*time.Second, tlsCfg)
	ctx := context.Background()
	d := Delivery{URL: srv.URL + "/hook", Body: []byte(`{"id":"e1"}`), EventID: "e1", EventType: "sales.invoice.posted", Attempt: 1,
		Secrets: [][]byte{[]byte("s3cret")}}

	// Without the test hole: refused by the URL check, and by the dialer even when the check is skipped.
	if r := Send(ctx, c, d, time.Now()); r.OK() || !errors.Is(r.Err, ErrUnsafeURL) {
		t.Fatalf("loopback delivery: %+v", r)
	}
	if _, err := c.Post(srv.URL+"/hook", "application/json", strings.NewReader("{}")); err == nil || !strings.Contains(err.Error(), "private or reserved") {
		t.Fatalf("direct dial to loopback: %v", err)
	}

	AllowForTest(t, netip.MustParsePrefix("127.0.0.1/32"))
	now := time.Now()
	r := Send(ctx, c, d, now)
	if !r.OK() || r.StatusCode != http.StatusAccepted || r.Response != "thanks" {
		t.Fatalf("delivery: %+v", r)
	}
	if err := Verify(got.Get(HeaderSignature), gotBody, []byte("s3cret"), now, DefaultTolerance); err != nil {
		t.Fatalf("receiver could not verify: %v (%s)", err, got.Get(HeaderSignature))
	}
	if got.Get(HeaderEventID) != "e1" || got.Get(HeaderEventType) != "sales.invoice.posted" || got.Get(HeaderAttempt) != "1" ||
		got.Get("Content-Type") != "application/json" {
		t.Fatalf("headers %v", got)
	}

	// Redirects are not followed: the 302 is the answer, and it is a failure.
	d.URL = srv.URL + "/moved"
	if r := Send(ctx, c, d, now); r.OK() || r.StatusCode != http.StatusFound {
		t.Fatalf("redirect: %+v", r)
	}
}
