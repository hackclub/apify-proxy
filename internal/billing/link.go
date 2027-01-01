package billing

import (
	"context"
	"crypto/sha256"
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

// StartLink returns the HCB page where a person approves a connection. The
// account is only needed for PurposeTransfer.
func (b *Billing) StartLink(ctx context.Context, p Purpose, account string) (string, error) {
	scope, ok := scopes[p]
	if !ok {
		return "", ErrPurpose
	}
	var owner *string
	if p == PurposeTransfer {
		a, err := b.Store.Account(ctx, account)
		if err != nil {
			return "", err
		}
		if a.HCBOrgID == "" {
			return "", ErrNoOrg
		}
		owner = &a.ID
	}
	state, err := secret.Random(32)
	if err != nil {
		return "", err
	}
	_, err = b.Store.Pool.Exec(ctx, "INSERT INTO oauth_states (state_hash, purpose, account_id, expires_at) VALUES ($1, $2, $3, $4)",
		hash(state), p, owner, time.Now().Add(linkTTL))
	if err != nil {
		return "", err
	}
	return b.HCB.AuthorizeURL(scope, state), nil
}

// FinishLink stores the connection that a person approved, and returns the
// names of its organizations.
func (b *Billing) FinishLink(ctx context.Context, state, code string) ([]string, error) {
	var p Purpose
	var account *string
	// Deleting the state makes it work once.
	err := b.Store.Pool.QueryRow(ctx, "DELETE FROM oauth_states WHERE state_hash = $1 RETURNING CASE WHEN expires_at > now() THEN purpose ELSE '' END, account_id",
		hash(state)).Scan(&p, &account)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && p == "") {
		return nil, ErrBadState
	}
	if err != nil {
		return nil, err
	}
	token, err := b.HCB.Exchange(ctx, code)
	if err != nil {
		return nil, err
	}
	granted := strings.Fields(token.Scopes)
	for _, s := range strings.Fields(scopes[p]) {
		if !slices.Contains(granted, s) {
			return nil, ErrScopes
		}
	}
	orgs, err := b.HCB.Organizations(ctx, token.Access)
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
		orgs = slices.DeleteFunc(orgs, func(o hcb.Org) bool { return !o.Is(want) })
	}
	if len(orgs) == 0 {
		return nil, ErrWrongOrg
	}
	err = b.Store.InTx(ctx, func(tx pgx.Tx) error {
		// The new connection replaces older ones for the same use.
		_, err := tx.Exec(ctx, `UPDATE hcb_connections c SET status = 'removed', access_token = '', refresh_token = '', updated_at = now()
			WHERE purpose = $1 AND status <> 'removed' AND ($1 = 'service' OR EXISTS (
				SELECT 1 FROM hcb_connection_orgs o WHERE o.connection_id = c.id AND o.org_id = $2))`, p, orgs[0].ID)
		if err != nil {
			return err
		}
		var id string
		if err := tx.QueryRow(ctx, "SELECT gen_random_uuid()").Scan(&id); err != nil {
			return err
		}
		access, refresh, err := b.seal(id, token)
		if err != nil {
			return err
		}
		_, err = tx.Exec(ctx, `INSERT INTO hcb_connections (id, purpose, access_token, refresh_token, access_expires_at, scopes)
			VALUES ($1, $2, $3, $4, $5, $6)`, id, p, access, refresh, token.Expires, token.Scopes)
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

func saveOrgs(ctx context.Context, tx pgx.Tx, connection string, orgs []hcb.Org) error {
	if _, err := tx.Exec(ctx, "DELETE FROM hcb_connection_orgs WHERE connection_id = $1", connection); err != nil {
		return err
	}
	for _, o := range orgs {
		if _, err := tx.Exec(ctx, "INSERT INTO hcb_connection_orgs (connection_id, org_id, slug, name) VALUES ($1, $2, $3, $4)", connection, o.ID, o.Slug, o.Name); err != nil {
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

// connection finds the newest working connection for an organization.
func (b *Billing) connection(ctx context.Context, p Purpose, org string) (id string, found hcb.Org, err error) {
	err = b.Store.Pool.QueryRow(ctx, `SELECT c.id, o.org_id, o.slug, o.name FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
		WHERE c.status = 'active' AND c.purpose IN ($1, 'service') AND (o.org_id = $2 OR o.slug = $2)
		ORDER BY c.purpose = 'service', c.created_at DESC LIMIT 1`, p, org).Scan(&id, &found.ID, &found.Slug, &found.Name)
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

// refreshServiceOrgs learns about organizations that a service user joined or
// left.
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
		var orgs []hcb.Org
		err := b.call(ctx, id, func(access string) (err error) {
			orgs, err = b.HCB.Organizations(ctx, access)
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
