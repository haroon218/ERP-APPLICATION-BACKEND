package notify

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strings"
	"time"
)

// Messenger sends short messages to a phone (WhatsApp Business). Like a mailer.Mailer it is called
// outside business transactions; the process picks the implementation at start-up (MessengerFromEnv).
type Messenger interface {
	Send(ctx context.Context, m Message) (SentMessage, error)
}

// Message is one message to one phone number. Give Text for a free-form message (allowed inside the
// 24-hour customer-service window), or Template for a pre-approved template message (needed to start
// a conversation). Params fill the template body's {{1}}, {{2}} … in order.
type Message struct {
	To       string // E.164, e.g. +923001234567 (spaces, dashes and brackets are ignored)
	Text     string
	Template string
	Language string // template language code, default "en"
	Params   []string
}

// SentMessage is the provider's id of a sent message.
type SentMessage struct {
	ID string `json:"id"`
}

// ErrMessengerDisabled is returned by the messenger used when WhatsApp is not configured.
var ErrMessengerDisabled = errors.New("notify: WhatsApp messaging is not configured")

// ErrInvalidMessage marks a message that can never be sent (bad number, empty text). Do not retry it.
var ErrInvalidMessage = errors.New("notify: invalid message")

// NormalizePhone returns the digits of an E.164 number ("+92 300-1234567" -> "923001234567").
func NormalizePhone(s string) (string, error) {
	s = strings.TrimSpace(s)
	var b strings.Builder
	for i, r := range s {
		switch {
		case r >= '0' && r <= '9':
			b.WriteRune(r)
		case r == '+' && i == 0, r == ' ', r == '-', r == '(', r == ')', r == '.':
		default:
			return "", fmt.Errorf("%w: %q is not a phone number", ErrInvalidMessage, s)
		}
	}
	d := b.String()
	if len(d) < 8 || len(d) > 15 || d[0] == '0' {
		return "", fmt.Errorf("%w: %q is not an international phone number", ErrInvalidMessage, s)
	}
	return d, nil
}

// DisabledMessenger refuses every message. It is the default: nothing leaves the process until
// WhatsApp is configured.
type DisabledMessenger struct{}

// Send always fails with ErrMessengerDisabled.
func (DisabledMessenger) Send(context.Context, Message) (SentMessage, error) {
	return SentMessage{}, ErrMessengerDisabled
}

// WhatsAppCloud sends through the WhatsApp Business Cloud API:
//
//	POST {BaseURL}/{PhoneNumberID}/messages
//	Authorization: Bearer {Token}
//	{"messaging_product": "whatsapp", "to": "<digits>", "type": "text", "text": {"body": "…"}}
//
// or, for a template, "type": "template" with {"name", "language": {"code"}, "components"}.
type WhatsAppCloud struct {
	BaseURL       string // default https://graph.facebook.com/v21.0
	PhoneNumberID string
	Token         string
	Client        *http.Client // default: 15-second timeout, no redirects
}

// DefaultWhatsAppBaseURL is the Graph API version the messenger is written against.
const DefaultWhatsAppBaseURL = "https://graph.facebook.com/v21.0"

type waText struct {
	Body       string `json:"body"`
	PreviewURL bool   `json:"preview_url"`
}

type waParam struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type waComponent struct {
	Type       string    `json:"type"`
	Parameters []waParam `json:"parameters"`
}

type waTemplate struct {
	Name       string            `json:"name"`
	Language   map[string]string `json:"language"`
	Components []waComponent     `json:"components,omitempty"`
}

type waRequest struct {
	MessagingProduct string      `json:"messaging_product"`
	RecipientType    string      `json:"recipient_type"`
	To               string      `json:"to"`
	Type             string      `json:"type"`
	Text             *waText     `json:"text,omitempty"`
	Template         *waTemplate `json:"template,omitempty"`
}

