package billing

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/secret"
	"github.com/hackclub/apify-proxy/internal/store"
)

// Purpose says what a connection is for.
type Purpose string

// Purposes of a connection.
const (
	// PurposeTransfer lets one organization pay.
	PurposeTransfer Purpose = "transfer"
	// PurposeLedger reads the parent's ledger to find lost transfers.
	PurposeLedger Purpose = "ledger"
	// PurposeService is a user in many organizations who does both.
	PurposeService Purpose = "service"
)

var scopes = map[Purpose]string{
	PurposeTransfer: "restricted organizations:read transfers:write transactions:write",
	PurposeLedger:   "restricted organizations:read ledgers:read",
	PurposeService:  "restricted organizations:read transfers:write transactions:write ledgers:read",
}

// Errors of the linking flow.
var (
	ErrBadState = errors.New("this link has expired or was used before; ask for a new one")
	ErrBrowser  = errors.New("this link works only in the browser that asked for it; open it there, or ask for a new one here")
	ErrWrongOrg = errors.New("this HCB user is not in the organization")
	ErrNoOrg    = errors.New("the account has no HCB organization")
	ErrPurpose  = errors.New("unknown connection purpose")
	ErrScopes   = errors.New("HCB did not grant the needed permissions")
)

// errReconnect means that only a person can make the connection work again.
var errReconnect = errors.New("the HCB connection is no longer valid; connect it again")

// errNoToken means that a request was not sent, because there was no access
// token for it.
var errNoToken = errors.New("no HCB access token")

// linkTTL is how long a person has to approve a connection.
const linkTTL = 30 * time.Minute

func hash(s string) []byte {
	sum := sha256.Sum256([]byte(s))
	return sum[:]
}

// Link is the start of a connection.
type Link struct {
	// URL is the HCB page where a person approves.
	URL string
	// ID tells the open links of one browser apart. It is no secret.
	ID string
	// Secret is for a cookie of the browser that asked for the link, and for
	// nothing else. It is empty if another person may finish the link.
	Secret string
}

// LinkID returns the ID of the link with an OAuth state.
func LinkID(state string) string { return hex.EncodeToString(hash(state)[:8]) }

// StartLink begins a connection. The account is only needed for
// PurposeTransfer, whose link an operator sends to a person in the
// organization. The others replace what all accounts depend on, so only the
// browser that asked for one can finish it.
func (b *Billing) StartLink(ctx context.Context, p Purpose, account string) (*Link, error) {
	scope, ok := scopes[p]
	if !ok {
		return nil, ErrPurpose
	}
	var owner *string
	var browser []byte
	l := &Link{}
	if p == PurposeTransfer {
		a, err := b.Store.Account(ctx, account)
		if err != nil {
			return nil, err
		}
		if a.HCBOrgID == "" {
			return nil, ErrNoOrg
		}
		owner = &a.ID
	} else {
		var err error
		if l.Secret, err = secret.Random(32); err != nil {
			return nil, err
		}
		browser = hash(l.Secret)
	}
	state, page, err := b.newState(ctx, scope, string(p), owner, nil, browser)
	if err != nil {
		return nil, err
	}
	l.URL, l.ID = page, LinkID(state)
	return l, nil
}

// newState records the start of an OAuth flow and returns its state and its HCB
// page.
func (b *Billing) newState(ctx context.Context, scope, purpose string, account, session *string, browser []byte) (state, page string, err error) {
	if state, err = secret.Random(32); err != nil {
		return "", "", err
	}
	verifier, err := secret.Random(32)
	if err != nil {
		return "", "", err
	}
	sealed, err := b.Box.Seal(verifier, verifierContext(state))
	if err != nil {
		return "", "", err
	}
	_, err = b.Store.Pool.Exec(ctx, "INSERT INTO oauth_states (state_hash, purpose, account_id, session_id, browser_hash, verifier, expires_at) VALUES ($1, $2, $3, $4, $5, $6, $7)",
		hash(state), purpose, account, session, browser, sealed, time.Now().Add(linkTTL))
	if err != nil {
		return "", "", err
	}
	return state, b.HCB.AuthorizeURL(scope, state, verifier), nil
}

func verifierContext(state string) string { return "oauth_states/" + hex.EncodeToString(hash(state)) }

