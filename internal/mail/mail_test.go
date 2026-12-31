package mail

import (
	"bytes"
	"strings"
	"testing"
)

func TestNewRefusesUnsafeOrMistypedServers(t *testing.T) {
	for url, ok := range map[string]bool{
		"smtps://u:p@mail.example":            true,
		"smtp://u:p@mail.example:587":         true,
		"smtp://mailpit:1025?tls=none":        true,
		"smtp://u:p@mail.example?tls=none":    false, // would send the password in clear
		"smtps://u:p@mail.example?tls=none":   false,
		"http://mail.example":                 false,
		"mail.example:587":                    false,
		"smtp://u:p@mail.example:587extra/??": false,
	} {
		_, err := New(url, "Basalgo <no-reply@example.com>")
		if (err == nil) != ok {
			t.Errorf("New(%s) = %v", url, err)
		}
		if err != nil && strings.Contains(err.Error(), "u:p@") {
			t.Errorf("error leaks the credentials: %v", err)
		}
	}
	if _, err := New("smtps://mail.example", "not an address"); err == nil {
		t.Error("invalid sender accepted")
	}
}

func TestSubjectCannotAddHeaders(t *testing.T) {
	s, err := New("smtps://mail.example", "no-reply@example.com")
	if err != nil {
		t.Fatal(err)
	}
	msg, err := s.build(Message{To: "a@example.com", Subject: "Join X\r\nBcc: victim@example.com", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if _, err := msg.WriteTo(&out); err != nil {
		t.Fatal(err)
	}
	if strings.Contains(out.String(), "\nBcc:") {
		t.Fatalf("header injected:\n%s", out.String())
	}
}
