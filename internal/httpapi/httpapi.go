// Package httpapi stands between the network and the handlers. It checks who may call each
// route, and applies the limits that let a small process survive a burst: a bounded body, a
// deadline, and a cap on the requests worked on at once.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"

	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/web"
)

const (
	maxBody        = 64 << 10
	requestTimeout = 5 * time.Second
	// queueWait is how long a request may wait for a slot. Refusing quickly keeps the
	// requests already admitted fast; a longer queue would make all of them time out.
	queueWait = 250 * time.Millisecond
)

// Route is one endpoint. Pattern follows http.ServeMux, method included. Paths under /v1/
// answer in JSON, the others with pages.
type Route struct {
	Pattern string
	Access  Access
	Handler http.HandlerFunc
	// Timeout replaces the usual 5 seconds. Such a request keeps one of the slots all along.
	Timeout time.Duration
}

// Config is what the HTTP layer needs.
type Config struct {
	Routes []Route
	// MaxInFlight caps the requests that run together. Twice as many may wait.
	MaxInFlight int
	Metrics     prometheus.Registerer
	Sessions    Authenticator
	Limits      Limiter
	// SessionCookie is the name of the cookie that holds the token.
	SessionCookie string
	// ProxyHops is how many trusted proxies append to X-Forwarded-For.
	ProxyHops int
}

// New returns the public handler. It refuses a route whose access is missing or unenforceable.
func New(cfg Config) (http.Handler, error) {
	s := &server{
		mux:   http.NewServeMux(),
		slots: make(chan struct{}, cfg.MaxInFlight),
		queue: make(chan struct{}, 2*cfg.MaxInFlight),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Time from the complete request to the end of the response, by route and status.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"route", "status"}),
		sessions:      cfg.Sessions,
		limits:        cfg.Limits,
		sessionCookie: cfg.SessionCookie,
		proxyHops:     cfg.ProxyHops,
	}
	cfg.Metrics.MustRegister(s.latency)
	s.mux.Handle("GET "+web.Stylesheet.Path, web.Stylesheet)
	for _, r := range cfg.Routes {
		inCompany := strings.Contains(r.Pattern, "/{company}")
		if r.Access <= undeclared || r.Access > Owner || inCompany != (r.Access >= Member) {
			return nil, fmt.Errorf("route %q: its access does not match its path", r.Pattern)
		}
		s.mux.HandleFunc(r.Pattern, s.guard(r))
	}
	return s, nil
}

type server struct {
	mux           *http.ServeMux
	slots, queue  chan struct{}
	latency       *prometheus.HistogramVec
	crossOrigin   http.CrossOriginProtection
	sessions      Authenticator
	limits        Limiter
	sessionCookie string
	proxyHops     int
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// Cookies travel with requests that other sites cause, so those are refused here, once
	// for every route that changes something.
	if err := s.crossOrigin.Check(r); err != nil {
		WriteError(w, r, http.StatusForbidden, "cross_origin", "This request came from another site.")
		return
	}
	// The body is read before a slot is taken, so a slow upload cannot hold one.
	if !readBody(w, r) {
		return
	}
	r = r.WithContext(context.WithValue(r.Context(), addressKey{}, resolveAddress(r, s.proxyHops)))

	start := time.Now()
	rec := &recorder{ResponseWriter: w}
	defer func() {
		p := recover()
		if p != nil && p != http.ErrAbortHandler {
			slog.Error("panic in handler", "route", r.Pattern, "panic", p, "stack", string(debug.Stack()))
			if rec.status == 0 {
				WriteError(rec, r, http.StatusInternalServerError, "internal", "Internal error.")
			}
		}
		// r.Pattern is set by the mux. The raw path never becomes a label: clients choose it.
		route := r.Pattern
		if route == "" {
			route = "none"
		}
		s.latency.WithLabelValues(route, strconv.Itoa(rec.status)).Observe(time.Since(start).Seconds())
		if p == http.ErrAbortHandler {
			panic(p) // the server breaks the connection
		}
	}()

	if !s.acquire(r.Context()) {
		rec.Header().Set("Retry-After", "1")
		WriteError(rec, r, http.StatusServiceUnavailable, "overloaded", "Too many requests in progress. Retry shortly.")
		return
	}
	defer func() { <-s.slots }()
	s.mux.ServeHTTP(rec, r)
}

func (s *server) acquire(ctx context.Context) bool {
	select {
	case s.slots <- struct{}{}:
		return true
	default:
	}
	select {
	case s.queue <- struct{}{}:
		defer func() { <-s.queue }()
	default:
		return false
	}
	timer := time.NewTimer(queueWait)
	defer timer.Stop()
	select {
	case s.slots <- struct{}{}:
		return true
	case <-timer.C:
	case <-ctx.Done():
	}
	return false
}

func readBody(w http.ResponseWriter, r *http.Request) bool {
	if r.Body == nil || r.Body == http.NoBody {
		return true
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBody))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			WriteError(w, r, http.StatusRequestEntityTooLarge, "body_too_large", "The body exceeds 64 KiB.")
		} else {
			WriteError(w, r, http.StatusBadRequest, "body_unreadable", "The body could not be read.")
		}
		return false
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	return true
}

type recorder struct {
	http.ResponseWriter
	status int
}

func (r *recorder) WriteHeader(status int) {
	if r.status == 0 {
		r.status = status
	}
	r.ResponseWriter.WriteHeader(status)
}

func (r *recorder) Write(b []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	return r.ResponseWriter.Write(b)
}

// Unwrap lets http.ResponseController reach the connection.
func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// DecodeJSON reads one JSON object with no unknown fields.
func DecodeJSON(r *http.Request, into any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(into); err != nil {
		return err
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return errors.New("trailing data after the JSON object")
	}
	return nil
}

// WriteJSON answers with v.
func WriteJSON(w http.ResponseWriter, status int, v any) {
	body, err := json.Marshal(v)
	if err != nil {
		slog.Error("encode response", "error", err)
		status, body = http.StatusInternalServerError, []byte(`{"error":{"code":"internal","message":"Internal error."}}`)
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError answers with a page, or on the API with a stable code and the same sentence.
func WriteError(w http.ResponseWriter, r *http.Request, status int, code, message string) {
	if !isAPI(r) {
		web.Error(w, r, status, message)
		return
	}
	type detail struct {
		Code    string `json:"code"`
		Message string `json:"message"`
	}
	WriteJSON(w, status, map[string]detail{"error": {code, message}})
}

// Fail logs err and answers without its text. A deadline or a cancelled request is a 503,
// because the client may retry it.
func Fail(w http.ResponseWriter, r *http.Request, err error) {
	slog.Error("request failed", "route", r.Pattern, "error", err)
	if errors.Is(err, limit.ErrUnavailable) {
		w.Header().Set("Retry-After", "5")
		WriteError(w, r, http.StatusServiceUnavailable, "unavailable", "This is not available right now. Try again in a minute.")
		return
	}
	if r.Context().Err() != nil {
		w.Header().Set("Retry-After", "1")
		WriteError(w, r, http.StatusServiceUnavailable, "timeout", "The request took too long. Retry shortly.")
		return
	}
	WriteError(w, r, http.StatusInternalServerError, "internal", "Internal error.")
}