// exchange turns the code of a finished flow into tokens with all the scopes
// that were asked for.
func (b *Billing) exchange(ctx context.Context, scope, state, code string, sealed []byte) (*hcb.Token, error) {
	var verifier string
	if sealed != nil { // links from before PKCE have none
		var err error
		if verifier, err = b.Box.Open(sealed, verifierContext(state)); err != nil {
			return nil, err
		}
	}
	token, err := b.HCB.Exchange(ctx, code, verifier)
	if err != nil {
		return nil, err
	}
	granted := strings.Fields(token.Scopes)
	for _, s := range strings.Fields(scope) {
		if !slices.Contains(granted, s) {
			return nil, ErrScopes
		}
	}
	return token, nil
}

// FinishLink stores the connection that a person approved, and returns the
// names of its organizations. The cookie is the secret of the link, if the
// browser has one. With a wrong one nothing changes, and the right browser can
// still finish.
func (b *Billing) FinishLink(ctx context.Context, state, code, cookie string) ([]string, error) {
	var p Purpose
	var account *string
	var verifier []byte
	// Deleting the state makes it work once.
	err := b.Store.Pool.QueryRow(ctx, `DELETE FROM oauth_states WHERE state_hash = $1 AND (purpose = 'transfer' OR browser_hash = $2)
		RETURNING CASE WHEN expires_at > now() THEN purpose ELSE '' END, account_id, verifier`, hash(state), hash(cookie)).Scan(&p, &account, &verifier)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, b.refusal(ctx, state)
	}
	scope, known := scopes[p]
	if err == nil && !known {
		return nil, ErrBadState
	}
	if err != nil {
		return nil, err
	}
	token, err := b.exchange(ctx, scope, state, code, verifier)
	if err != nil {
		return nil, err
	}
	orgs, err := b.members(ctx, p, token.Access)
	if err != nil {
		return nil, err
	}
	// A connection keeps only the organizations that it is meant for.
	want := b.ParentOrg
	if p == PurposeTransfer && account != nil {
		a, err := b.Store.Account(ctx, *account)
		if err != nil {
			return nil, err
		}
		want = a.HCBOrgID
	}
	if p != PurposeService {
		orgs = slices.DeleteFunc(orgs, func(o hcb.Member) bool { return !o.Is(want) })
	}
	if len(orgs) == 0 {
		return nil, ErrWrongOrg
	}
	if p == PurposeTransfer && orgs[0].Problem != "" {
		return nil, ErrCannotPay
	}
	err = b.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The new connection replaces older ones for the same use.
		if p == PurposeService {
			if _, err := tx.Exec(ctx, "UPDATE hcb_connections SET "+removed+" WHERE purpose = 'service' AND status <> 'removed'"); err != nil {
				return err
			}
		} else if err := release(ctx, tx, p, orgs[0].ID); err != nil {
			return err
		}
		id, err := b.saveConnection(ctx, tx, p, token)
		if err != nil {
			return err
		}
		return saveOrgs(ctx, tx, id, orgs)
	})
	if err != nil {
		return nil, err
	}
	names := make([]string, len(orgs))
	for i, o := range orgs {
		names[i] = o.Name
	}
	return names, nil
}

// refusal says why a link could not be finished.
func (b *Billing) refusal(ctx context.Context, state string) error {
	var open bool
	err := b.Store.Pool.QueryRow(ctx, "SELECT EXISTS (SELECT 1 FROM oauth_states WHERE state_hash = $1 AND purpose IN ('service', 'ledger') AND expires_at > now())", hash(state)).Scan(&open)
	if err != nil {
		return err
	}
	if open {
		return ErrBrowser
	}
	return ErrBadState
}

const removed = "status = 'removed', access_token = '', refresh_token = '', updated_at = now()"

