package hcb

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// Member is an organization as seen by one of its people.
type Member struct {
	Org
	// Problem says why this person cannot pay from the organization. It is
	// empty when they can.
	Problem string
	// BalanceCents is nil when HCB does not say.
	BalanceCents *int64
}

// Reasons why a person cannot pay from an organization.
const (
	NotManager  = "you are not a manager"
	NoRole      = "HCB did not say what your role is"
	Frozen      = "the organization is frozen"
	Playground  = "the organization is in playground mode"
	Receiver    = "this organization receives the payments"
	managerRole = "manager"
)

// Memberships lists the organizations of the token's user, and whether HCB lets
// this person move money out of each. HCB returns all of them at once; the list
// has no pages.
//
// HCB allows transfers to managers of the organization or of one above it, and
// to its own admins. Nothing in the list says which person the token belongs
// to, and asking needs another scope. But HCB shows a birthday only to the
// person themself, even when it is empty, so the key marks the right entry. If
// that ever changes the role is unknown, and nobody can pay.
func (c *Client) Memberships(ctx context.Context, access string) ([]Member, error) {
	var rows []struct {
		Org
		Parent     string `json:"parent_id"`
		Balance    *int64 `json:"balance_cents"`
		Frozen     bool   `json:"financially_frozen"`
		Playground bool   `json:"playground_mode"`
		Users      []struct {
			Role     string          `json:"role"`
			Admin    bool            `json:"admin"`
			Birthday json.RawMessage `json:"birthday"`
		} `json:"users"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v4/user/organizations?expand=users,balance_cents", access, "", nil, &rows); err != nil {
		return nil, err
	}
	roles, parents := map[string]string{}, map[string]string{}
	for _, r := range rows {
		if r.ID == "" || r.Name == "" {
			return nil, errors.New("HCB returned an incomplete organization")
		}
		parents[r.ID] = r.Parent
		self := 0
		for _, u := range r.Users {
			if u.Birthday == nil {
				continue
			}
			self++
			if roles[r.ID] = u.Role; u.Admin {
				roles[r.ID] = managerRole
			}
		}
		if self != 1 {
			roles[r.ID] = ""
		}
	}
	manages := func(id string) bool {
		// The bound keeps a broken answer from looping.
		for range len(rows) {
			if roles[id] == managerRole {
				return true
			}
			if id = parents[id]; id == "" {
				break
			}
		}
		return false
	}
	out := make([]Member, 0, len(rows))
	for _, r := range rows {
		m := Member{Org: r.Org, BalanceCents: r.Balance}
		switch {
		case r.Playground:
			m.Problem = Playground
		case r.Frozen:
			m.Problem = Frozen
		case manages(r.ID):
		case roles[r.ID] == "":
			m.Problem = NoRole
		default:
			m.Problem = NotManager
		}
		out = append(out, m)
	}
	return out, nil
}
