//go:build integration

package accounts_test

import (
	"context"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/riverqueue/river"

	"github.com/chetto1983/basalgo/internal/apitest"
	"github.com/chetto1983/basalgo/internal/dbtest"
	"github.com/chetto1983/basalgo/internal/jobs"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/module"
	"github.com/chetto1983/basalgo/internal/modules/accounts"
	"github.com/chetto1983/basalgo/internal/webhooks"
)

type stack struct {
	t *testing.T
	// app is what the product connects as, owner sees every row.
	app, owner *pgxpool.Pool
	api        http.Handler
}

func newStack(t *testing.T) stack {
	t.Helper()
	d := dbtest.Migrated(t, module.Schemas([]module.Module{webhooks.Module(true), accounts.Module(accounts.Options{})})...)
	s := stack{t: t, app: dbtest.Open(t, d.App), owner: dbtest.Open(t, d.Migrate)}
	s.api = apitest.New(t, s.app, accounts.Sessions{Pool: s.app}, apitest.Unlimited{}, accounts.Module(accounts.Options{}))
	return s
}

func (s stack) signIn(email string) *apitest.Browser { return apitest.SignIn(s.t, s.api, s.app, email) }

func (s stack) exec(sql string, args ...any) {
	s.t.Helper()
	if _, err := s.owner.Exec(context.Background(), sql, args...); err != nil {
		s.t.Fatal(err)
	}
}

func (s stack) text(sql string, args ...any) string {
	s.t.Helper()
	var v string
	if err := s.owner.QueryRow(context.Background(), sql, args...).Scan(&v); err != nil {
		s.t.Fatalf("%s: %v", sql, err)
	}
	return v
}

func (s stack) userID(email string) string {
	return s.text(`SELECT id::text FROM accounts.users WHERE email = $1`, email)
}

// join makes email a member of slug through an invitation.
func (s stack) join(admin *apitest.Browser, slug, email, role string) *apitest.Browser {
	s.t.Helper()
	if rec := admin.Post("/c/"+slug+"/invitations", "email", email, "role", role); rec.Code != 303 {
		s.t.Fatalf("invite = %d %s", rec.Code, rec.Body)
	}
	b := s.signIn(email)
	id := s.text(`SELECT id::text FROM accounts.invitations WHERE email = $1`, email)
	if rec := b.Post("/invitations/" + id + "/accept"); rec.Header().Get("Location") != "/c/"+slug {
		s.t.Fatalf("accept = %d %s", rec.Code, rec.Body)
	}
	return b
}

func TestCodeRules(t *testing.T) {
	s := newStack(t)
	ask := func(email string) (*apitest.Browser, string) {
		b := apitest.NewBrowser(s.api)
		if rec := b.Post("/login", "email", email); rec.Header().Get("Location") != "/login/code" {
			t.Fatalf("ask = %d %s", rec.Code, rec.Body)
		}
		return b, apitest.Code(t, s.app, strings.ToLower(email))
	}
	wrong := func(code string) string {
		if code == "00000000" {
			return "00000001"
		}
		return "00000000"
	}
	signedIn := func(b *apitest.Browser) bool { return b.Get("/").Code == http.StatusOK }

	b, code := ask("Anna@Example.com")
	token := b.Cookies["signin"]
	b.Post("/login/code", "code", code[:4]+" "+code[4:]) // as people copy it
	if !signedIn(b) {
		t.Fatal("the right code did not sign in")
	}
	replay := apitest.NewBrowser(s.api)
	replay.Cookies["signin"] = token
	if replay.Post("/login/code", "code", code); signedIn(replay) {
		t.Error("a code worked twice")
	}

	b, code = ask("anna@example.com")
	stranger, _ := ask("eve@example.com")
	if stranger.Post("/login/code", "code", code); signedIn(stranger) {
		t.Error("a code worked in another browser")
	}
	for range 5 {
		b.Post("/login/code", "code", wrong(code))
	}
	if b.Post("/login/code", "code", code); signedIn(b) {
		t.Error("the right code worked after five wrong ones")
	}

	b, code = ask("anna@example.com")
	s.exec(`UPDATE accounts.sign_ins SET expires_at = now() - interval '1 second'`)
	if b.Post("/login/code", "code", code); signedIn(b) {
		t.Error("an expired code worked")
	}

	if n := s.text(`SELECT count(*)::text FROM accounts.users`); n != "1" {
		t.Errorf("%s users: only a proven address may create one", n)
	}
}

// Many guesses at once must not get more tries than one after the other.
func TestParallelGuessesShareFiveTries(t *testing.T) {
	s := newStack(t)
	b := apitest.NewBrowser(s.api)
	b.Post("/login", "email", "anna@example.com")
	token := b.Cookies["signin"]
	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			guess := apitest.NewBrowser(s.api)
			guess.Cookies["signin"] = token
			guess.Post("/login/code", "code", "not a code")
		})
	}
	wg.Wait()
	if n := s.text(`SELECT attempts::text FROM accounts.sign_ins`); n != "5" {
		t.Fatalf("attempts = %s", n)
	}
}