// release takes an organization away from the connections that had it, and
// removes those that are left without any use.
func release(ctx context.Context, tx pgx.Tx, p Purpose, org string) error {
	// One at a time for each organization, or two could both stay.
	if _, err := tx.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtextextended('hcb org ' || $1, 0))", org); err != nil {
		return err
	}
	_, err := tx.Exec(ctx, `WITH gone AS (DELETE FROM hcb_connection_orgs o USING hcb_connections c
			WHERE c.id = o.connection_id AND c.purpose = $1 AND c.status <> 'removed' AND o.org_id = $2 RETURNING o.connection_id)
		UPDATE hcb_connections c SET `+removed+` WHERE id IN (SELECT connection_id FROM gone)
			AND NOT EXISTS (SELECT 1 FROM hcb_connection_orgs o WHERE o.connection_id = c.id AND o.org_id <> $2)
			AND NOT EXISTS (SELECT 1 FROM hcb_sessions s WHERE s.connection_id = c.id AND s.expires_at > now())`, p, org)
	return err
}

func (b *Billing) saveConnection(ctx context.Context, tx pgx.Tx, p Purpose, token *hcb.Token) (string, error) {
	var id string
	if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()").Scan(&id); err != nil {
		return "", err
	}
	access, refresh, err := b.seal(id, token)
	if err != nil {
		return "", err
	}
	_, err = tx.Exec(ctx, `INSERT INTO hcb_connections (id, purpose, access_token, refresh_token, access_expires_at, scopes)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, p, access, refresh, token.Expires, token.Scopes)
	return id, err
}

func saveOrgs(ctx context.Context, tx pgx.Tx, connection string, orgs []hcb.Member) error {
	if _, err := tx.Exec(ctx, "DELETE FROM hcb_connection_orgs WHERE connection_id = $1", connection); err != nil {
		return err
	}
	for _, o := range orgs {
		if _, err := tx.Exec(ctx, "INSERT INTO hcb_connection_orgs (connection_id, org_id, slug, name, can_pay) VALUES ($1, $2, $3, $4, $5)", connection, o.ID, o.Slug, o.Name, o.Problem == ""); err != nil {
			return err
		}
	}
	return nil
}

func (b *Billing) seal(id string, t *hcb.Token) (access, refresh []byte, err error) {
	if access, err = b.Box.Seal(t.Access, "hcb_connections/"+id+"/access"); err != nil {
		return nil, nil, err
	}
	refresh, err = b.Box.Seal(t.Refresh, "hcb_connections/"+id+"/refresh")
	return access, refresh, err
}

// Disconnect removes a connection and its tokens.
func (b *Billing) Disconnect(ctx context.Context, id string) error {
	tag, err := b.Store.Pool.Exec(ctx, `UPDATE hcb_connections SET status = 'removed', access_token = '', refresh_token = '', updated_at = now()
		WHERE id = $1 AND status <> 'removed'`, id)
	if err != nil {
		return store.Translate(err)
	}
	if tag.RowsAffected() == 0 {
		return store.ErrNotFound
	}
	return nil
}

// connection finds the newest working connection for an organization, and one
// that may move its money before others. Without such a one it still returns
// another: HCB decides, and a refusal suspends the account.
func (b *Billing) connection(ctx context.Context, p Purpose, org string) (id string, found hcb.Org, err error) {
	err = b.Store.Pool.QueryRow(ctx, `SELECT c.id, o.org_id, o.slug, o.name FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
		WHERE c.status = 'active' AND c.purpose IN ($1, 'service') AND (o.org_id = $2 OR o.slug = $2)
		ORDER BY NOT o.can_pay, c.purpose = 'service', c.created_at DESC LIMIT 1`, p, org).Scan(&id, &found.ID, &found.Slug, &found.Name)
	return id, found, store.Translate(err)
}

// accessToken returns a working access token. HCB replaces the refresh token on
// each use, so the row lock lets only one caller refresh. The caller passes a
// token that HCB just refused, or "".
func (b *Billing) accessToken(ctx context.Context, id, refused string) (string, error) {
	// Losing a new refresh token breaks the connection, so the client leaving
	// does not interrupt this.
	ctx, cancel := b.Grace.Detach(ctx, time.Minute)
	defer cancel()
	var token string
	var fresh *hcb.Token
	var dead error
	err := b.Store.InTx(ctx, func(tx pgx.Tx) error {
		var access, refresh []byte
		var expires time.Time
		var status string
		err := tx.QueryRow(ctx, "SELECT access_token, refresh_token, access_expires_at, status FROM hcb_connections WHERE id = $1 FOR UPDATE", id).
			Scan(&access, &refresh, &expires, &status)
		if err != nil {
			return store.Translate(err)
		}
		if status != "active" {
			return errReconnect
		}
		if token, err = b.Box.Open(access, "hcb_connections/"+id+"/access"); err == nil && token != refused && time.Until(expires) > time.Minute {
			return nil
		}
		old, err := b.Box.Open(refresh, "hcb_connections/"+id+"/refresh")
		if err != nil {
			dead = err
		} else if fresh, err = b.HCB.Refresh(ctx, old); err != nil {
			if he, ok := errors.AsType[*hcb.Error](err); !ok || he.Code != "invalid_grant" {
				return fmt.Errorf("refresh the HCB token: %w", err)
			}
			dead = err
		}
		if dead != nil {
			_, err := tx.Exec(ctx, "UPDATE hcb_connections SET status = 'invalid', last_error = $2, updated_at = now() WHERE id = $1", id, dead.Error())
			return err
		}
		return b.saveToken(ctx, tx, id, fresh)
	})
	if dead != nil {
		b.Log.Error("an HCB connection stopped working", "connection", id, "err", dead)
		return "", errReconnect
	}
	if fresh == nil {
		return token, err
	}
	// The old pair is dead at HCB. Try hard to keep the new one.
	ctx, done := b.Grace.Record(ctx)
	defer done()
	for i := 0; err != nil && i < 5; i++ {
		b.Log.Error("new HCB tokens could not be saved; trying again", "connection", id, "err", err)
		time.Sleep(time.Duration(i+1) * 200 * time.Millisecond)
		err = b.saveToken(ctx, b.Store.Pool, id, fresh)
	}
	return fresh.Access, err
}

func (b *Billing) saveToken(ctx context.Context, db store.DB, id string, t *hcb.Token) error {
	access, refresh, err := b.seal(id, t)
	if err != nil {
		return err
	}
	_, err = db.Exec(ctx, `UPDATE hcb_connections SET access_token = $2, refresh_token = $3, access_expires_at = $4, last_error = '', updated_at = now()
		WHERE id = $1`, id, access, refresh, t.Expires)
	return err
}

// call runs f with an access token, and once more with a new one if HCB
// refuses the first.
func (b *Billing) call(ctx context.Context, connection string, f func(access string) error) error {
	access, err := b.accessToken(ctx, connection, "")
	if err != nil {
		return errors.Join(errNoToken, err)
	}
	err = f(access)
	if he, ok := errors.AsType[*hcb.Error](err); !ok || he.Status != 401 {
		return err
	}
	if access, err = b.accessToken(ctx, connection, access); err != nil {
		return errors.Join(errNoToken, err)
	}
	return f(access)
}

// members lists the organizations of a token's user, and whether that person
// can pay from each of them.
func (b *Billing) members(ctx context.Context, p Purpose, access string) ([]hcb.Member, error) {
	if p == PurposeLedger { // it only reads, so the role does not matter
		orgs, err := b.HCB.Organizations(ctx, access)
		out := make([]hcb.Member, len(orgs))
		for i, o := range orgs {
			out[i] = hcb.Member{Org: o, Problem: hcb.Receiver}
		}
		return out, err
	}
	out, err := b.HCB.Memberships(ctx, access)
	for i := range out {
		if out[i].Is(b.ParentOrg) {
			out[i].Problem = hcb.Receiver
		}
	}
	return out, err
}

// refreshServiceOrgs learns about organizations that a service user joined or
// left, or where the user's role changed.
func (b *Billing) refreshServiceOrgs(ctx context.Context) error {
	rows, err := b.Store.Pool.Query(ctx, "SELECT id FROM hcb_connections WHERE purpose = 'service' AND status = 'active'")
	if err != nil {
		return err
	}
	ids, err := pgx.CollectRows(rows, pgx.RowTo[string])
	if err != nil {
		return err
	}
	for _, id := range ids {
		var orgs []hcb.Member
		err := b.call(ctx, id, func(access string) (err error) {
			orgs, err = b.members(ctx, PurposeService, access)
			return err
		})
		if err != nil {
			return err
		}
		if err := b.Store.InTx(ctx, func(tx pgx.Tx) error { return saveOrgs(ctx, tx, id, orgs) }); err != nil {
			return err
		}
	}
	return nil
}
