package admin

import (
	"encoding/json"
	"net/http"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/hcb"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

// family is an SQL condition: what belongs to the account a or to one of its
// one-off tokens.
const family = `account_id IN (SELECT id FROM accounts WHERE id = a.id OR pool_id = a.id)`

const accountSQL = `SELECT a.id::text, a.name, coalesce(a.hcb_org_id, '') AS hcb_org_id, a.status, a.suspended_reason, a.spend_limit_micros, a.run_max_micros,
	a.cache_ttl_seconds, a.created_at, a.token_org_id IS NOT NULL AS holds_tokens,
	coalesce((SELECT o.name FROM hcb_connection_orgs o WHERE o.org_id = a.hcb_org_id OR o.slug = a.hcb_org_id LIMIT 1), '') AS hcb_org_name,
	(SELECT coalesce(sum(amount_micros), 0)::bigint FROM ledger_entries WHERE account_id = a.id) AS balance_micros,
	(SELECT coalesce(sum(` + runs.Spend + `), 0)::bigint
		FROM runs WHERE ` + family + ` AND counted_at >= date_trunc('month', now(), 'UTC')) AS month_spend_micros,
	(SELECT count(*) FROM runs WHERE ` + family + ` AND state <> 'start_failed') AS runs,
	(SELECT count(*) FROM cache_events WHERE ` + family + `) AS cache_hits,
	(SELECT coalesce(sum(r.cost_micros), 0)::bigint FROM (SELECT run_id FROM cache_events WHERE ` + family + `) e JOIN runs r ON r.id = e.run_id
		WHERE r.apify_status = 'SUCCEEDED') AS saved_micros,
	EXISTS (SELECT 1 FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
		WHERE c.status = 'active' AND c.purpose IN ('transfer', 'service') AND o.can_pay AND (o.org_id = a.hcb_org_id OR o.slug = a.hcb_org_id)) AS linked
	FROM accounts a WHERE a.pool_id IS NULL`

func (s *server) accounts(r *http.Request) (any, error) {
	return s.list(r, accountSQL+" ORDER BY a.name")
}

func (s *server) account(r *http.Request) (any, error) { return s.accountByID(r, r.PathValue("id")) }

func (s *server) accountByID(r *http.Request, id string) (any, error) {
	v, err := s.list(r, accountSQL+" AND a.id::text = $1", id)
	if err != nil {
		return nil, err
	}
	if o, ok := v.(object); ok {
		if items, ok := o["items"].([]map[string]any); ok && len(items) == 1 {
			return items[0], nil
		}
	}
	return nil, store.ErrNotFound
}

func (s *server) overview(r *http.Request) (any, error) {
	v, err := s.accounts(r)
	if err != nil {
		return nil, err
	}
	accounts, _ := v.(object)
	var unattributed, problems, transfers, unclear int
	var ledger bool
	err = s.Store.Pool.QueryRow(r.Context(), `SELECT
		(SELECT count(*) FROM unattributed_runs WHERE resolved_at IS NULL),
		(SELECT count(*) FROM runs WHERE problem <> ''),
		(SELECT count(*) FROM hcb_transfers WHERE attention <> ''),
		(SELECT count(DISTINCT account_id) FROM runs WHERE payer_org_id IS NULL),
		EXISTS (SELECT 1 FROM hcb_connections c JOIN hcb_connection_orgs o ON o.connection_id = c.id
			WHERE c.status = 'active' AND c.purpose IN ('ledger', 'service') AND (o.org_id = $1 OR o.slug = $1))`, s.Billing.ParentOrg).
		Scan(&unattributed, &problems, &transfers, &unclear, &ledger)
	if err != nil {
		return nil, err
	}
	return object{
		"accounts": accounts["items"], "billing_enabled": s.Billing.Enabled, "ledger_connected": ledger,
		"unattributed_runs": unattributed, "problem_runs": problems, "transfers_needing_attention": transfers, "accounts_with_unclear_runs": unclear,
		"default_run_max_usd": money.USD(s.DefaultRunMaxMicros), "default_spend_limit_usd": money.USD(s.DefaultSpendLimitMicros),
	}, nil
}

type accountInput struct {
	Name string `json:"name"`
	// HCBOrgID is one of the operator's own HCB organizations. Without it an
	// account keeps the one it has.
	HCBOrgID   *string `json:"hcb_org_id"`
	SpendLimit *string `json:"spend_limit_usd"`
	RunMax     *string `json:"run_max_usd"`
	CacheTTL   *int64  `json:"cache_ttl_seconds"`
}

func (in *accountInput) settings(spendLimit int64) (store.NewAccount, error) {
	n := store.NewAccount{Name: strings.TrimSpace(in.Name), SpendLimitMicros: spendLimit, CacheTTLSeconds: in.CacheTTL}
	if n.Name == "" || len(n.Name) > 200 {
		return n, bad("name is required")
	}
	if in.SpendLimit != nil {
		v, err := money.ParseUSD(*in.SpendLimit)
		if err != nil {
			return n, bad("spend_limit_usd must be a USD amount such as 50")
		}
		n.SpendLimitMicros = v
	}
	if in.RunMax != nil {
		v, err := money.ParseUSD(*in.RunMax)
		if err != nil || v == 0 {
			return n, bad("run_max_usd must be a positive USD amount such as 5")
		}
		n.RunMaxMicros = &v
	}
	if in.CacheTTL != nil && !validTTL(*in.CacheTTL) {
		return n, bad("cache_ttl_seconds must be from 0 to 31536000")
	}
	return n, nil
}

// payer is an organization that the signed-in operator may pay from.
type payer struct {
	by      *billing.Session
	org     *hcb.Org
	working string
}

// payer checks the organization that an account is to draw on. A new choice
// takes an operator who is signed in with HCB and may spend its money right
// now. It returns nil when the account keeps the one that it has, or none.
func (s *server) payer(r *http.Request, want *string, have string) (*payer, error) {
	if want == nil || strings.TrimSpace(*want) == "" || strings.TrimSpace(*want) == have {
		return nil, nil
	}
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	org, err := s.Billing.Payer(r.Context(), by, strings.TrimSpace(*want))
	if err != nil {
		return nil, err
	}
	return &payer{by, org, s.Billing.Working(r.Context(), org.ID)}, nil
}

func validTTL(n int64) bool { return n >= 0 && n <= 31536000 }

func (s *server) createAccount(r *http.Request) (any, error) {
	var in accountInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	n, err := in.settings(s.DefaultSpendLimitMicros)
	if err != nil {
		return nil, err
	}
	p, err := s.payer(r, in.HCBOrgID, "")
	if err != nil {
		return nil, err
	}
	var a *store.Account
	err = s.Store.InTx(r.Context(), func(tx pgx.Tx) error {
		if p != nil {
			n.HCBOrgID = p.org.ID
			if err := s.Billing.Connect(r.Context(), tx, p.by, p.org, p.working); err != nil {
				return err
			}
		}
		a, err = store.InsertAccount(r.Context(), tx, n)
		return err
	})
	if err != nil || a == nil {
		return nil, err
	}
	return s.accountByID(r, a.ID)
}

func (s *server) updateAccount(r *http.Request) (any, error) {
	old, err := s.Store.Account(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var in accountInput
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	n, err := in.settings(old.SpendLimitMicros)
	if err != nil {
		return nil, err
	}
	p, err := s.payer(r, in.HCBOrgID, old.HCBOrgID)
	if err != nil {
		return nil, err
	}
	err = s.Store.InTx(r.Context(), func(tx pgx.Tx) error {
		// The lock keeps starts and bills of the account out until the end.
		a, err := store.LockAccount(r.Context(), tx, old.ID)
		if err != nil {
			return err
		}
		n.HCBOrgID = a.HCBOrgID
		if in.SpendLimit == nil {
			n.SpendLimitMicros = a.SpendLimitMicros
		}
		switch {
		case p != nil:
			n.HCBOrgID = p.org.ID
			if err := s.Billing.Connect(r.Context(), tx, p.by, p.org, p.working); err != nil {
				return err
			}
		case in.HCBOrgID != nil && strings.TrimSpace(*in.HCBOrgID) != a.HCBOrgID:
			if strings.TrimSpace(*in.HCBOrgID) != "" {
				return &problem{http.StatusConflict, "somebody else changed the organization at the same time; look at the account again"}
			}
			n.HCBOrgID = ""
		}
		if n.HCBOrgID != a.HCBOrgID {
			if a.TokenOrgID != "" {
				return bad("this account holds the one-off tokens of its organization, so the organization cannot change")
			}
			// Old accounts can have the slug of the same organization.
			switch {
			case a.HCBOrgID == "":
				err = s.Billing.Join(r.Context(), tx, a.ID, p.org)
			case p == nil || !p.org.Is(a.HCBOrgID):
				err = s.Billing.Leave(r.Context(), tx, a.ID)
			}
			if err != nil {
				return err
			}
		}
		if _, err = store.UpdateAccount(r.Context(), tx, a.ID, n); err != nil || n.HCBOrgID == a.HCBOrgID || n.HCBOrgID == "" {
			return err
		}
		return s.Runs.Attribute(r.Context(), tx, a.ID, false, "", a.HCBOrgID, p.org.ID, p.org.Slug)
	})
	if err != nil {
		return nil, err
	}
	return s.accountByID(r, old.ID)
}

func (s *server) keys(r *http.Request) (any, error) {
	if _, err := s.Store.Account(r.Context(), r.PathValue("id")); err != nil {
		return nil, err
	}
	return s.list(r, s.keySQL()+" WHERE a.id::text = $1 ORDER BY k.created_at DESC", r.PathValue("id"))
}

// createKey is the only answer that ever contains a key.
func (s *server) createKey(r *http.Request) (any, error) {
	var in struct {
		Name     string      `json:"name"`
		CacheTTL *int64      `json:"cache_ttl_seconds"`
		Max      json.Number `json:"max_limit_usd"`
		RunMax   json.Number `json:"per_run_limit_usd"`
		Hours    json.Number `json:"expires_in_hours"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.Name = strings.TrimSpace(in.Name); in.Name == "" {
		return nil, bad("name is required")
	}
	if in.CacheTTL != nil && !validTTL(*in.CacheTTL) {
		return nil, bad("cache_ttl_seconds must be from 0 to 31536000")
	}
	a, err := s.Store.Account(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	n, err := tokens.Ask{Name: in.Name, Max: in.Max, RunMax: in.RunMax, Hours: in.Hours}.Key(a.ID)
	if err != nil {
		return nil, err
	}
	n.CacheTTLSeconds = in.CacheTTL
	k, plain, err := store.IssueKey(r.Context(), s.Store.Pool, n)
	if err != nil {
		return nil, err
	}
	return object{"id": k.ID, "name": k.Name, "key": plain}, nil
}

func (s *server) ledger(r *http.Request) (any, error) {
	return s.list(r, `SELECT l.id, l.kind, l.amount_micros, l.note, l.created_at, coalesce(r.apify_run_id, '') AS run_id, coalesce(l.transfer_id::text, '') AS transfer_id
		FROM ledger_entries l LEFT JOIN runs r ON r.id = l.run_id WHERE l.account_id::text = $1 ORDER BY l.id DESC LIMIT 200`, r.PathValue("id"))
}

func (s *server) addEntry(r *http.Request) (any, error) {
	var in struct {
		Kind   string `json:"kind"`
		Amount string `json:"amount_usd"`
		Note   string `json:"note"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	amount, err := money.ParseUSD(in.Amount)
	if err != nil || amount == 0 {
		return nil, bad("amount_usd must be a positive USD amount")
	}
	if strings.TrimSpace(in.Note) == "" {
		return nil, bad("note is required")
	}
	switch in.Kind {
	case "charge":
	case "credit":
		amount = -amount
	default:
		return nil, bad("kind must be charge or credit")
	}
	a, err := s.Store.Account(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	_, err = s.Store.Pool.Exec(r.Context(), "INSERT INTO ledger_entries (account_id, kind, amount_micros, note) VALUES ($1, $2, $3, $4)", a.ID, in.Kind, amount, in.Note)
	return object{}, err
}

const runColumns = `SELECT coalesce(r.apify_run_id, '') AS id, r.actor_id, r.state, r.apify_status AS status, r.reserved_micros, r.cost_micros, r.started_at, r.created_at,
	r.check_at IS NULL AND r.state = 'finished' AS settled, r.problem, r.last_error, coalesce(r.parent_run_id, '') AS parent_run_id,
	a.id::text AS account_id, a.name AS account, coalesce(k.name, '') AS key_name
	FROM runs r JOIN accounts o ON o.id = r.account_id JOIN accounts a ON a.id = coalesce(o.pool_id, o.id) LEFT JOIN api_keys k ON k.id = r.api_key_id `

func (s *server) accountRuns(r *http.Request) (any, error) {
	return s.list(r, runColumns+"WHERE a.id::text = $1 ORDER BY r.created_at DESC LIMIT 200", r.PathValue("id"))
}

func (s *server) problemRuns(r *http.Request) (any, error) {
	return s.list(r, runColumns+"WHERE r.problem <> '' ORDER BY r.created_at LIMIT 200")
}

func (s *server) unattributed(r *http.Request) (any, error) {
	return s.list(r, `SELECT apify_run_id AS id, actor_id, parent_run_id, started_at, cost_micros, seen_at FROM unattributed_runs
		WHERE resolved_at IS NULL ORDER BY seen_at LIMIT 200`)
}

func (s *server) transfers(r *http.Request) (any, error) {
	return s.list(r, `SELECT t.id::text, a.id::text AS account_id, a.name AS account, t.amount_cents, t.state, t.attempts, t.next_attempt_at, t.attention, t.last_error,
		t.token, coalesce(t.hcb_transfer_id, '') AS hcb_transfer_id, t.remote_status, t.created_at, t.sent_at, t.completed_at
		FROM hcb_transfers t JOIN accounts a ON a.id = t.account_id
		WHERE ($1 = '' OR t.attention <> '') AND ($2 = '' OR a.id::text = $2) ORDER BY t.created_at DESC LIMIT 200`,
		r.URL.Query().Get("attention"), r.URL.Query().Get("account"))
}

func (s *server) connections(r *http.Request) (any, error) {
	return s.list(r, `SELECT c.id::text, c.purpose, c.status, c.last_error, c.created_at, c.updated_at,
		coalesce((SELECT string_agg(o.name, ', ' ORDER BY o.name) FROM hcb_connection_orgs o WHERE o.connection_id = c.id), '') AS organizations
		FROM hcb_connections c WHERE c.status <> 'removed'
		AND EXISTS (SELECT 1 FROM hcb_connection_orgs o WHERE o.connection_id = c.id) ORDER BY c.created_at DESC`)
}

func (s *server) grants(r *http.Request) (any, error) {
	return s.list(r, `SELECT kind, resource_id, created_at FROM resource_grants WHERE account_id::text = $1 AND kind IN ('actor', 'task') ORDER BY created_at`, r.PathValue("id"))
}

// addGrant lets an account use a private Actor or a saved task of the shared
// Apify account.
func (s *server) addGrant(r *http.Request) (any, error) {
	var in struct {
		Kind     string `json:"kind"`
		Resource string `json:"resource"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	if in.Resource == "" {
		return nil, bad("resource is required")
	}
	a, err := s.Store.Account(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	var id string
	switch in.Kind {
	case tenant.GrantActor:
		var actor *apify.Actor
		if actor, err = s.Client.Actor(r.Context(), in.Resource); err == nil && actor != nil {
			id = actor.ID
		}
	case tenant.GrantTask:
		var task *apify.Task
		if task, err = s.Client.Task(r.Context(), in.Resource); err == nil && task != nil {
			id = task.ID
		}
	default:
		return nil, bad("kind must be actor or task")
	}
	if err != nil {
		return nil, err
	}
	return object{"resource_id": id}, tenant.Grant(r.Context(), s.Store.Pool, a.ID, in.Kind, id)
}
