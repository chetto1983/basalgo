package accounts

import "testing"

func TestParseEmail(t *testing.T) {
	for raw, want := range map[string]string{
		" Anna.Rossi@Example.COM ":              "anna.rossi@example.com",
		"a+b@example.com":                       "a+b@example.com",
		"anna@localhost":                        "",
		"Anna <anna@example.com>":               "",
		"anna@example.com, b@example.com":       "",
		"anna@example.com\r\nBcc: x@example.io": "",
		"":                                      "",
	} {
		if got, ok := parseEmail(raw); ok != (want != "") || ok && got != want {
			t.Errorf("parseEmail(%q) = %q, %t", raw, got, ok)
		}
	}
}

func TestSlugify(t *testing.T) {
	for name, want := range map[string]string{
		"Caffè dell'Angolo S.r.l.": "caffe-dellangolo-srl",
		"  --A & B--  ":            "a-b",
		"日本":                       "company",
		"a very long company name that keeps going and going": "a-very-long-company-name-that-keeps-goin",
	} {
		if got := slugify(name); got != want {
			t.Errorf("slugify(%q) = %q, want %q", name, got, want)
		}
	}
}

func TestDevice(t *testing.T) {
	for agent, want := range map[string]string{
		"Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Safari/537.36 Edg/140.0":     "Edge on Windows",
		"Mozilla/5.0 (iPhone; CPU iPhone OS 26_0 like Mac OS X) AppleWebKit/605.1.15 (KHTML, like Gecko) Version/26.0 Safari/604.1": "Safari on iPhone",
		"Mozilla/5.0 (Linux; Android 16) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/140.0 Mobile Safari/537.36":                  "Chrome on Android",
		"curl/8": "Unknown device",
	} {
		if got := device(agent); got != want {
			t.Errorf("device = %q, want %q", got, want)
		}
	}
}

func TestCookieNames(t *testing.T) {
	if got := SessionCookie("https://app.example.com"); got != "__Host-session" {
		t.Error(got)
	}
	if got := SessionCookie("http://localhost:8080"); got != "session" {
		t.Error(got)
	}
}
