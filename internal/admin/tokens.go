package admin

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strconv"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/approve"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

// --- Choosing HCB organizations ---

// The operator signs in with HCB once, adds organizations, and then picks them
// from a list wherever something needs a payer. Nobody types an ID.

// session returns the browser's HCB session, which is nil without one.
func (s *server) session(r *http.Request) (*billing.Session, error) {
	c, err := r.Cookie(approve.CookieName(s.PublicURL, ""))
	if err != nil {
		return nil, nil
	}
	return s.Billing.Session(r.Context(), c.Value, "")
}

func (s *server) hcbStatus(r *http.Request) (any, error) {
	v, err := s.list(r, `SELECT DISTINCT ON (o.name, o.org_id) o.org_id AS id, o.slug, o.name, c.status FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
		WHERE c.status <> 'removed' AND c.purpose IN ('transfer', 'service') AND o.can_pay ORDER BY o.name, o.org_id, c.status = 'active' DESC`)
	if err != nil {
		return nil, err
	}
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	items, _ := v.(object)
	out := object{"configured": s.Billing.Configured(), "signed_in": by.SignedIn(), "organizations": items["items"], "choices": []any{}, "error": ""}
	if !by.SignedIn() {
		return out, nil
	}
	// What somebody connected earlier pays for what it was chosen for. To
	// choose it again takes a person who may pay from it now.
	all, err := s.Tokens.Organizations(r.Context(), by)
	if errors.Is(err, billing.ErrSignedOut) {
		out["signed_in"] = false
		return out, nil
	}
	if err != nil {
		words, ok := tokens.Explain(err)
		if !ok {
			return nil, err
		}
		out["error"] = words
		return out, nil
	}
	out["choices"] = append([]map[string]any{}, slices.DeleteFunc(all, func(m map[string]any) bool { return m["problem"] != "" })...)
	return out, nil
}

func (s *server) hcbSignIn(r *http.Request) (any, error) {
	secret, page, err := s.Billing.StartSession(r.Context(), "")
	if err != nil {
		return nil, err
	}
	return withCookie{object{"url": page}, approve.Cookie(s.PublicURL, "", secret)}, nil
}

func (s *server) hcbSignOut(r *http.Request) (any, error) {
	by, err := s.session(r)
	if err == nil && by != nil {
		err = s.Billing.EndSession(r.Context(), by)
	}
	return withCookie{object{}, approve.Cookie(s.PublicURL, "", "")}, err
}

func (s *server) hcbOrganizations(r *http.Request) (any, error) {
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	all, err := s.Tokens.Organizations(r.Context(), by)
	return object{"items": all}, err
}

// hcbConnect makes an organization available as a payer.
func (s *server) hcbConnect(r *http.Request) (any, error) {
	var in struct {
		ID string `json:"hcb_org_id"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	org, err := s.Billing.Payer(r.Context(), by, in.ID)
	if err != nil {
		return nil, err
	}
	err = s.Store.InTx(r.Context(), func(tx pgx.Tx) error { return s.Billing.Connect(r.Context(), tx, by, org, "") })
	return object{"id": org.ID, "name": org.Name}, err
}

// --- Limited tokens ---

// keySQL lists keys. What is left counts as nothing when not even the smallest
// run can start with it.
func (s *server) keySQL() string {
	least := strconv.FormatInt(s.Runs.LeastReserve(), 10)
	return `SELECT k.id::text, a.id::text AS account_id, a.name AS account, k.name, k.key_hint AS hint, k.cache_ttl_seconds, k.max_spend_micros, k.run_max_micros,
	k.expires_at, k.created_at, k.last_used_at, k.revoked_at, u.spent_micros, b.unbilled_micros,
	CASE WHEN k.max_spend_micros IS NOT NULL THEN greatest(0, k.max_spend_micros - u.total_micros) END AS left_micros, u.total_micros - u.spent_micros AS held_micros,
	CASE WHEN k.revoked_at IS NOT NULL THEN 'revoked' WHEN k.expires_at <= now() THEN 'expired'
		WHEN u.total_micros > k.max_spend_micros - ` + least + ` THEN 'exhausted' WHEN a.status = 'suspended' THEN 'suspended'
		WHEN m.spent > a.spend_limit_micros - ` + least + ` THEN 'monthly_limit_reached' ELSE 'active' END AS status
	FROM api_keys k JOIN accounts o ON o.id = k.account_id JOIN accounts a ON a.id = coalesce(o.pool_id, o.id)
	CROSS JOIN LATERAL (SELECT coalesce(sum(` + runs.Spend + `), 0)::bigint AS spent FROM runs WHERE ` + family + `
		AND counted_at >= date_trunc('month', now(), 'UTC')) m
	CROSS JOIN LATERAL (SELECT coalesce(-sum(l.amount_micros), 0)::bigint AS unbilled_micros FROM ledger_entries l JOIN runs r ON r.id = l.run_id WHERE r.api_key_id = k.id AND l.kind = 'excess') b
	CROSS JOIN LATERAL (SELECT coalesce(sum(` + runs.Known + `), 0)::bigint AS spent_micros, coalesce(sum(` + runs.Spend + `), 0)::bigint AS total_micros
		FROM runs WHERE api_key_id = k.id) u`
}

func (s *server) listTokens(r *http.Request) (any, error) {
	return s.list(r, s.keySQL()+" WHERE k.max_spend_micros IS NOT NULL OR a.token_org_id IS NOT NULL ORDER BY k.created_at DESC LIMIT 200")
}

// createToken makes a token in one step. Like createKey, it shows it once.
func (s *server) createToken(r *http.Request) (any, error) {
	var in struct {
		tokens.Ask
		Org string `json:"hcb_org_id"`
		// Monthly raises the limit that all tokens of the organization share.
		Monthly json.Number `json:"monthly_limit_usd"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.Org == "" {
		return nil, &problem{http.StatusBadRequest, "select the HCB organization that pays"}
	}
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	c, err := s.Tokens.Create(r.Context(), by, in.Org, in.Ask, in.Monthly)
	if err != nil {
		return nil, err
	}
	out := object{"id": c.ID, "account_id": c.Account, "name": c.Name, "key": c.Plain, "organization": c.OrgName, "max_limit_usd": in.Max}
	if c.RaisedToMicros > 0 {
		out["account_limit_raised_to_usd"] = money.USD(c.RaisedToMicros)
	}
	return out, nil
}