type waResponse struct {
	Messages []struct {
		ID string `json:"id"`
	} `json:"messages"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
		Code    int    `json:"code"`
	} `json:"error"`
}

// WhatsAppError is an error answer of the Cloud API. Temporary reports whether a retry may succeed
// (rate limits and server errors).
type WhatsAppError struct {
	Status    int
	Code      int
	Message   string
	Temporary bool
}

func (e *WhatsAppError) Error() string {
	return fmt.Sprintf("whatsapp: HTTP %d, code %d: %s", e.Status, e.Code, e.Message)
}

func (w *WhatsAppCloud) request(m Message) (waRequest, error) {
	to, err := NormalizePhone(m.To)
	if err != nil {
		return waRequest{}, err
	}
	req := waRequest{MessagingProduct: "whatsapp", RecipientType: "individual", To: to}
	switch {
	case m.Template != "":
		lang := m.Language
		if lang == "" {
			lang = "en"
		}
		t := &waTemplate{Name: m.Template, Language: map[string]string{"code": lang}}
		if len(m.Params) > 0 {
			c := waComponent{Type: "body"}
			for _, p := range m.Params {
				c.Parameters = append(c.Parameters, waParam{Type: "text", Text: p})
			}
			t.Components = []waComponent{c}
		}
		req.Type, req.Template = "template", t
	case strings.TrimSpace(m.Text) != "":
		if len(m.Text) > 4096 {
			return waRequest{}, fmt.Errorf("%w: text longer than 4096 characters", ErrInvalidMessage)
		}
		req.Type, req.Text = "text", &waText{Body: m.Text}
	default:
		return waRequest{}, fmt.Errorf("%w: neither text nor template", ErrInvalidMessage)
	}
	return req, nil
}

// Send posts the message and returns the provider's message id (wamid…).
func (w *WhatsAppCloud) Send(ctx context.Context, m Message) (SentMessage, error) {
	body, err := w.request(m)
	if err != nil {
		return SentMessage{}, err
	}
	raw, err := json.Marshal(body)
	if err != nil {
		return SentMessage{}, err
	}
	base := strings.TrimRight(w.BaseURL, "/")
	if base == "" {
		base = DefaultWhatsAppBaseURL
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+"/"+w.PhoneNumberID+"/messages", bytes.NewReader(raw))
	if err != nil {
		return SentMessage{}, err
	}
	req.Header.Set("Authorization", "Bearer "+w.Token)
	req.Header.Set("Content-Type", "application/json")
	client := w.Client
	if client == nil {
		client = &http.Client{Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	}
	res, err := client.Do(req)
	if err != nil {
		return SentMessage{}, fmt.Errorf("whatsapp: %w", err)
	}
	defer res.Body.Close()
	data, err := io.ReadAll(io.LimitReader(res.Body, 64<<10))
	if err != nil {
		return SentMessage{}, fmt.Errorf("whatsapp: read answer: %w", err)
	}
	var out waResponse
	_ = json.Unmarshal(data, &out)
	if res.StatusCode/100 != 2 {
		e := &WhatsAppError{Status: res.StatusCode, Temporary: res.StatusCode == http.StatusTooManyRequests || res.StatusCode >= 500}
		if out.Error != nil {
			e.Code, e.Message = out.Error.Code, out.Error.Message
		} else {
			e.Message = http.StatusText(res.StatusCode)
		}
		return SentMessage{}, e
	}
	if len(out.Messages) == 0 || out.Messages[0].ID == "" {
		return SentMessage{}, errors.New("whatsapp: the answer has no message id")
	}
	return SentMessage{ID: out.Messages[0].ID}, nil
}

// MessengerFromEnv returns the WhatsApp Cloud API messenger when ERP_WHATSAPP=cloud, else the
// disabled messenger (the default).
//
//	ERP_WHATSAPP                  off (default) | cloud
//	ERP_WHATSAPP_TOKEN            permanent access token of the WhatsApp Business system user
//	ERP_WHATSAPP_PHONE_NUMBER_ID  the sender's phone number id
//	ERP_WHATSAPP_API_URL          default https://graph.facebook.com/v21.0
func MessengerFromEnv(log *slog.Logger) (Messenger, error) {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("ERP_WHATSAPP"))) {
	case "", "off", "false", "0", "no":
		return DisabledMessenger{}, nil
	case "cloud", "on":
	default:
		return nil, fmt.Errorf("ERP_WHATSAPP=%q must be off or cloud", os.Getenv("ERP_WHATSAPP"))
	}
	w := &WhatsAppCloud{
		BaseURL:       os.Getenv("ERP_WHATSAPP_API_URL"),
		PhoneNumberID: strings.TrimSpace(os.Getenv("ERP_WHATSAPP_PHONE_NUMBER_ID")),
		Token:         strings.TrimSpace(os.Getenv("ERP_WHATSAPP_TOKEN")),
	}
	if w.PhoneNumberID == "" || w.Token == "" {
		return nil, errors.New("ERP_WHATSAPP=cloud needs ERP_WHATSAPP_TOKEN and ERP_WHATSAPP_PHONE_NUMBER_ID")
	}
	if w.BaseURL != "" && !strings.HasPrefix(w.BaseURL, "https://") {
		return nil, errors.New("ERP_WHATSAPP_API_URL must be an https URL")
	}
	if log != nil {
		log.Info("whatsapp messenger enabled", "phone_number_id", w.PhoneNumberID)
	}
	return w, nil
}
