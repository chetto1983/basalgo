package httpapi

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/testutil"
)

func newServer(t *testing.T, inFlight int, metrics prometheus.Registerer, routes ...Route) http.Handler {
	t.Helper()
	h, err := New(Config{Routes: routes, MaxInFlight: inFlight, Metrics: metrics,
		Sessions: people{}, Limits: &limits{}, SessionCookie: "session"})
	if err != nil {
		t.Fatal(err)
	}
	return h
}

func do(h http.Handler, method, path, body string) *httptest.ResponseRecorder {
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(method, path, strings.NewReader(body)))
	return rec
}

func TestFullProcessRefusesInsteadOfQueueingForever(t *testing.T) {
	release := make(chan struct{})
	entered := make(chan struct{})
	h := newServer(t, 1, prometheus.NewRegistry(), Route{Pattern: "GET /slow", Access: Public, Handler: func(w http.ResponseWriter, _ *http.Request) {
		entered <- struct{}{}
		<-release
		w.WriteHeader(http.StatusNoContent)
	}})

	first := make(chan int)
	go func() { first <- do(h, "GET", "/slow", "").Code }()
	<-entered

	start := time.Now()
	rec := do(h, "GET", "/slow", "")
	if rec.Code != http.StatusServiceUnavailable || rec.Header().Get("Retry-After") == "" {
		t.Fatalf("second request = %d, Retry-After %q", rec.Code, rec.Header().Get("Retry-After"))
	}
	if waited := time.Since(start); waited < queueWait || waited > 4*queueWait {
		t.Errorf("refused after %s, want about %s", waited, queueWait)
	}
	close(release)
	if code := <-first; code != http.StatusNoContent {
		t.Fatalf("admitted request = %d", code)
	}
	// The slot came back.
	go func() { <-entered }()
	if code := do(h, "GET", "/slow", "").Code; code != http.StatusNoContent {
		t.Fatalf("request after release = %d", code)
	}
}

func TestSlowUploadHoldsNoSlot(t *testing.T) {
	h := newServer(t, 1, prometheus.NewRegistry(), Route{Pattern: "POST /x", Access: Public, Handler: func(w http.ResponseWriter, _ *http.Request) {}})
	body, upload := io.Pipe()
	slow := make(chan int)
	go func() {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest("POST", "/x", body))
		slow <- rec.Code
	}()
	if _, err := upload.Write([]byte("{")); err != nil {
		t.Fatal(err)
	}
	if code := do(h, "POST", "/x", "").Code; code != http.StatusOK {
		t.Fatalf("request during a slow upload = %d", code)
	}
	_ = upload.Close()
	if code := <-slow; code != http.StatusOK {
		t.Fatalf("slow upload = %d", code)
	}
}

func TestPanicAnswers500AndReleasesTheSlot(t *testing.T) {
	registry := prometheus.NewRegistry()
	h := newServer(t, 1, registry, Route{Pattern: "GET /panic", Access: Public, Handler: func(http.ResponseWriter, *http.Request) { panic("boom") }})
	for range 2 {
		rec := do(h, "GET", "/panic", "")
		if rec.Code != http.StatusInternalServerError || strings.Contains(rec.Body.String(), "boom") {
			t.Fatalf("panic = %d %s", rec.Code, rec.Body)
		}
	}
	if n, err := testutil.GatherAndCount(registry, "http_request_duration_seconds"); err != nil || n != 1 {
		t.Fatalf("series = %d, %v", n, err)
	}
}

func TestUnknownPathsShareOneSeries(t *testing.T) {
	registry := prometheus.NewRegistry()
	h := newServer(t, 1, registry)
	do(h, "GET", "/a", "")
	do(h, "GET", "/b", "")
	if n, err := testutil.GatherAndCount(registry, "http_request_duration_seconds"); err != nil || n != 1 {
		t.Fatalf("series = %d, %v: a client could grow memory by inventing paths", n, err)
	}
}

func TestBodyLimit(t *testing.T) {
	h := newServer(t, 1, prometheus.NewRegistry(), Route{Pattern: "POST /x", Access: Public, Handler: func(http.ResponseWriter, *http.Request) {}})
	if code := do(h, "POST", "/x", strings.Repeat("a", maxBody)).Code; code != http.StatusOK {
		t.Errorf("body at the limit = %d", code)
	}
	if code := do(h, "POST", "/x", strings.Repeat("a", maxBody+1)).Code; code != http.StatusRequestEntityTooLarge {
		t.Errorf("body past the limit = %d", code)
	}
}

func TestDecodeJSONIsStrict(t *testing.T) {
	for body, ok := range map[string]bool{
		`{"a":1}`: true, `{"a":1,"b":2}`: false, `{"a":1}{"a":2}`: false, ``: false, `{"a":"x"}`: false,
	} {
		var v struct{ A int }
		err := DecodeJSON(httptest.NewRequest("POST", "/", strings.NewReader(body)), &v)
		if (err == nil) != ok {
			t.Errorf("DecodeJSON(%q) = %v, want ok=%t", body, err, ok)
		}
	}
}
