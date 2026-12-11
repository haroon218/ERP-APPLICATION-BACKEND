// Package mailer sends e-mail. Callers depend on the Mailer interface; the process picks the
// implementation at start-up (FromEnv): SMTP when ERP_SMTP_ADDR is set, otherwise the development
// Log mailer, which only logs and keeps the messages in memory.
//
// Business code does not call a Mailer inside a business transaction. It queues the message
// (notify.QueueMail, core.mail_queue) in the transaction, and the worker's mail job sends the queue.
package mailer

import (
	"context"
	"errors"
	"log/slog"
	"net/mail"
	"os"
	"strings"
	"sync"
)

// Attachment is a file sent with a message.
type Attachment struct {
	Name        string
	ContentType string
	Data        []byte
}

// Message is one e-mail. Text is required; HTML is optional (sent as multipart/alternative).
type Message struct {
	From        string // empty uses the mailer's default sender
	To          []string
	Subject     string
	Text        string
	HTML        string
	Attachments []Attachment
}

// Mailer sends messages.
type Mailer interface {
	Send(ctx context.Context, m Message) error
}

// ErrInvalid is returned for a message that can never be sent (no or malformed recipient, header
// injection). The mail job marks such a message failed instead of retrying it.
var ErrInvalid = errors.New("mailer: invalid message")

// Validate checks the addresses and the subject of a message.
func Validate(m Message) error {
	if len(m.To) == 0 {
		return errors.Join(ErrInvalid, errors.New("no recipient"))
	}
	for _, to := range m.To {
		if _, err := mail.ParseAddress(to); err != nil || strings.ContainsAny(to, "\r\n") {
			return errors.Join(ErrInvalid, errors.New("bad recipient "+to))
		}
	}
	if m.From != "" {
		if _, err := mail.ParseAddress(m.From); err != nil || strings.ContainsAny(m.From, "\r\n") {
			return errors.Join(ErrInvalid, errors.New("bad sender "+m.From))
		}
	}
	if strings.ContainsAny(m.Subject, "\r\n") {
		return errors.Join(ErrInvalid, errors.New("line break in the subject"))
	}
	return nil
}

// Log is the development mailer: it logs each message and keeps it in Sent. It never fails a valid
// message.
type Log struct {
	Log  *slog.Logger
	mu   sync.Mutex
	sent []Message
}

// Send records the message.
func (l *Log) Send(ctx context.Context, m Message) error {
	if err := Validate(m); err != nil {
		return err
	}
	l.mu.Lock()
	l.sent = append(l.sent, m)
	l.mu.Unlock()
	log := l.Log
	if log == nil {
		log = slog.Default()
	}
	names := make([]string, len(m.Attachments))
	for i, a := range m.Attachments {
		names[i] = a.Name
	}
	log.InfoContext(ctx, "mail (dev mailer, not sent)", "to", strings.Join(m.To, ","), "subject", m.Subject, "attachments", names)
	return nil
}

// Sent returns a copy of the messages sent so far.
func (l *Log) Sent() []Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return append([]Message(nil), l.sent...)
}

// FromEnv returns the SMTP mailer when ERP_SMTP_ADDR (host:port) is set, else the Log mailer.
//
//	ERP_SMTP_ADDR      smtp.example.com:587
//	ERP_SMTP_USER      user name for PLAIN auth (optional)
//	ERP_SMTP_PASSWORD  password for PLAIN auth
//	ERP_MAIL_FROM      default sender, e.g. "ERP <no-reply@example.com>" (default no-reply@localhost)
//	ERP_SMTP_TLS       "implicit" for port 465 TLS; otherwise STARTTLS is used when offered
func FromEnv(log *slog.Logger) Mailer {
	from := os.Getenv("ERP_MAIL_FROM")
	if from == "" {
		from = "no-reply@localhost"
	}
	addr := os.Getenv("ERP_SMTP_ADDR")
	if addr == "" {
		return &Log{Log: log}
	}
	return &SMTP{
		Addr:        addr,
		Username:    os.Getenv("ERP_SMTP_USER"),
		Password:    os.Getenv("ERP_SMTP_PASSWORD"),
		From:        from,
		ImplicitTLS: strings.EqualFold(os.Getenv("ERP_SMTP_TLS"), "implicit"),
	}
}
