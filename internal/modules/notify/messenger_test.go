package notify

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// fakeCloudAPI imitates POST /{phone-number-id}/messages of the WhatsApp Cloud API.
type fakeCloudAPI struct {
	mu       sync.Mutex
	requests []map[string]any
	paths    []string
	auth     []string
	status   int
	answer   string
}

func (f *fakeCloudAPI) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m map[string]any
	_ = json.Unmarshal(body, &m)
	f.mu.Lock()
	f.requests = append(f.requests, m)
	f.paths = append(f.paths, r.Method+" "+r.URL.Path)
	f.auth = append(f.auth, r.Header.Get("Authorization"))
	status, answer := f.status, f.answer
	f.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	if status == 0 {
		status = http.StatusOK
	}
	w.WriteHeader(status)
	if answer == "" {
		answer = `{"messaging_product":"whatsapp","contacts":[{"input":"923001234567","wa_id":"923001234567"}],"messages":[{"id":"wamid.HBgM"}]}`
	}
	_, _ = io.WriteString(w, answer)
}

func TestWhatsAppCloudMessenger(t *testing.T) {
	api := &fakeCloudAPI{}
	srv := httptest.NewServer(api)
	defer srv.Close()
	var m Messenger = &WhatsAppCloud{BaseURL: srv.URL + "/v21.0", PhoneNumberID: "1098765", Token: "tok-123", Client: srv.Client()}
	ctx := context.Background()

	// Free-form text.
	sent, err := m.Send(ctx, Message{To: "+92 300-1234567", Text: "Invoice SI-0001 is ready."})
	if err != nil || sent.ID != "wamid.HBgM" {
		t.Fatalf("text: %+v, %v", sent, err)
	}
	if api.paths[0] != "POST /v21.0/1098765/messages" || api.auth[0] != "Bearer tok-123" {
		t.Fatalf("request line %q, auth %q", api.paths[0], api.auth[0])
	}
	got := api.requests[0]
	if got["messaging_product"] != "whatsapp" || got["to"] != "923001234567" || got["type"] != "text" ||
		got["text"].(map[string]any)["body"] != "Invoice SI-0001 is ready." {
		t.Fatalf("text body: %v", got)
	}

	// Template with body parameters, default language.
	if _, err := m.Send(ctx, Message{To: "+923001234567", Template: "invoice_ready", Params: []string{"SI-0001", "1,250.00"}}); err != nil {
		t.Fatal(err)
	}
	tpl := api.requests[1]["template"].(map[string]any)
	if api.requests[1]["type"] != "template" || tpl["name"] != "invoice_ready" || tpl["language"].(map[string]any)["code"] != "en" {
		t.Fatalf("template body: %v", api.requests[1])
	}
	params := tpl["components"].([]any)[0].(map[string]any)["parameters"].([]any)
	if len(params) != 2 || params[1].(map[string]any)["text"] != "1,250.00" {
		t.Fatalf("template parameters: %v", params)
	}

	// Invalid messages never reach the API.
	for _, bad := range []Message{{To: "0300 1234567", Text: "x"}, {To: "+92abc", Text: "x"}, {To: "+923001234567"}} {
		if _, err := m.Send(ctx, bad); !errors.Is(err, ErrInvalidMessage) {
			t.Fatalf("%+v: error %v, want ErrInvalidMessage", bad, err)
		}
	}
	if len(api.requests) != 2 {
		t.Fatalf("%d requests, want 2", len(api.requests))
	}

	// API errors: a permanent one (bad token) and a temporary one (rate limit).
	api.status, api.answer = http.StatusUnauthorized, `{"error":{"message":"Invalid OAuth access token.","type":"OAuthException","code":190}}`
	_, err = m.Send(ctx, Message{To: "+923001234567", Text: "x"})
	var we *WhatsAppError
	if !errors.As(err, &we) || we.Code != 190 || we.Status != 401 || we.Temporary {
		t.Fatalf("auth error: %v", err)
	}
	api.status, api.answer = http.StatusTooManyRequests, `{"error":{"message":"Rate limit hit","code":130429}}`
	if _, err = m.Send(ctx, Message{To: "+923001234567", Text: "x"}); !errors.As(err, &we) || !we.Temporary {
		t.Fatalf("rate limit: %v", err)
	}
}

func TestMessengerFromEnv(t *testing.T) {
	t.Setenv("ERP_WHATSAPP", "")
	m, err := MessengerFromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := m.Send(context.Background(), Message{To: "+923001234567", Text: "x"}); !errors.Is(err, ErrMessengerDisabled) {
		t.Fatalf("default messenger: %v, want disabled", err)
	}

	t.Setenv("ERP_WHATSAPP", "cloud")
	if _, err := MessengerFromEnv(nil); err == nil {
		t.Fatal("cloud without a token was accepted")
	}
	t.Setenv("ERP_WHATSAPP_TOKEN", "tok")
	t.Setenv("ERP_WHATSAPP_PHONE_NUMBER_ID", "1098765")
	t.Setenv("ERP_WHATSAPP_API_URL", "http://graph.example")
	if _, err := MessengerFromEnv(nil); err == nil {
		t.Fatal("a plain-http API URL was accepted")
	}
	t.Setenv("ERP_WHATSAPP_API_URL", "")
	m, err = MessengerFromEnv(nil)
	if err != nil {
		t.Fatal(err)
	}
	if w, ok := m.(*WhatsAppCloud); !ok || w.PhoneNumberID != "1098765" || w.Token != "tok" {
		t.Fatalf("messenger %T %+v", m, m)
	}
	t.Setenv("ERP_WHATSAPP", "sms")
	if _, err := MessengerFromEnv(nil); err == nil {
		t.Fatal("unknown ERP_WHATSAPP value was accepted")
	}
}