type redisDown struct{}

func (redisDown) Allow(context.Context, limit.Rule, string) (bool, error) {
	return false, limit.ErrUnavailable
}

func TestNoCodeIsSentWithoutLimits(t *testing.T) {
	s := newStack(t)
	api := apitest.New(t, s.app, accounts.Sessions{Pool: s.app}, redisDown{}, accounts.Module(accounts.Options{}))
	if rec := apitest.NewBrowser(api).Post("/login", "email", "anna@example.com"); rec.Code != 503 {
		t.Errorf("ask = %d", rec.Code)
	}
	if n := s.text(`SELECT count(*)::text FROM river.river_job`); n != "0" {
		t.Errorf("%s emails queued", n)
	}
}

func TestSessionsEnd(t *testing.T) {
	s := newStack(t)
	laptop, phone, tablet := s.signIn("anna@example.com"), s.signIn("anna@example.com"), s.signIn("anna@example.com")
	other := s.signIn("bruno@example.com")

	stolen := apitest.NewBrowser(s.api)
	stolen.Cookies["session"] = laptop.Cookies["session"]
	if rec := laptop.Post("/logout"); rec.Code != 303 || stolen.Get("/").Code != 303 {
		t.Error("the token outlived the sign-out")
	}
	phone.Post("/account/sign-out-others")
	for name, tc := range map[string]struct {
		b    *apitest.Browser
		want int
	}{"phone": {phone, 200}, "tablet": {tablet, 303}, "another person": {other, 200}} {
		if got := tc.b.Get("/").Code; got != tc.want {
			t.Errorf("%s = %d, want %d", name, got, tc.want)
		}
	}
	s.exec(`UPDATE accounts.sessions SET expires_at = now() - interval '1 second'`)
	if phone.Get("/").Code != 303 {
		t.Error("an expired session works")
	}
}

func TestInvitations(t *testing.T) {
	s := newStack(t)
	anna, eve := s.signIn("anna@example.com"), s.signIn("eve@example.com")
	slug := anna.CreateCompany(t, "Acme")
	anna.Post("/c/"+slug+"/invitations", "email", "Bruno@Example.com", "role", "member")
	id := s.text(`SELECT id::text FROM accounts.invitations`)

	if rec := eve.Post("/invitations/" + id + "/accept"); rec.Code != 404 {
		t.Errorf("someone else accepting = %d", rec.Code)
	}
	if strings.Contains(eve.Get("/").Body.String(), "Acme") {
		t.Error("someone else sees the company")
	}
	bruno := s.signIn("bruno@example.com")
	if body := bruno.Get("/").Body.String(); !strings.Contains(body, "Acme") || !strings.Contains(body, id) {
		t.Errorf("the invited person does not see the invitation: %s", body)
	}
	if bruno.Get("/c/"+slug).Code != 404 {
		t.Error("an invitation alone opens the company")
	}
	s.exec(`UPDATE accounts.invitations SET expires_at = now() - interval '1 second'`)
	if rec := bruno.Post("/invitations/" + id + "/accept"); rec.Code != 404 {
		t.Errorf("accepting an expired invitation = %d", rec.Code)
	}

	// Inviting again renews it, with the new role.
	anna.Post("/c/"+slug+"/invitations", "email", "bruno@example.com", "role", "admin")
	bruno.Post("/invitations/" + id + "/accept")
	if role := s.text(`SELECT role FROM accounts.members WHERE user_id = $1`, s.userID("bruno@example.com")); role != "admin" {
		t.Errorf("role = %s", role)
	}
	if rec := anna.Post("/c/"+slug+"/invitations", "email", "bruno@example.com", "role", "member"); rec.Code != 422 {
		t.Errorf("inviting a member = %d", rec.Code)
	}
	if rec := anna.Post("/c/"+slug+"/invitations", "email", "x@example.com", "role", "owner"); rec.Code != 422 {
		t.Errorf("inviting an owner = %d", rec.Code)
	}

	anna.Post("/c/"+slug+"/invitations", "email", "eve@example.com", "role", "member")
	id = s.text(`SELECT id::text FROM accounts.invitations`)
	if rec := eve.Post("/invitations/" + id + "/decline"); rec.Code != 303 || eve.Get("/c/"+slug).Code != 404 {
		t.Errorf("decline = %d", rec.Code)
	}
	if n := s.text(`SELECT count(*)::text FROM accounts.invitations`); n != "0" {
		t.Errorf("%s invitations left", n)
	}
}

