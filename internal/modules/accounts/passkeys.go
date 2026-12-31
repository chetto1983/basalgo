package accounts

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/go-webauthn/webauthn/protocol"
	"github.com/go-webauthn/webauthn/webauthn"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"

	"github.com/chetto1983/basalgo/internal/auth"
	"github.com/chetto1983/basalgo/internal/db"
	"github.com/chetto1983/basalgo/internal/httpapi"
	"github.com/chetto1983/basalgo/internal/limit"
	"github.com/chetto1983/basalgo/internal/mail"
	"github.com/chetto1983/basalgo/internal/web"
)

const challengeLife = 5 * time.Minute

var (
	passkeysPerUser      = limit.Rule{Name: "passkeys", Max: 20, Window: 24 * time.Hour}
	challengesPerAddress = limit.Rule{Name: "challenge-address", Max: 300, Window: 15 * time.Minute}
)

var passkeyScript = web.NewAsset(files, "pages/passkey.js")

// newPasskeys panics on an address that cannot have passkeys: config lets none through.
func newPasskeys(publicURL string) *webauthn.WebAuthn {
	u, err := url.Parse(publicURL)
	if err != nil {
		panic(err)
	}
	w, err := webauthn.New(&webauthn.Config{
		RPID: u.Hostname(), RPDisplayName: web.Product, RPOrigins: []string{publicURL},
		AuthenticatorSelection: protocol.AuthenticatorSelection{
			// Required, or the browser could not offer it to someone who has typed no address.
			ResidentKey: protocol.ResidentKeyRequirementRequired,
			// A fingerprint, face or PIN: whoever finds the device unlocked cannot use it.
			UserVerification: protocol.VerificationRequired,
		},
		// Which brand of device made the key changes nothing here, so nobody is asked.
		AttestationPreference: protocol.PreferNoAttestation,
	})
	if err != nil {
		panic(err)
	}
	return w
}

// passkeyOwner is a person as the library wants to see one.
type passkeyOwner struct {
	id          uuid.UUID
	email, name string
	credentials []webauthn.Credential
}

func (o passkeyOwner) WebAuthnID() []byte                         { return o.id[:] }
func (o passkeyOwner) WebAuthnName() string                       { return o.email }
func (o passkeyOwner) WebAuthnDisplayName() string                { return o.name }
func (o passkeyOwner) WebAuthnCredentials() []webauthn.Credential { return o.credentials }

func ownerFrom(p *auth.Principal) (passkeyOwner, error) {
	id, err := uuid.Parse(p.UserID)
	name := p.Name
	if name == "" {
		name = p.Email
	}
	return passkeyOwner{id: id, email: p.Email, name: name}, err
}

// challenge remembers what the browser is asked to sign, and sends it.
func (h handler) challenge(w http.ResponseWriter, r *http.Request, options any, asked *webauthn.SessionData) {
	token := newToken()
	if _, err := h.Pool.Exec(r.Context(), `INSERT INTO accounts.challenges (token_hash, challenge, expires_at) VALUES ($1, $2, $3)`,
		hash(token), asked, time.Now().Add(challengeLife)); err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.cookies.set(w, "passkey", token, challengeLife)
	httpapi.WriteJSON(w, http.StatusOK, options)
}

// asked returns what this browser was asked to sign, once.
func (h handler) asked(w http.ResponseWriter, r *http.Request) (asked webauthn.SessionData, err error) {
	cookie, err := r.Cookie(h.cookies.name("passkey"))
	if err != nil {
		return asked, pgx.ErrNoRows
	}
	h.cookies.clear(w, "passkey")
	err = h.Pool.QueryRow(r.Context(), `DELETE FROM accounts.challenges WHERE token_hash = $1 AND expires_at > now() RETURNING challenge`,
		hash(cookie.Value)).Scan(&asked)
	return asked, err
}

func (h handler) askNewPasskey(w http.ResponseWriter, r *http.Request) {
	p := auth.From(r.Context())
	if !h.allowed(w, r, passkeysPerUser, p.UserID) {
		return
	}
	owner, err := ownerFrom(p)
	if err == nil {
		err = auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
			rows, err := tx.Query(r.Context(), `SELECT credential FROM accounts.passkeys`)
			if err != nil {
				return err
			}
			owner.credentials, err = pgx.CollectRows(rows, pgx.RowTo[webauthn.Credential])
			return err
		})
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	// The device refuses to make a second passkey for the same account.
	options, asked, err := h.passkeys.BeginRegistration(owner,
		webauthn.WithExclusions(webauthn.Credentials(owner.credentials).CredentialDescriptors()))
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.challenge(w, r, options, asked)
}

