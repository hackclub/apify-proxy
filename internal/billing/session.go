package billing

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

// A session is a browser in which a person signs in with HCB to choose the
// organization that pays. Its secret lives in an HttpOnly cookie and nowhere
// else, so a link, a request ID or anything else that an agent knows is not
// enough to see the person's organizations or to act for them. The OAuth state
// belongs to the session too: a sign-in that started in one browser cannot end
// in another.

// purposeSession marks the OAuth states of sessions.
const purposeSession = "session"

const (
	// adminSessionTTL is how long an operator stays signed in with HCB.
	adminSessionTTL = time.Hour
	// requestSessionTTL is how long a person has to decide a token request.
	requestSessionTTL = 30 * time.Minute
	// maxOpenSessions bounds the sign-ins of one request that nobody finished.
	maxOpenSessions = 10
	// maxCodeFailures is how many wrong codes end the use of a code.
	maxCodeFailures = 5
	codeLength      = 8
	// codeLetters has no letters that look alike. Its 32 make 40 bits a code.
	codeLetters = "ABCDEFGHJKLMNPQRSTUVWXYZ23456789"
)

// Errors of sessions.
var (
	ErrNotConfigured = errors.New("HCB sign-in is not set up: set HCB_CLIENT_ID and HCB_CLIENT_SECRET")
	ErrSignedOut     = errors.New("sign in with HCB first")
	ErrBadCode       = errors.New("this code is wrong or no longer valid; look at the browser page again")
	ErrCannotPay     = errors.New("this HCB user cannot pay from the organization")
)

// Session is a browser that signed in, or is about to.
type Session struct {
	ID string
	// RequestID is the token request that it may decide, or "" for the admin
	// site.
	RequestID string
	// connection is empty until the person has signed in.
	connection string
	ExpiresAt  time.Time
}

// SignedIn reports whether the person has come back from HCB.
func (s *Session) SignedIn() bool { return s != nil && s.connection != "" }

// Configured reports whether people can sign in with HCB.
func (b *Billing) Configured() bool { return b.HCB.ClientID != "" && b.HCB.ClientSecret != "" }

// StartSession returns a secret for the browser's cookie and the HCB page to
// send the browser to. The request is empty for the admin site.
func (b *Billing) StartSession(ctx context.Context, request string) (cookie, page string, err error) {
	if !b.Configured() {
		return "", "", ErrNotConfigured
	}
	if cookie, err = secret.Random(32); err != nil {
		return "", "", err
	}
	var owner *string
	if request != "" {
		owner = &request
		// Anyone with the link can start a sign-in.
		_, err := b.Store.Pool.Exec(ctx, `DELETE FROM hcb_sessions WHERE id IN (SELECT id FROM hcb_sessions
			WHERE request_id = $1 AND connection_id IS NULL ORDER BY created_at DESC OFFSET $2)`, request, maxOpenSessions-1)
		if err != nil {
			return "", "", store.Translate(err)
		}
	}
	var id string
	err = b.Store.Pool.QueryRow(ctx, "INSERT INTO hcb_sessions (secret_hash, request_id, expires_at) VALUES ($1, $2, $3) RETURNING id",
		hash(cookie), owner, time.Now().Add(linkTTL)).Scan(&id)
	if err != nil {
		return "", "", store.Translate(err)
	}
	_, page, err = b.newState(ctx, scopes[PurposeTransfer], purposeSession, nil, &id, nil)
	return cookie, page, err
}