func TestRoles(t *testing.T) {
	s := newStack(t)
	anna := s.signIn("anna@example.com")
	slug := anna.CreateCompany(t, "Acme")
	bruno := s.join(anna, slug, "bruno@example.com", "admin")
	carla := s.join(anna, slug, "carla@example.com", "member")
	s.join(anna, slug, "dario@example.com", "admin")
	members := "/c/" + slug + "/members/"
	annaID, brunoID, carlaID, darioID := s.userID("anna@example.com"), s.userID("bruno@example.com"), s.userID("carla@example.com"), s.userID("dario@example.com")

	for name, tc := range map[string]struct {
		b      *apitest.Browser
		path   string
		fields []string
		want   int
	}{
		"member renames":          {carla, "/c/" + slug + "/name", []string{"name", "X"}, 403},
		"member invites":          {carla, "/c/" + slug + "/invitations", []string{"email", "x@example.com", "role", "member"}, 403},
		"member removes":          {carla, members + brunoID + "/remove", nil, 403},
		"admin promotes self":     {bruno, members + brunoID + "/role", []string{"role", "owner"}, 403},
		"admin removes admin":     {bruno, members + darioID + "/remove", nil, 422},
		"admin removes owner":     {bruno, members + annaID + "/remove", nil, 422},
		"last owner leaves":       {anna, "/c/" + slug + "/leave", nil, 422},
		"last owner steps down":   {anna, members + annaID + "/role", []string{"role", "member"}, 422},
		"unknown role":            {anna, members + carlaID + "/role", []string{"role", "root"}, 422},
		"nobody by that id":       {anna, members + "00000000-0000-0000-0000-000000000000/remove", nil, 404},
		"an id that is not an id": {anna, members + "x/remove", nil, 404},
	} {
		if rec := tc.b.Post(tc.path, tc.fields...); rec.Code != tc.want {
			t.Errorf("%s = %d, want %d", name, rec.Code, tc.want)
		}
	}
	if n := s.text(`SELECT string_agg(role, ',' ORDER BY role) FROM accounts.members`); n != "admin,admin,member,owner" {
		t.Fatalf("roles changed: %s", n)
	}

	if rec := bruno.Post(members + carlaID + "/remove"); rec.Code != 303 || carla.Get("/c/"+slug).Code != 404 {
		t.Errorf("admin removes member = %d", rec.Code)
	}
	if rec := anna.Post(members+brunoID+"/role", "role", "owner"); rec.Code != 303 {
		t.Errorf("owner promotes = %d", rec.Code)
	}

	// Both owners leave at the same moment: one must stay.
	var wg sync.WaitGroup
	for _, b := range []*apitest.Browser{anna, bruno} {
		wg.Go(func() { b.Post("/c/" + slug + "/leave") })
	}
	wg.Wait()
	if n := s.text(`SELECT count(*)::text FROM accounts.members WHERE role = 'owner'`); n != "1" {
		t.Errorf("%s owners left", n)
	}
}

func TestSameNameGetsAnotherAddress(t *testing.T) {
	s := newStack(t)
	first := s.signIn("anna@example.com").CreateCompany(t, "Acme")
	second := s.signIn("bruno@example.com").CreateCompany(t, "Acme")
	if first != "acme" || !strings.HasPrefix(second, "acme-") {
		t.Errorf("slugs = %s, %s", first, second)
	}
}

func TestEveryPageRenders(t *testing.T) {
	s := newStack(t)
	b := s.signIn("anna@example.com")
	slug := b.CreateCompany(t, `<script>alert(1)</script>`)
	b.Post("/account", "name", "Anna")
	b.Post("/c/"+slug+"/invitations", "email", "bruno@example.com", "role", "member")
	for _, path := range []string{"/login", "/", "/account", "/c/" + slug, "/c/" + slug + "/activity"} {
		rec := b.Get(path)
		if body := rec.Body.String(); rec.Code != 200 || !strings.HasSuffix(strings.TrimSpace(body), "</html>") || strings.Contains(body, "<script>") {
			t.Errorf("%s = %d %s", path, rec.Code, body)
		}
	}
}

func TestExpiredRowsAreDeleted(t *testing.T) {
	s := newStack(t)
	s.signIn("anna@example.com")
	s.signIn("bruno@example.com")
	apitest.NewBrowser(s.api).Post("/login", "email", "carla@example.com")
	s.exec(`UPDATE accounts.sign_ins SET expires_at = now() - interval '1 second'`)
	s.exec(`UPDATE accounts.sessions SET expires_at = now() - interval '1 second' WHERE user_id = $1`, s.userID("anna@example.com"))

	workers := river.NewWorkers()
	m := accounts.Module(accounts.Options{})
	m.Jobs(workers, s.app)
	client, err := jobs.NewWorker(s.app, workers, m.Periodic, 1, time.Second, prometheus.NewRegistry())
	if err != nil {
		t.Fatal(err)
	}
	if err := client.Start(context.Background()); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = client.Stop(context.Background()) }()
	left := ""
	for deadline := time.Now().Add(15 * time.Second); left != "0,1" && time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		left = s.text(`SELECT (SELECT count(*) FROM accounts.sign_ins) || ',' || (SELECT count(*) FROM accounts.sessions)`)
	}
	if left != "0,1" {
		t.Errorf("rows left = %s", left)
	}
}
