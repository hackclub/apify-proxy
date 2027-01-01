// Package fakehcb is an in-memory imitation of the HCB API for tests.
package fakehcb

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"html"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Credentials of the OAuth application.
const (
	ClientID     = "client-example"
	ClientSecret = "client-secret-example"
)

// Org is an organization.
type Org struct {
	ID, Slug, Name string
	// Parent is the ID of the organization above it.
	Parent             string
	Frozen, Playground bool
	BalanceCents       int64
}

// Roles of a user in an organization.
const (
	Manager = "manager"
	Member  = "member"
	Reader  = "reader"
)

// Transfer is money moved between two organizations.
type Transfer struct {
	ID, From, To, Name, Status string
	Cents                      int64
	Date                       time.Time
}

type token struct {
	user    string
	scopes  []string
	expires time.Time
	// challenge is the PKCE challenge that a code belongs to.
	challenge string
}

// Server is the fake.
type Server struct {
	*httptest.Server
	mu        sync.Mutex
	n         int
	orgs      []Org
	members   map[string][]string // user to organization IDs
	roles     map[string]string   // user and organization ID to role, manager by default
	codes     map[string]token
	access    map[string]token
	refresh   map[string]token
	transfers []*Transfer
	refreshes int
	posts     int

	// Intercept runs first. Returning true means it answered.
	Intercept func(w http.ResponseWriter, r *http.Request) bool
	// AfterTransfer runs once a transfer exists. Returning true means it
	// answered, which imitates an answer lost on the way.
	AfterTransfer func(w http.ResponseWriter) bool
	// Status is the status of new transfers, completed by default.
	Status string
	// Admins are users that HCB marks as its own staff. That gives no rights to
	// apps with restricted scopes.
	Admins map[string]bool
	// User is who sits at the browser that opens the page for approval.
	User string
}

// New starts a fake with a parent and two child organizations. The user
// "owner" belongs to both children, "parent" to the parent, "service" to all.
func New(t testing.TB) *Server {
	s := &Server{
		orgs: []Org{{ID: "org_parent", Slug: "parent-example", Name: "Parent Example", BalanceCents: 1_000_000}, {ID: "org_child1", Slug: "child-one", Name: "Child One", BalanceCents: 50_000},
			{ID: "org_child2", Slug: "child-two", Name: "Child Two", BalanceCents: 300}},
		members: map[string][]string{
			"owner": {"org_child1", "org_child2"}, "parent": {"org_parent"}, "service": {"org_parent", "org_child1", "org_child2"}, "nobody": {},
		},
		roles: map[string]string{}, User: "owner", codes: map[string]token{}, access: map[string]token{}, refresh: map[string]token{},
	}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Change sets hooks while the fake is in use.
func (s *Server) Change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *Server) id(prefix string) string {
	s.n++
	return fmt.Sprintf("%s-%06d-example", prefix, s.n)
}

// Approve imitates a user who accepts the scopes, and returns the code.
func (s *Server) Approve(user, scopes string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	code := s.id("code")
	s.codes[code] = token{user: user, scopes: strings.Fields(scopes)}
	return code
}

// AddOrg adds an organization, and a user with a role in it.
func (s *Server) AddOrg(o Org, user, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.orgs = append(s.orgs, o)
	s.members[user] = append(s.members[user], o.ID)
	s.roles[user+" "+o.ID] = role
}

// SetRole changes the role of a user.
func (s *Server) SetRole(user, org, role string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.roles[user+" "+org] = role
}

func (s *Server) role(user, org string) string {
	if r := s.roles[user+" "+org]; r != "" {
		return r
	}
	return Manager
}

// Authorize imitates a user who approves at the page of an authorize URL. It
// returns the address that HCB sends the browser to.
func (s *Server) Authorize(raw, user string) string {
	u, err := url.Parse(raw)
	if err != nil {
		return ""
	}
	q := u.Query()
	s.mu.Lock()
	defer s.mu.Unlock()
	code := s.id("code")
	s.codes[code] = token{user: user, scopes: strings.Fields(q.Get("scope")), challenge: q.Get("code_challenge")}
	return q.Get("redirect_uri") + "?" + url.Values{"code": {code}, "state": {q.Get("state")}}.Encode()
}

// authorizePage is where a browser lands.
func (s *Server) authorizePage(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	user := s.User
	s.mu.Unlock()
	q := r.URL.Query()
	deny := q.Get("redirect_uri") + "?" + url.Values{"error": {"access_denied"}, "state": {q.Get("state")}}.Encode()
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = fmt.Fprintf(w, `<!doctype html><html lang="en"><title>HCB example</title><link rel="icon" href="data:,"><h1>Authorize the app?</h1><a id="authorize" href="%s">Authorize</a> <a id="deny" href="%s">Deny</a></html>`,
		html.EscapeString(s.Authorize(r.URL.String(), user)), html.EscapeString(deny))
}

