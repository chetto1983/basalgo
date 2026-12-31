// Package httpapi wraps the public routes in the limits that let a small process survive a
// burst: a bounded body, a deadline, and a cap on the requests worked on at once.
package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	maxBody        = 64 << 10
	requestTimeout = 5 * time.Second
	// queueWait is how long a request may wait for a slot. Refusing quickly keeps the
	// requests already admitted fast; a longer queue would make all of them time out.
	queueWait = 250 * time.Millisecond
)

// Route is one public endpoint. Pattern follows http.ServeMux, method included.
type Route struct {
	Pattern string
	Handler http.HandlerFunc
}

// New returns the public handler. maxInFlight caps the requests that run together; twice as
// many may wait.
func New(routes []Route, maxInFlight int, metrics prometheus.Registerer) http.Handler {
	s := &server{
		mux:   http.NewServeMux(),
		slots: make(chan struct{}, maxInFlight),
		queue: make(chan struct{}, 2*maxInFlight),
		latency: prometheus.NewHistogramVec(prometheus.HistogramOpts{
			Name:    "http_request_duration_seconds",
			Help:    "Time from the complete request to the end of the response, by route and status.",
			Buckets: []float64{.001, .0025, .005, .01, .025, .05, .1, .25, .5, 1, 2.5, 5},
		}, []string{"route", "status"}),
	}
	metrics.MustRegister(s.latency)
	for _, r := range routes {
		s.mux.HandleFunc(r.Pattern, r.Handler)
	}
	return s
}

type server struct {
	mux          *http.ServeMux
	slots, queue chan struct{}
	latency      *prometheus.HistogramVec
}

func (s *server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	// The body is read before a slot is taken, so a slow upload cannot hold one.
	if !readBody(w, r) {
		return
	}
	ctx, cancel := context.WithTimeout(r.Context(), requestTimeout)
	defer cancel()
	r = r.WithContext(ctx)

	start := time.Now()
	rec := &recorder{ResponseWriter: w}
	defer func() {
		if p := recover(); p != nil {
			slog.Error("panic in handler", "route", r.Pattern, "panic", p, "stack", string(debug.Stack()))
			if rec.status == 0 {
				WriteError(rec, http.StatusInternalServerError, "internal", "Internal error.")
			}
		}
		// r.Pattern is set by the mux. The raw path never becomes a label: clients choose it.
		route := r.Pattern
		if route == "" {
			route = "none"
		}
		s.latency.WithLabelValues(route, strconv.Itoa(rec.status)).Observe(time.Since(start).Seconds())
	}()

	if !s.acquire(ctx) {
		rec.Header().Set("Retry-After", "1")
		WriteError(rec, http.StatusServiceUnavailable, "overloaded", "Too many requests in progress. Retry shortly.")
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
			WriteError(w, http.StatusRequestEntityTooLarge, "body_too_large", "The body exceeds 64 KiB.")
		} else {
			WriteError(w, http.StatusBadRequest, "body_unreadable", "The body could not be read.")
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
	w.WriteHeader(status)
	_, _ = w.Write(body)
}

// WriteError answers with a stable machine code and a sentence for people.
func WriteError(w http.ResponseWriter, status int, code, message string) {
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
	if r.Context().Err() != nil {
		w.Header().Set("Retry-After", "1")
		WriteError(w, http.StatusServiceUnavailable, "timeout", "The request took too long. Retry shortly.")
		return
	}
	WriteError(w, http.StatusInternalServerError, "internal", "Internal error.")
}
