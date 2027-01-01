package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

var errTaken = fail(http.StatusConflict, "storage-name-not-available", "This storage name is not available. Choose another name.")

type storageInfo struct {
	ID        string     `json:"id"`
	Name      string     `json:"name"`
	CreatedAt *time.Time `json:"createdAt"`
}

func (s *storageInfo) snapshot() map[string]any {
	m := map[string]any{"id": s.ID, "name": s.Name, "createdAt": s.CreatedAt}
	if s.Name == "" {
		m["name"] = nil
	}
	return m
}

func (h *Handler) createStorage(c *call) error {
	if err := c.active(); err != nil {
		return err
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	q, err := url.ParseQuery(c.query)
	if err != nil {
		return fail(http.StatusBadRequest, "invalid-query", "The query string is malformed.")
	}
	names := q["name"]
	switch {
	case len(names) > 1:
		return errTaken // upstream could choose another one than we do
	case len(names) == 0 || names[0] == "":
		return h.createUnnamed(c, body)
	}
	return h.createNamed(c, names[0], q, body)
}

func (h *Handler) createUnnamed(c *call, body []byte) error {
	b, err := h.fetch(c, http.MethodPost, "/v2/"+c.m.Storage+"s", c.query, body)
	if err != nil {
		return err
	}
	if b.Status/100 != 2 {
		writeBuffered(c.w, b)
		return nil
	}
	var s storageInfo
	if err := apify.DecodeData(b.Body, &s); err != nil {
		return err
	}
	// A name that we did not read from the request was not looked up either.
	if s.Name != "" || !s.isNew(b.Header) {
		return errTaken
	}
	return h.recorded(c, b, tenant.AddStorage(c.ctx, h.Store.Pool, c.id.AccountID, c.m.Storage, s.ID, "", nil, s.snapshot()))
}

// isNew compares two upstream clocks: the creation time and the Date header.
func (s *storageInfo) isNew(h http.Header) bool {
	now, err := http.ParseTime(h.Get("Date"))
	return err == nil && s.CreatedAt != nil && now.Sub(*s.CreatedAt) < 10*time.Second
}

// recorded answers with b once the owner is recorded.
func (h *Handler) recorded(c *call, b *apify.Response, err error) error {
	if errors.Is(err, tenant.ErrForeign) || errors.Is(err, store.ErrConflict) {
		return errTaken
	}
	if err != nil {
		return err
	}
	writeBuffered(c.w, b)
	return nil
}

const (
	lookupTime = 30 * time.Second
	createTime = time.Minute
	// claimTime is longer than a lookup, a create and its record together.
	claimTime = 2 * time.Minute
	// claimPoll is the pause between two looks at a claim of the same account.
	claimPoll = 50 * time.Millisecond
	// maxName is well above what Apify accepts and below what Postgres indexes.
	maxName = 1000
)

// createNamed gets or creates a storage. Upstream returns an existing storage
// when the name is taken, and it can belong to the shared account or to
// somebody else. So the caller only gets one that is recorded for it, or one
// that this request created. In doubt the name is not available.
func (h *Handler) createNamed(c *call, name string, q url.Values, body []byte) error {
	// Such a name cannot be recorded, or its lookup could be read as another path.
	if len(name) > maxName || !utf8.ValidString(name) || strings.ContainsAny(name, "/\\\x00") {
		return errTaken
	}
	claim, err := h.claimName(c, name)
	if err != nil {
		return err
	}
	if claim == nil {
		return h.createAgain(c, q, body)
	}
	lost := false
	defer func() {
		ctx, cancel := h.Runs.Grace.Record(c.ctx)
		defer cancel()
		if err := claim.Release(ctx, lost); err != nil {
			h.Log.Error("storage claim was not released", "err", err)
		}
	}()

	existing, lookedUp, err := h.lookUp(c, name)
	if c.ctx.Err() != nil {
		return c.ctx.Err()
	}
	if err != nil {
		h.Log.Warn("storage name could not be looked up", "err", err)
		return errTaken
	}
	if existing != "" {
		_, access, err := h.tenants.Storage(c.ctx, c.id.AccountID, c.m.Storage, existing)
		if err != nil {
			return err
		}
		if access != tenant.Owner {
			return errTaken
		}
		// The caller's own, renamed without the proxy's knowledge.
		return h.createAgain(c, q, body)
	}

	// From here on the storage can exist, so its owner must be recorded even if
	// the client leaves.
	ctx, cancel := h.Runs.Grace.Detach(c.ctx, createTime)
	defer cancel()
	lost = true
	b, err := h.Client.Exchange(ctx, http.MethodPost, "/v2/"+c.m.Storage+"s", q, upstreamHeader(c.r.Header), body)
	if err != nil {
		lost = !runs.NeverSent(err)
		return err
	}
	if b.Status/100 != 2 {
		lost = b.Status/100 != 4 || b.Status == http.StatusRequestTimeout
		writeBuffered(c.w, b)
		return nil
	}
	var s storageInfo
	if err := apify.DecodeData(b.Body, &s); err != nil || s.ID == "" {
		h.Log.Warn("created storage is unreadable", "err", err)
		return errTaken
	}
	lost = false
	// Apify documents 201 for a new storage and 200 for an existing one.
	if b.Status != http.StatusCreated || s.Name != name || s.CreatedAt == nil || s.CreatedAt.Before(lookedUp) {
		return errTaken
	}
	record, done := h.Runs.Grace.Record(ctx)
	defer done()
	return h.recorded(c, b, claim.Record(record, s.ID, s.snapshot()))
}

// claimName returns the right to create the name, or nil if the name is
// recorded for the caller already. Requests of one account for the same name
// take turns. Another account is refused.
func (h *Handler) claimName(c *call, name string) (*tenant.Claim, error) {
	deadline := time.Now().Add(claimTime)
	for {
		owner, err := h.tenants.NameOwner(c.ctx, c.m.Storage, name)
		if err != nil {
			return nil, err
		}
		if owner == c.id.AccountID {
			return nil, nil
		}
		if owner != "" {
			return nil, errTaken
		}
		claim, holder, err := h.tenants.ClaimName(c.ctx, c.id.AccountID, c.m.Storage, name, claimTime)
		if err != nil {
			return nil, err
		}
		if claim != nil {
			// The one before us can have recorded it since we looked.
			owner, err := h.tenants.NameOwner(c.ctx, c.m.Storage, name)
			if err == nil && owner == "" {
				return claim, nil
			}
			ctx, cancel := h.Runs.Grace.Record(c.ctx)
			err = errors.Join(err, claim.Release(ctx, false))
			cancel()
			if err != nil {
				return nil, err
			}
			continue
		}
		if holder != "" && holder != c.id.AccountID || time.Now().After(deadline) {
			return nil, errTaken
		}
		select {
		case <-c.ctx.Done():
			return nil, c.ctx.Err()
		case <-time.After(claimPoll):
		}
	}
}

// createAgain repeats the creation of a storage that the caller owns.
func (h *Handler) createAgain(c *call, q url.Values, body []byte) error {
	b, err := h.Client.Exchange(c.ctx, http.MethodPost, "/v2/"+c.m.Storage+"s", q, upstreamHeader(c.r.Header), body)
	if err != nil {
		return err
	}
	if b.Status/100 != 2 {
		writeBuffered(c.w, b)
		return nil
	}
	var s storageInfo
	if err := apify.DecodeData(b.Body, &s); err != nil {
		return err
	}
	_, access, err := h.tenants.Storage(c.ctx, c.id.AccountID, c.m.Storage, s.ID)
	if err != nil {
		return err
	}
	if access != tenant.Owner {
		return errTaken
	}
	return h.recorded(c, b, tenant.AddStorage(c.ctx, h.Store.Pool, c.id.AccountID, c.m.Storage, s.ID, s.Name, nil, s.snapshot()))
}

// lookUp asks Apify for a storage of the shared account by its name. It returns
// its ID, or "" and the time of the answer if there is none. Everything else
// is an error. The time comes from Apify's clock, like the creation times, and
// is cut to a whole second.
func (h *Handler) lookUp(c *call, name string) (string, time.Time, error) {
	ctx, cancel := context.WithTimeout(c.ctx, lookupTime)
	defer cancel()
	// Asked each time: under an old username every name would look absent.
	var me struct {
		Username string `json:"username"`
	}
	if err := h.Client.JSON(ctx, http.MethodGet, "/v2/users/me", nil, &me); err != nil {
		return "", time.Time{}, err
	}
	if me.Username == "" {
		return "", time.Time{}, errors.New("the shared account has no username")
	}
	b, err := h.Client.Exchange(ctx, http.MethodGet, "/v2/"+c.m.Storage+"s/"+url.PathEscape(me.Username+"~"+name), nil, nil, nil)
	if err != nil {
		return "", time.Time{}, err
	}
	if b.Status == http.StatusNotFound && isNoRecord(b.Body) {
		at, err := http.ParseTime(b.Header.Get("Date"))
		return "", at, err
	}
	if b.Status != http.StatusOK {
		return "", time.Time{}, &apify.Error{Response: *b}
	}
	var s storageInfo
	if err := apify.DecodeData(b.Body, &s); err != nil {
		return "", time.Time{}, err
	}
	if s.ID == "" {
		return "", time.Time{}, errors.New("response does not describe a storage")
	}
	return s.ID, time.Time{}, nil
}

// isNoRecord tells a missing record from a 404 that something else sent, such
// as a gateway.
func isNoRecord(body []byte) bool {
	var v struct {
		Error struct {
			Type string `json:"type"`
		} `json:"error"`
	}
	return json.Unmarshal(body, &v) == nil && (v.Error.Type == "record-not-found" || v.Error.Type == "record-or-token-not-found")
}