func (h handler) addPasskey(w http.ResponseWriter, r *http.Request) {
	p := auth.From(r.Context())
	credential, err := h.newCredential(w, r, p)
	if err == nil {
		err = h.savePasskey(r, p, credential)
	}
	switch {
	case err == nil:
		seeOther(w, r, "/account")
	case refused(err):
		slog.Info("new passkey refused", "error", err)
		h.renderAccount(w, r, http.StatusUnprocessableEntity,
			accountView{Name: p.Name, Problem: "That passkey was not accepted. Try again."})
	default:
		httpapi.Fail(w, r, err)
	}
}

func (h handler) savePasskey(r *http.Request, p *auth.Principal, credential *webauthn.Credential) error {
	where := device(r.UserAgent())
	return auth.InTx(r.Context(), h.Pool, func(tx pgx.Tx) error {
		if _, err := tx.Exec(r.Context(), `INSERT INTO accounts.passkeys (credential_id, user_id, device, credential) VALUES ($1, $2, $3, $4)`,
			credential.ID, p.UserID, where, credential); err != nil {
			if db.IsUniqueViolation(err) {
				return errKnownPasskey
			}
			return err
		}
		// A passkey outlives the session that added it, so its owner hears about it.
		_, err := h.Queue.InsertTx(r.Context(), tx, mail.Job{
			To:      p.Email,
			Subject: "A passkey was added to your " + web.Product + " account",
			Text: fmt.Sprintf("Someone signed in as you added a passkey from %s. It can sign in to your account.\n\nIf it was not you, remove it and sign out everywhere else:\n%s/account\n",
				where, h.PublicURL),
			ExpiresAt: time.Now().Add(24 * time.Hour),
		}, nil)
		return err
	})
}

func (h handler) newCredential(w http.ResponseWriter, r *http.Request, p *auth.Principal) (*webauthn.Credential, error) {
	asked, err := h.asked(w, r)
	if err != nil {
		return nil, err
	}
	answer, err := protocol.ParseCredentialCreationResponseBytes([]byte(r.PostFormValue("answer")))
	if err != nil {
		return nil, err
	}
	owner, err := ownerFrom(p)
	if err != nil {
		return nil, err
	}
	return h.passkeys.CreateCredential(owner, asked, answer)
}

func (h handler) removePasskey(w http.ResponseWriter, r *http.Request) {
	h.removeOwn(w, r, `DELETE FROM accounts.passkeys WHERE id = $1`)
}

func (h handler) askPasskey(w http.ResponseWriter, r *http.Request) {
	if !h.allowed(w, r, challengesPerAddress, httpapi.ClientAddress(r)) {
		return
	}
	options, asked, err := h.passkeys.BeginDiscoverableLogin()
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.challenge(w, r, options, asked)
}

func (h handler) signInWithPasskey(w http.ResponseWriter, r *http.Request) {
	owner, credential, err := h.checkPasskey(w, r)
	if refused(err) {
		slog.Info("passkey refused", "error", err)
		h.signInProblem(w, r, "That passkey was not accepted. Use a code instead.")
		return
	}
	if err != nil {
		httpapi.Fail(w, r, err)
		return
	}
	h.openSession(w, r, func(ctx context.Context, tx pgx.Tx) (string, error) {
		userID := owner.id.String()
		if err := actAs(ctx, tx, userID); err != nil {
			return "", err
		}
		// No row if it was removed in the meantime, and then nobody signs in.
		err := tx.QueryRow(ctx, `UPDATE accounts.passkeys SET credential = $1, used_at = now() WHERE credential_id = $2 RETURNING user_id::text`,
			credential, credential.ID).Scan(&userID)
		return userID, err
	})
}

var (
	errCopiedPasskey = errors.New("the passkey's counter went back, so there are two copies")
	errKnownPasskey  = errors.New("the passkey is already here")
)

func (h handler) checkPasskey(w http.ResponseWriter, r *http.Request) (owner passkeyOwner, credential *webauthn.Credential, err error) {
	asked, err := h.asked(w, r)
	if err != nil {
		return owner, nil, err
	}
	answer, err := protocol.ParseCredentialRequestResponseBytes([]byte(r.PostFormValue("answer")))
	if err != nil {
		return owner, nil, err
	}
	var known webauthn.Credential
	if err := h.Pool.QueryRow(r.Context(), `SELECT user_id::text, credential FROM accounts.passkey($1)`, answer.RawID).
		Scan(&owner.id, &known); err != nil {
		return owner, nil, err
	}
	owner.credentials = []webauthn.Credential{known}
	_, credential, err = h.passkeys.ValidatePasskeyLogin(
		func(_, _ []byte) (webauthn.User, error) { return owner, nil }, asked, answer)
	if err == nil && credential.Authenticator.CloneWarning {
		err = errCopiedPasskey
	}
	return owner, credential, err
}

// refused tells an answer that is wrong, late or from an unknown passkey from a failure of ours.
func refused(err error) bool {
	_, wrong := errors.AsType[*protocol.Error](err)
	return wrong || errors.Is(err, pgx.ErrNoRows) || errors.Is(err, errCopiedPasskey) || errors.Is(err, errKnownPasskey)
}