// StateSession returns the session that an OAuth state belongs to, or nil. It
// does not use the state up.
func (b *Billing) StateSession(ctx context.Context, state string) (*Session, error) {
	var s Session
	err := b.Store.Pool.QueryRow(ctx, `SELECT s.id, coalesce(s.request_id::text, ''), s.expires_at FROM oauth_states o JOIN hcb_sessions s ON s.id = o.session_id
		WHERE o.state_hash = $1`, hash(state)).Scan(&s.ID, &s.RequestID, &s.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// FinishSession ends the sign-in of a browser. It returns the browser's new
// secret: the one from before the sign-in stops working.
func (b *Billing) FinishSession(ctx context.Context, state, code, cookie string) (string, *Session, error) {
	s := &Session{}
	var verifier []byte
	err := b.Store.Pool.QueryRow(ctx, `DELETE FROM oauth_states o USING hcb_sessions s
		WHERE o.state_hash = $1 AND s.id = o.session_id AND s.secret_hash = $2 AND o.expires_at > now() AND s.expires_at > now()
		RETURNING s.id, coalesce(s.request_id::text, ''), o.verifier`, hash(state), hash(cookie)).Scan(&s.ID, &s.RequestID, &verifier)
	if errors.Is(err, pgx.ErrNoRows) {
		return "", nil, ErrBadState
	}
	if err != nil {
		return "", nil, err
	}
	token, err := b.exchange(ctx, scopes[PurposeTransfer], state, code, verifier)
	if err != nil {
		return "", nil, err
	}
	fresh, err := secret.Random(32)
	if err != nil {
		return "", nil, err
	}
	typed, err := newCode()
	if err != nil {
		return "", nil, err
	}
	sealed, err := b.Box.Seal(typed, codeContext(s.ID))
	if err != nil {
		return "", nil, err
	}
	s.ExpiresAt = time.Now().Add(adminSessionTTL)
	if s.RequestID != "" {
		s.ExpiresAt = time.Now().Add(requestSessionTTL)
	} else {
		sealed = nil
	}
	err = b.Store.InTx(ctx, func(tx pgx.Tx) error {
		if s.connection, err = b.saveConnection(ctx, tx, PurposeTransfer, token); err != nil {
			return err
		}
		return oneRow(tx.Exec(ctx, "UPDATE hcb_sessions SET secret_hash = $2, connection_id = $3, code = $4, code_failures = 0, expires_at = $5 WHERE id = $1",
			s.ID, hash(fresh), s.connection, sealed, s.ExpiresAt))
	})
	return fresh, s, err
}

// Session finds the live session of a cookie, for one request or for the admin
// site. It returns nil when there is none.
func (b *Billing) Session(ctx context.Context, cookie, request string) (*Session, error) {
	if cookie == "" {
		return nil, nil
	}
	s := Session{RequestID: request}
	err := b.Store.Pool.QueryRow(ctx, `SELECT id, coalesce(connection_id::text, ''), expires_at FROM hcb_sessions
		WHERE secret_hash = $1 AND coalesce(request_id::text, '') = $2 AND expires_at > now()`, hash(cookie), request).Scan(&s.ID, &s.connection, &s.ExpiresAt)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	return &s, err
}

// EndSession signs a browser out. Its connection stays if an organization was
// chosen with it.
func (b *Billing) EndSession(ctx context.Context, s *Session) error {
	return b.Store.InTx(ctx, func(tx pgx.Tx) error { return endSession(ctx, tx, s.ID) })
}

func endSession(ctx context.Context, tx pgx.Tx, id string) error {
	if _, err := tx.Exec(ctx, "DELETE FROM hcb_sessions WHERE id = $1", id); err != nil {
		return err
	}
	return dropUnused(ctx, tx)
}

// dropUnused forgets the tokens of sign-ins that led to nothing.
func dropUnused(ctx context.Context, db store.DB) error {
	_, err := db.Exec(ctx, `UPDATE hcb_connections c SET `+removed+` WHERE purpose = 'transfer' AND status <> 'removed'
		AND NOT EXISTS (SELECT 1 FROM hcb_connection_orgs o WHERE o.connection_id = c.id)
		AND NOT EXISTS (SELECT 1 FROM hcb_sessions s WHERE s.connection_id = c.id)`)
	return err
}

// CleanUp removes what expired.
func (b *Billing) CleanUp(ctx context.Context) error {
	return b.Store.InTx(ctx, func(tx pgx.Tx) error {
		for _, sql := range []string{"DELETE FROM oauth_states WHERE expires_at < now()", "DELETE FROM hcb_sessions WHERE expires_at < now()"} {
			if _, err := tx.Exec(ctx, sql); err != nil {
				return err
			}
		}
		return dropUnused(ctx, tx)
	})
}

// Organizations asks HCB for the organizations of the person in a session.
func (b *Billing) Organizations(ctx context.Context, s *Session) ([]hcb.Member, error) {
	if s == nil || !s.SignedIn() {
		return nil, ErrSignedOut
	}
	var out []hcb.Member
	err := b.call(ctx, s.connection, func(access string) (err error) {
		out, err = b.members(ctx, PurposeTransfer, access)
		return err
	})
	if he, ok := errors.AsType[*hcb.Error](err); errors.Is(err, errReconnect) || (ok && he.Status == 401) {
		return nil, ErrSignedOut
	}
	return out, err
}

// Payer returns the organization that a person chose. It asks HCB again,
// because their role may have changed since they saw the list.
func (b *Billing) Payer(ctx context.Context, s *Session, org string) (*hcb.Org, error) {
	all, err := b.Organizations(ctx, s)
	if err != nil {
		return nil, err
	}
	for _, m := range all {
		if m.ID == org && m.Problem == "" {
			return &m.Org, nil
		}
	}
	return nil, ErrCannotPay
}

// Working returns the connection that pays for an organization already, if HCB
// confirms now that it may. Otherwise it returns "".
func (b *Billing) Working(ctx context.Context, org string) string {
	id, _, err := b.connection(ctx, PurposeTransfer, org)
	if err != nil {
		return ""
	}
	var all []hcb.Member
	err = b.call(ctx, id, func(access string) (err error) {
		all, err = b.members(ctx, PurposeTransfer, access)
		return err
	})
	if err != nil {
		b.Log.Warn("an HCB connection could not be checked", "connection", id, "err", err)
		return ""
	}
	for _, m := range all {
		if m.ID == org && m.Problem == "" {
			return id
		}
	}
	return ""
}

// Connect lets the session's connection pay for an organization that Payer
// returned. But the connection in keep, which Working returned, stays if it
// still works.
func (b *Billing) Connect(ctx context.Context, tx pgx.Tx, s *Session, org *hcb.Org, keep string) error {
	if s == nil || !s.SignedIn() {
		return ErrSignedOut
	}
	// Someone else may have signed this browser out in the meantime.
	var live bool
	err := tx.QueryRow(ctx, "SELECT true FROM hcb_sessions WHERE id = $1 AND expires_at > now() FOR UPDATE", s.ID).Scan(&live)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrSignedOut
	}
	if err != nil {
		return err
	}
	if keep != "" {
		var have bool
		err := tx.QueryRow(ctx, `SELECT EXISTS (SELECT 1 FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
			WHERE c.status = 'active' AND c.id::text = $2 AND o.org_id = $1)`, org.ID, keep).Scan(&have)
		if err != nil || have {
			return err
		}
	}
	if err := release(ctx, tx, PurposeTransfer, org.ID); err != nil {
		return err
	}
	_, err = tx.Exec(ctx, "INSERT INTO hcb_connection_orgs (connection_id, org_id, slug, name) VALUES ($1, $2, $3, $4)", s.connection, org.ID, org.Slug, org.Name)
	return err
}

// Spend ends a session in the transaction that used it for its one decision.
func (b *Billing) Spend(ctx context.Context, tx pgx.Tx, s *Session) error {
	return endSession(ctx, tx, s.ID)
}

// --- Codes ---

// An MCP App runs inside the agent's own client, where no cookie of this site
// reaches it. To choose an organization there, the person reads a code on the
// browser page and types it into the app. Agents never receive the code: no
// tool returns it.

func codeContext(session string) string { return "hcb_sessions/" + session + "/code" }

func newCode() (string, error) {
	raw := make([]byte, codeLength)
	if _, err := rand.Read(raw); err != nil {
		return "", err
	}
	for i, x := range raw {
		raw[i] = codeLetters[int(x)%len(codeLetters)]
	}
	return string(raw), nil
}

// Code returns the code to show in the session's browser, or "" when wrong
// guesses have ended it.
func (b *Billing) Code(ctx context.Context, s *Session) (string, error) {
	if s == nil {
		return "", nil
	}
	var sealed []byte
	err := b.Store.Pool.QueryRow(ctx, "SELECT code FROM hcb_sessions WHERE id = $1 AND code_failures < $2", s.ID, maxCodeFailures).Scan(&sealed)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && sealed == nil) {
		return "", nil
	}
	if err != nil {
		return "", err
	}
	code, err := b.Box.Open(sealed, codeContext(s.ID))
	if err != nil || len(code) != codeLength {
		return "", err
	}
	return code[:4] + "-" + code[4:], nil
}

