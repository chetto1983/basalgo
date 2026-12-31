package httpapi

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/limit"
)

// Access says who may call a route. A route that does not declare one stops the start.
type Access int

// From Member on, the pattern must contain {company} and the caller must belong to it.
const (
	undeclared Access = iota
	Public
	SignedIn
	// Operator is for those who run the product. To anyone else the route does not exist.
	Operator
	Member
	Admin
	Owner
)

var needs = map[Access]auth.Role{Member: auth.Member, Admin: auth.Admin, Owner: auth.Owner}

// Authenticator resolves a session token, and the caller's place in the company when slug is
// not empty. It returns nil when the session is not valid, and a nil Tenant when the caller
// is not a member.
type Authenticator interface {
	Authenticate(ctx context.Context, token, slug string) (*auth.Principal, error)
	// AuthenticateKey does the same for the API key of a program.
	AuthenticateKey(ctx context.Context, key, slug string) (*auth.Principal, error)
}

// Limiter counts events. *limit.Limiter is the real one.
type Limiter interface {
	Allow(ctx context.Context, rule limit.Rule, key string) (bool, error)
}

// These stop abuse, not customers. The first is high because an office shares one address.
var (
	perAddress = limit.Rule{Name: "address", Max: 1200, Window: time.Minute}
	perUser    = limit.Rule{Name: "user", Max: 600, Window: time.Minute}
	// For programs. All the keys of a company share it.
	perCompany = limit.Rule{Name: "company", Max: 1200, Window: time.Minute}
)

// guard checks the caller before the handler runs. Each request counts once: for the person
// when the session is valid, otherwise for the address. That is one trip to Redis, not two.
func (s *server) guard(route Route) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		timeout := requestTimeout
		if route.Timeout > 0 {
			timeout = route.Timeout
			// The server's own deadlines are shorter. When the one for reading passes, the
			// server takes the caller for gone, even though it has the whole request.
			conn, until := http.NewResponseController(w), time.Now().Add(timeout)
			if err := errors.Join(conn.SetReadDeadline(until), conn.SetWriteDeadline(until)); err != nil && !errors.Is(err, http.ErrNotSupported) {
				Fail(w, r, err)
				return
			}
		}
		ctx, cancel := context.WithTimeout(r.Context(), timeout)
		defer cancel()
		r = r.WithContext(ctx)
		if route.Access == Public {
			if s.within(w, r, perAddress, ClientAddress(r)) {
				route.Handler(w, r)
			}
			return
		}
		p, err := s.identify(r)
		if err != nil {
			Fail(w, r, err)
			return
		}
		if p == nil {
			s.signInFirst(w, r)
			return
		}
		r2 := r.WithContext(auth.With(r.Context(), p))
		rule, key := perUser, p.UserID
		if p.KeyID != "" {
			if rule, key = perCompany, p.KeyID; p.Tenant != nil {
				key = p.Tenant.ID
			}
		}
		if !s.within(w, r2, rule, key) {
			return
		}
		if route.Access == Operator && !p.Operator {
			WriteError(w, r2, http.StatusNotFound, "not_found", "This page does not exist.")
			return
		}
		if role := needs[route.Access]; role != "" {
			if p.Tenant == nil {
				// The same answer as for a company that does not exist.
				WriteError(w, r2, http.StatusNotFound, "not_found", "There is no such company, or you are not a member.")
				return
			}
			reads := p.Tenant.Role == auth.Support && route.Access != Owner && strings.HasPrefix(route.Pattern, "GET ")
			if !p.Tenant.Role.Includes(role) && !reads {
				WriteError(w, r2, http.StatusForbidden, "forbidden", "Your role in this company does not allow this.")
				return
			}
		}
		route.Handler(w, r2)
	}
}

// identify returns who is asking, or nil. Programs send a key, which works only on the API
// and only where a company is named.
func (s *server) identify(r *http.Request) (*auth.Principal, error) {
	company := r.PathValue("company")
	if header := r.Header.Get("Authorization"); header != "" && isAPI(r) {
		scheme, key, _ := strings.Cut(header, " ")
		if !strings.EqualFold(scheme, "Bearer") || company == "" {
			return nil, nil
		}
		return s.sessions.AuthenticateKey(r.Context(), strings.TrimSpace(key), company)
	}
	cookie, err := r.Cookie(s.sessionCookie)
	if err != nil {
		return nil, nil
	}
	return s.sessions.Authenticate(r.Context(), cookie.Value, company)
}

// within applies a general limit. When Redis is down it lets the request through: the cap on
// requests in flight still protects the process.
func (s *server) within(w http.ResponseWriter, r *http.Request, rule limit.Rule, key string) bool {
	ok, err := s.limits.Allow(r.Context(), rule, key)
	if ok || errors.Is(err, limit.ErrUnavailable) {
		return true
	}
	TooMany(w, r, rule)
	return false
}

// TooMany refuses a request that went past rule.
func TooMany(w http.ResponseWriter, r *http.Request, rule limit.Rule) {
	slog.Warn("rate limited", "rule", rule.Name, "route", r.Pattern)
	w.Header().Set("Retry-After", "60")
	WriteError(w, r, http.StatusTooManyRequests, "rate_limited", "Too many requests. Wait a little and try again.")
}

func (s *server) signInFirst(w http.ResponseWriter, r *http.Request) {
	if !s.within(w, r, perAddress, ClientAddress(r)) {
		return
	}
	if isAPI(r) {
		WriteError(w, r, http.StatusUnauthorized, "unauthenticated", "Send a valid API key, or sign in first.")
		return
	}
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

func isAPI(r *http.Request) bool { return strings.HasPrefix(r.URL.Path, "/v1/") }

type addressKey struct{}

// ClientAddress returns the caller's address for rate limits. An IPv6 caller controls a
// whole /64, so that is what is counted.
func ClientAddress(r *http.Request) string {
	address, _ := r.Context().Value(addressKey{}).(string)
	return address
}

// resolveAddress trusts exactly hops proxies: each appends the address it saw, so the entry
// that many places from the right is the only one a client cannot invent.
func resolveAddress(r *http.Request, hops int) string {
	raw, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		raw = r.RemoteAddr
	}
	if hops > 0 {
		seen := strings.Split(strings.Join(r.Header.Values("X-Forwarded-For"), ","), ",")
		if len(seen) >= hops {
			if forwarded := strings.TrimSpace(seen[len(seen)-hops]); forwarded != "" {
				raw = forwarded
			}
		}
	}
	address, err := netip.ParseAddr(raw)
	if err != nil {
		return "unknown"
	}
	address = address.Unmap().WithZone("")
	if address.Is6() {
		return netip.PrefixFrom(address, 64).Masked().String()
	}
	return address.String()
}