// ExpireAccess makes every access token invalid before its announced time.
func (s *Server) ExpireAccess() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access = map[string]token{}
}

// RevokeAll removes every token.
func (s *Server) RevokeAll() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.access, s.refresh = map[string]token{}, map[string]token{}
}

// Refreshes counts successful token refreshes.
func (s *Server) Refreshes() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.refreshes
}

// Posts counts transfer requests, accepted or not.
func (s *Server) Posts() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.posts
}

// Transfers returns copies of all transfers.
func (s *Server) Transfers() []Transfer {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Transfer, 0, len(s.transfers))
	for _, t := range s.transfers {
		out = append(out, *t)
	}
	return out
}

// Add creates a transfer outside the service.
func (s *Server) Add(from, to, name string, cents int64, date time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.transfers = append(s.transfers, &Transfer{ID: s.id("xfr"), From: from, To: to, Name: name, Cents: cents, Status: "completed", Date: date})
}

// Edit changes every transfer.
func (s *Server) Edit(f func(*Transfer)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, t := range s.transfers {
		f(t)
	}
}

func reply(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// Fail writes an upstream-shaped error.
func Fail(w http.ResponseWriter, status int, code string) {
	reply(w, status, map[string]any{"error": code, "messages": []string{"example"}})
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	intercept := s.Intercept
	if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/transfers") {
		s.posts++
	}
	s.mu.Unlock()
	if intercept != nil && intercept(w, r) {
		return
	}
	if r.URL.Path == "/api/v4/oauth/authorize" {
		s.authorizePage(w, r)
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if r.URL.Path == "/api/v4/oauth/token" {
		s.oauth(w, r)
		return
	}
	t, ok := s.access[strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer ")]
	if !ok || time.Now().After(t.expires) {
		Fail(w, 401, "invalid_auth")
		return
	}
	seg := append(strings.Split(strings.Trim(r.URL.Path, "/"), "/"), "", "", "")
	need := func(scope string) bool {
		if !slices.Contains(t.scopes, scope) {
			Fail(w, 403, "not_authorized")
			return false
		}
		return true
	}
	switch {
	case seg[2] == "user" && seg[3] == "organizations":
		if need("organizations:read") {
			out := []any{}
			for _, id := range s.members[t.user] {
				out = append(out, s.membership(t.user, id, strings.Split(r.URL.Query().Get("expand"), ",")))
			}
			reply(w, 200, out)
		}
	case seg[2] == "organizations" && seg[4] == "transfers" && r.Method == http.MethodPost:
		if need("transfers:write") {
			s.transfer(w, r, t.user, seg[3])
		}
	case seg[2] == "organizations" && seg[4] == "transactions":
		if need("ledgers:read") {
			s.list(w, r, t.user, seg[3])
		}
	case seg[2] == "transactions":
		if need("ledgers:read") {
			for _, x := range s.transfers {
				if x.ID+"_in" == seg[3] && (slices.Contains(s.members[t.user], x.To)) {
					reply(w, 200, s.transaction(x, x.To))
					return
				}
			}
			Fail(w, 404, "resource_not_found")
		}
	default:
		Fail(w, 404, "resource_not_found")
	}
}

func (s *Server) describe(id string) map[string]any {
	for _, o := range s.orgs {
		if o.ID == id || o.Slug == id {
			return map[string]any{"id": o.ID, "slug": o.Slug, "name": o.Name}
		}
	}
	return nil
}

// membership describes an organization to one of its people.
func (s *Server) membership(user, id string, expand []string) map[string]any {
	m := map[string]any{}
	maps.Copy(m, s.describe(id))
	for _, o := range s.orgs {
		if o.ID != id {
			continue
		}
		m["parent_id"], m["financially_frozen"], m["playground_mode"] = nil, o.Frozen, o.Playground
		if o.Parent != "" {
			m["parent_id"] = o.Parent
		}
		if slices.Contains(expand, "balance_cents") {
			m["balance_cents"] = o.BalanceCents
		}
	}
	if slices.Contains(expand, "users") {
		users := []any{map[string]any{"id": "usr_other", "name": "Someone Else", "admin": false, "role": Manager}}
		if r := s.role(user, id); r != "" {
			// Only the token's own user has a birthday, here an empty one.
			users = append(users, map[string]any{"id": "usr_" + user, "name": user, "admin": s.Admins[user], "role": r, "birthday": nil})
		}
		m["users"] = users
	}
	return m
}

func (s *Server) oauth(w http.ResponseWriter, r *http.Request) {
	if r.FormValue("client_id") != ClientID || r.FormValue("client_secret") != ClientSecret {
		reply(w, 401, map[string]string{"error": "invalid_client"})
		return
	}
	from, key := s.codes, r.FormValue("code")
	if r.FormValue("grant_type") == "refresh_token" {
		from, key = s.refresh, r.FormValue("refresh_token")
	}
	t, ok := from[key]
	sum := sha256.Sum256([]byte(r.FormValue("code_verifier")))
	if !ok || (t.challenge != "" && t.challenge != base64.RawURLEncoding.EncodeToString(sum[:])) {
		reply(w, 400, map[string]string{"error": "invalid_grant"})
		return
	}
	delete(from, key)
	t.challenge = ""
	if r.FormValue("grant_type") == "refresh_token" {
		s.refreshes++
	}
	t.expires = time.Now().Add(2 * time.Hour)
	a, f := s.id("hcb-access"), s.id("hcb-refresh")
	s.access[a], s.refresh[f] = t, t
	reply(w, 200, map[string]any{"access_token": a, "refresh_token": f, "expires_in": 7200, "token_type": "Bearer", "scope": strings.Join(t.scopes, " ")})
}

// manages reports whether a user manages an organization or one above it.
func (s *Server) manages(user, org string) bool {
	for range len(s.orgs) {
		if slices.Contains(s.members[user], org) && s.role(user, org) == Manager {
			return true
		}
		i := slices.IndexFunc(s.orgs, func(o Org) bool { return o.ID == org })
		if i < 0 || s.orgs[i].Parent == "" {
			return false
		}
		org = s.orgs[i].Parent
	}
	return false
}

func (s *Server) transfer(w http.ResponseWriter, r *http.Request, user, from string) {
	var in struct {
		To    string `json:"to_organization_id"`
		Cents int64  `json:"amount_cents"`
		Name  string `json:"name"`
	}
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		Fail(w, 400, "invalid_operation")
		return
	}
	src, dst := s.describe(from), s.describe(in.To)
	if src == nil || dst == nil {
		Fail(w, 404, "resource_not_found")
		return
	}
	if !s.manages(user, src["id"].(string)) {
		Fail(w, 403, "not_authorized")
		return
	}
	status := s.Status
	if status == "" {
		status = "completed"
	}
	x := &Transfer{ID: s.id("xfr"), From: src["id"].(string), To: dst["id"].(string), Name: in.Name, Cents: in.Cents, Status: status, Date: time.Now()}
	s.transfers = append(s.transfers, x)
	if after := s.AfterTransfer; after != nil && after(w) {
		return
	}
	reply(w, 201, s.transferJSON(x))
}

func (s *Server) transferJSON(x *Transfer) map[string]any {
	return map[string]any{"id": x.ID, "memo": "Transfer", "reason": x.Name, "status": x.Status, "amount_cents": x.Cents,
		"transaction_id": x.ID + "_out", "outgoing_transaction_id": x.ID + "_out", "incoming_transaction_id": x.ID + "_in",
		"from": s.describe(x.From), "to": s.describe(x.To)}
}

func (s *Server) transaction(x *Transfer, org string) map[string]any {
	amount := x.Cents
	if x.From == org {
		amount = -amount
	}
	return map[string]any{"id": x.ID + "_in", "date": x.Date.UTC().Format("2006-01-02"), "amount_cents": amount, "memo": "Transfer",
		"pending": x.Status == "pending", "transfer": s.transferJSON(x)}
}

func (s *Server) list(w http.ResponseWriter, r *http.Request, user, org string) {
	if !slices.Contains(s.members[user], org) {
		Fail(w, 403, "not_authorized")
		return
	}
	mine := []*Transfer{}
	for _, x := range s.transfers {
		if (x.From == org || x.To == org) && x.Status != "rejected" {
			mine = append(mine, x)
		}
	}
	// Pending ones come first, then the newest.
	slices.SortStableFunc(mine, func(a, b *Transfer) int {
		if p, q := a.Status == "pending", b.Status == "pending"; p != q {
			if p {
				return -1
			}
			return 1
		}
		return b.Date.Compare(a.Date)
	})
	limit, err := strconv.Atoi(r.URL.Query().Get("limit"))
	if err != nil || limit > 100 {
		Fail(w, 400, "invalid_operation")
		return
	}
	start := 0
	if after := r.URL.Query().Get("after"); after != "" {
		start = 1 + slices.IndexFunc(mine, func(x *Transfer) bool { return x.ID+"_in" == after })
	}
	end := min(start+limit, len(mine))
	data := []any{}
	for _, x := range mine[start:end] {
		data = append(data, s.transaction(x, org))
	}
	reply(w, 200, map[string]any{"total_count": len(mine), "has_more": end < len(mine), "data": data})
}

// Latest returns the newest transfer. Only hooks that run inside a request may
// call it, because the fake is locked then.
func (s *Server) Latest() *Transfer { return s.transfers[len(s.transfers)-1] }

// Describe renders a transfer as HCB does.
func (s *Server) Describe(x *Transfer) map[string]any { return s.transferJSON(x) }
