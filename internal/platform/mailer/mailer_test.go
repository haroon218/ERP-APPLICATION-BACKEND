package mailer

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"net"
	"net/mail"
	"strings"
	"testing"
	"time"
)

func TestValidate(t *testing.T) {
	ok := Message{To: []string{"a@example.com", "Ali <ali@example.com>"}, Subject: "Hi", Text: "x"}
	if err := Validate(ok); err != nil {
		t.Fatal(err)
	}
	for _, bad := range []Message{
		{Subject: "no recipient"},
		{To: []string{"not an address"}},
		{To: []string{"a@example.com\r\nBcc: x@example.com"}},
		{To: []string{"a@example.com"}, Subject: "line\r\nBcc: x@example.com"},
		{To: []string{"a@example.com"}, From: "bad"},
	} {
		if err := Validate(bad); !errors.Is(err, ErrInvalid) {
			t.Errorf("%+v accepted (%v)", bad, err)
		}
	}
}

func TestLogMailerKeepsMessages(t *testing.T) {
	l := &Log{}
	if err := l.Send(context.Background(), Message{To: []string{"a@example.com"}, Subject: "One", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	if err := l.Send(context.Background(), Message{Subject: "no recipient"}); err == nil {
		t.Fatal("invalid message accepted")
	}
	if s := l.Sent(); len(s) != 1 || s[0].Subject != "One" {
		t.Fatalf("sent %+v", s)
	}
}

func TestBuildMultipart(t *testing.T) {
	raw, err := Build(Message{From: "erp@example.com", To: []string{"a@example.com"}, Subject: "Stock report – Jan",
		Text: "Hello", HTML: "<p>Hello</p>", Attachments: []Attachment{{Name: "stock.csv", ContentType: "text/csv", Data: []byte("a,b\n1,2\n")}}},
		time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC))
	if err != nil {
		t.Fatal(err)
	}
	msg, err := mail.ReadMessage(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	dec := new(mime.WordDecoder)
	if s, _ := dec.DecodeHeader(msg.Header.Get("Subject")); s != "Stock report – Jan" {
		t.Errorf("subject %q", s)
	}
	_, params, err := mime.ParseMediaType(msg.Header.Get("Content-Type"))
	if err != nil {
		t.Fatal(err)
	}
	mr := multipart.NewReader(msg.Body, params["boundary"])
	var types []string
	var attachment string
	for {
		p, err := mr.NextPart()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		types = append(types, strings.Split(p.Header.Get("Content-Type"), ";")[0])
		if p.FileName() == "stock.csv" {
			b, _ := io.ReadAll(p) // multipart decodes nothing: base64 text
			attachment = string(b)
		}
	}
	if len(types) != 2 || types[0] != "multipart/alternative" || types[1] != "text/csv" {
		t.Fatalf("parts %v", types)
	}
	if !strings.Contains(attachment, "YSxiCjEsMgo=") {
		t.Fatalf("attachment %q", attachment)
	}
}

// TestSMTPSend talks to a minimal fake SMTP server (no TLS, no auth) and checks the envelope.
func TestSMTPSend(t *testing.T) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	got := make(chan []string, 1)
	go func() {
		c, err := ln.Accept()
		if err != nil {
			return
		}
		defer c.Close()
		r := bufio.NewReader(c)
		var lines []string
		reply := func(s string) { _, _ = c.Write([]byte(s + "\r\n")) }
		reply("220 fake ESMTP")
		inData := false
		for {
			l, err := r.ReadString('\n')
			if err != nil {
				break
			}
			l = strings.TrimRight(l, "\r\n")
			if inData {
				if l == "." {
					inData = false
					reply("250 queued")
				}
				continue
			}
			lines = append(lines, l)
			switch {
			case strings.HasPrefix(l, "EHLO"), strings.HasPrefix(l, "HELO"):
				reply("250 fake")
			case l == "DATA":
				inData = true
				reply("354 go")
			case l == "QUIT":
				reply("221 bye")
				got <- lines
				return
			default:
				reply("250 ok")
			}
		}
		got <- lines
	}()
	s := &SMTP{Addr: ln.Addr().String(), From: "ERP <erp@example.com>", Timeout: 5 * time.Second}
	if err := s.Send(context.Background(), Message{To: []string{"Ali <ali@example.com>"}, Subject: "Hi", Text: "x"}); err != nil {
		t.Fatal(err)
	}
	lines := <-got
	joined := strings.Join(lines, "\n")
	if !strings.Contains(joined, "MAIL FROM:<erp@example.com>") || !strings.Contains(joined, "RCPT TO:<ali@example.com>") {
		t.Fatalf("conversation:\n%s", joined)
	}
}
