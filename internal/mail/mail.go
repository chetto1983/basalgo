// Package mail sends plain-text email over SMTP. Only jobs use it: a request never waits
// for a mail server.
package mail

import (
	"context"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"time"

	gomail "github.com/wneessen/go-mail"

	"github.com/chetto1983/basalgo/internal/redact"
)

// Message is one email to one person.
type Message struct{ To, Subject, Text string }

// Sender delivers messages through one SMTP server.
type Sender struct {
	from    string
	host    string
	options []gomail.Option
}

// New reads an SMTP URL: smtps://user:pass@host (TLS from the start) or
// smtp://user:pass@host:587 (STARTTLS, required). Plain text is possible only on request,
// with smtp://host:1025?tls=none, and never with a password.
func New(rawURL, from string) (*Sender, error) {
	u, err := url.Parse(rawURL)
	if err != nil {
		return nil, errors.New("smtp url: " + redact.Error(err))
	}
	options := []gomail.Option{gomail.WithTimeout(15 * time.Second)}
	port := 587
	plain := u.Query().Get("tls") == "none"
	switch {
	case u.Scheme == "smtps" && !plain:
		port = 465
		options = append(options, gomail.WithSSL())
	case u.Scheme == "smtp" && plain && u.User == nil:
		options = append(options, gomail.WithTLSPolicy(gomail.NoTLS))
	case u.Scheme == "smtp" && !plain:
		options = append(options, gomail.WithTLSPolicy(gomail.TLSMandatory))
	default:
		return nil, errors.New("smtp url: use smtps://, smtp://, or smtp://host?tls=none without a password")
	}
	if u.Port() != "" {
		if port, err = strconv.Atoi(u.Port()); err != nil {
			return nil, errors.New("smtp url: invalid port")
		}
	}
	options = append(options, gomail.WithPort(port))
	if u.User != nil {
		password, _ := u.User.Password()
		options = append(options, gomail.WithSMTPAuth(gomail.SMTPAuthAutoDiscover),
			gomail.WithUsername(u.User.Username()), gomail.WithPassword(password))
	}
	s := &Sender{from: from, host: u.Hostname(), options: options}
	if _, err := s.build(Message{To: "check@example.com"}); err != nil {
		return nil, fmt.Errorf("mail sender address: %w", err)
	}
	if _, err := gomail.NewClient(s.host, s.options...); err != nil {
		return nil, fmt.Errorf("smtp url: %w", err)
	}
	return s, nil
}

func (s *Sender) build(m Message) (*gomail.Msg, error) {
	msg := gomail.NewMsg()
	if err := msg.From(s.from); err != nil {
		return nil, err
	}
	if err := msg.To(m.To); err != nil {
		return nil, err
	}
	msg.Subject(m.Subject)
	msg.SetDate()
	msg.SetMessageID()
	msg.SetBodyString(gomail.TypeTextPlain, m.Text)
	return msg, nil
}

// Send delivers m, or returns an error for the job to be retried.
func (s *Sender) Send(ctx context.Context, m Message) error {
	msg, err := s.build(m)
	if err != nil {
		return fmt.Errorf("build email: %w", err)
	}
	client, err := gomail.NewClient(s.host, s.options...)
	if err != nil {
		return fmt.Errorf("smtp client: %w", err)
	}
	if err := client.DialAndSendWithContext(ctx, msg); err != nil {
		return fmt.Errorf("send email: %w", err)
	}
	return nil
}