// CodeSession finds the session of a request by its code. Every wrong code
// counts against all sessions of the request.
func (b *Billing) CodeSession(ctx context.Context, request, code string) (*Session, error) {
	code = strings.Map(func(r rune) rune {
		if r == '-' || r == ' ' {
			return -1
		}
		return r
	}, strings.ToUpper(code))
	var found *Session
	err := b.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The lock keeps parallel guesses from getting more tries.
		rows, err := tx.Query(ctx, `SELECT id, connection_id::text, expires_at, code FROM hcb_sessions
			WHERE request_id = $1 AND connection_id IS NOT NULL AND code IS NOT NULL AND expires_at > now() AND code_failures < $2 ORDER BY id FOR UPDATE`, request, maxCodeFailures)
		if err != nil {
			return store.Translate(err)
		}
		type row struct {
			Session
			sealed []byte
		}
		all, err := pgx.CollectRows(rows, func(r pgx.CollectableRow) (row, error) {
			x := row{Session: Session{RequestID: request}}
			err := r.Scan(&x.ID, &x.connection, &x.ExpiresAt, &x.sealed)
			return x, err
		})
		if err != nil {
			return store.Translate(err)
		}
		for _, x := range all {
			want, err := b.Box.Open(x.sealed, codeContext(x.ID))
			if err != nil {
				return err
			}
			if subtle.ConstantTimeCompare([]byte(want), []byte(code)) == 1 {
				found = &x.Session
				return nil
			}
		}
		_, err = tx.Exec(ctx, "UPDATE hcb_sessions SET code_failures = code_failures + 1 WHERE request_id = $1 AND code_failures < $2", request, maxCodeFailures)
		return err
	})
	if err == nil && found == nil {
		err = ErrBadCode
	}
	return found, err
}
