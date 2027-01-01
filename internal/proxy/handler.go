// Package proxy is the tenant-facing side of the service: it authenticates
// each request, applies the route policy and ownership rules, and forwards it.
package proxy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/auth"
	"github.com/hackclub/apify-proxy/internal/cache"
	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// Options configures a Handler.
type Options struct {
	Store  *store.Store
	Client *apify.Client
	Log    *slog.Logger
	Runs   *runs.Service
	// CacheTTL is the largest age of a shared result, unless the account or
	// the key has its own value. Zero turns the cache off.
	CacheTTL     time.Duration
	MaxBodyBytes int64
	// SyncTimeout is how long the run-sync endpoints wait.
	SyncTimeout time.Duration
	// AllowFullPermissionActors lets runs read the whole shared account.
	AllowFullPermissionActors bool
	// ClientIPHeader can hold the client's address, which Apify must not get.
	ClientIPHeader string
}

// Handler serves /v2.
type Handler struct {
	Options
	tenants *tenant.Tenants
	fwd     *forwarder
	cache   *cache.Cache
	// keying has a place for each cache key that is being computed.
	keying chan struct{}
}

// New returns a Handler.
func New(o Options) *Handler {
	return &Handler{Options: o, tenants: &tenant.Tenants{Store: o.Store}, fwd: newForwarder(o.Client, o.Log),
		cache:  &cache.Cache{Store: o.Store, Client: o.Client, Runs: o.Runs},
		keying: make(chan struct{}, maxKeying)}
}

// call is one authenticated, allowed request.
type call struct {
	w     http.ResponseWriter
	r     *http.Request
	ctx   context.Context
	id    *store.Identity
	m     policy.Match
	query string // without the caller's token
}

// failure is an error with a ready answer for the caller.
type failure struct {
	status        int
	kind, message string
}

func (f *failure) Error() string { return f.kind }

func fail(status int, kind, message string) error { return &failure{status, kind, message} }

var errHidden = fail(http.StatusNotFound, "record-not-found", "The requested record was not found.")

func (h *Handler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	w = &strictWriter{ResponseWriter: w}
	if r.Method == http.MethodOptions {
		w.Header().Set("Access-Control-Allow-Origin", "*")
		w.Header().Set("Access-Control-Allow-Methods", "GET, HEAD, POST, PUT, DELETE")
		w.Header().Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Content-Encoding, Cache-Control, User-Agent, X-Apify-Request-Origin")
		w.Header().Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	}
	m, allowed := policy.Classify(r.Method, r.URL.EscapedPath())
	if allowed {
		// The request log reads it from this request, as http.ServeMux sets it,
		// so this has to come before any copy.
		r.Pattern = m.Route
	}
	if h.ClientIPHeader != "" {
		r = r.Clone(r.Context())
		r.Header.Del(h.ClientIPHeader)
	}
	if err := h.serve(w, r, m, allowed); err != nil {
		h.answerError(w, r.Context(), err)
	}
}

// answerError turns any error into a response. Unexpected errors deny the
// request without details.
func (h *Handler) answerError(w http.ResponseWriter, ctx context.Context, err error) {
	if f, ok := errors.AsType[*failure](err); ok {
		writeError(w, f.status, f.kind, f.message)
		return
	}
	if ue, ok := errors.AsType[*apify.Error](err); ok {
		writeBuffered(w, &ue.Response)
		return
	}
	if ue, ok := errors.AsType[*url.Error](err); ok {
		writeUpstreamError(w, ctx, h.Log, ue)
		return
	}
	if ctx.Err() != nil {
		w.WriteHeader(statusClientClosed)
		return
	}
	h.Log.Error("request failed", "err", err)
	writeError(w, http.StatusServiceUnavailable, "proxy-unavailable", "The proxy could not process the request. Try again later.")
}

func (h *Handler) serve(w http.ResponseWriter, r *http.Request, m policy.Match, allowed bool) error {
	key, query, err := auth.Credential(r)
	switch {
	case errors.Is(err, auth.ErrNoCredential):
		return fail(http.StatusUnauthorized, "token-not-provided", "Send your proxy API key as Authorization: Bearer <key>.")
	case errors.Is(err, auth.ErrMethodOverride):
		return fail(http.StatusBadRequest, "method-override-not-allowed", "The method query parameter is not supported. Send the real HTTP method.")
	case err != nil:
		return fail(http.StatusBadRequest, "invalid-query", "The query string is malformed.")
	}
	id, err := h.Store.Authenticate(r.Context(), key)
	if errors.Is(err, store.ErrNotFound) {
		return fail(http.StatusUnauthorized, "user-or-token-not-found", "The API key is not valid.")
	}
	if err != nil {
		return err
	}
	logx.SetAccount(r.Context(), id.PayerID)
	if !allowed {
		return fail(http.StatusForbidden, "operation-not-allowed", "This proxy does not support this operation.")
	}
	r.Body = http.MaxBytesReader(w, r.Body, h.MaxBodyBytes)
	c := &call{w: w, r: r, ctx: r.Context(), id: id, m: m, query: query}
	switch m.Kind {
	case policy.Public:
		return h.forward(c, r.URL.EscapedPath())
	case policy.UserMe:
		return h.userMe(c)
	case policy.ActorList:
		return h.listActors(c)
	case policy.ActorRead:
		return h.readActor(c, "", redactActor)
	case policy.ActorBuild:
		return h.readActor(c, "/builds/default", redactBuild)
	case policy.ActorInput:
		if _, err := h.actor(c, m.Actor); err != nil {
			return err
		}
		return h.forward(c, r.URL.EscapedPath())
	case policy.TaskList:
		return h.listTasks(c)
	case policy.TaskRead:
		return h.readTask(c)
	case policy.RunList:
		return h.listRuns(c)
	case policy.StartRun, policy.RunSync, policy.RunSyncItems:
		return h.startRun(c)
	case policy.RunRead, policy.RunUpdate, policy.RunDelete, policy.RunAbort, policy.RunMetamorph, policy.RunReboot, policy.RunResurrect, policy.RunLog:
		return h.run(c)
	case policy.StorageList:
		return h.listStorages(c)
	case policy.StorageCreate:
		return h.createStorage(c)
	case policy.Storage:
		return h.storage(c)
	}
	return fail(http.StatusForbidden, "operation-not-allowed", "This proxy does not support this operation.")
}

func (h *Handler) forward(c *call, path string) error {
	h.fwd.forward(c.w, c.r, path, c.query)
	return nil
}

// active refuses operations that cost money while the account is suspended.
func (c *call) active() error {
	if c.id.Suspended {
		return fail(http.StatusPaymentRequired, "account-suspended", "This account is suspended. Contact the proxy operator.")
	}
	return nil
}

// mayStore refuses new storages and writes when nothing is left to spend. They
// have no price of their own, so somebody else would pay for them. Reads and
// deletions do not ask.
func (h *Handler) mayStore(c *call) error {
	if err := c.active(); err != nil {
		return err
	}
	return startError(h.Runs.CheckRoom(c.ctx, c.id.AccountID, c.id.KeyID))
}

// --- Actors and tasks ---

// actor resolves an Actor that the caller may use. A private Actor of the
// shared account looks missing unless the operator granted it.
func (h *Handler) actor(c *call, ident string) (*apify.Actor, error) {
	return h.usable(c, ident, h.Client.Actor)
}

// usable is actor with a choice of how to look the Actor up.
func (h *Handler) usable(c *call, ident string, lookup func(context.Context, string) (*apify.Actor, error)) (*apify.Actor, error) {
	a, err := lookup(c.ctx, ident)
	if err != nil {
		return nil, err
	}
	if !a.IsPublic {
		ok, err := h.tenants.Granted(c.ctx, c.id.AccountID, tenant.GrantActor, a.ID)
		if err != nil {
			return nil, err
		}
		if !ok {
			return nil, errHidden
		}
	}
	return a, nil
}

// readActor sends the details of an Actor, or of what the path rest names below
// it, without the settings of its versions. Their own routes are denied too.
func (h *Handler) readActor(c *call, rest string, edit func(map[string]any)) error {
	a, err := h.actor(c, c.m.Actor)
	if err != nil {
		return err
	}
	b, err := h.fetch(c, http.MethodGet, "/v2/actors/"+url.PathEscape(a.ID)+rest, c.query, nil)
	if err != nil {
		return err
	}
	return h.writeEdited(c, b, edit)
}

// redactActor replaces the versions. What is not a list of them is dropped.
func redactActor(m map[string]any) {
	if m["versions"] == nil {
		return
	}
	all, ok := m["versions"].([]any)
	if !ok {
		delete(m, "versions")
		return
	}
	versions := []any{}
	for _, v := range all {
		if v, ok := v.(map[string]any); ok {
			versions = append(versions, publicVersion(v))
		}
	}
	m["versions"] = versions
}

// redactBuild removes the same from a build. It has a copy of its version, and
// the Actor's definition can set environment variables as well.
func redactBuild(m map[string]any) {
	if v, ok := m["actVersion"].(map[string]any); ok {
		m["actVersion"] = publicVersion(v)
	} else if m["actVersion"] != nil {
		delete(m, "actVersion")
	}
	if d, ok := m["actorDefinition"].(map[string]any); ok {
		delete(d, "environmentVariables")
	} else if m["actorDefinition"] != nil {
		delete(m, "actorDefinition")
	}
}

// publicVersion keeps what names a version. Everything else is a setting: its
// environment variables, its source, and URLs that can hold credentials.
func publicVersion(v map[string]any) map[string]any {
	out := map[string]any{}
	for _, k := range []string{"versionNumber", "sourceType", "buildTag"} {
		if value, ok := v[k]; ok {
			out[k] = value
		}
	}
	return out
}

func (h *Handler) task(c *call, ident string) (*apify.Task, error) {
	t, err := h.Client.Task(c.ctx, ident)
	if err != nil {
		return nil, err
	}
	ok, err := h.tenants.Granted(c.ctx, c.id.AccountID, tenant.GrantTask, t.ID)
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, errHidden
	}
	return t, nil
}

func (h *Handler) readTask(c *call) error {
	t, err := h.task(c, c.m.Task)
	if err != nil {
		return err
	}
	b, err := h.fetch(c, http.MethodGet, "/v2/actor-tasks/"+url.PathEscape(t.ID), c.query, nil)
	if err != nil {
		return err
	}
	// The saved input can hold the operator's credentials.
	return h.writeEdited(c, b, func(m map[string]any) { delete(m, "input") })
}

func (h *Handler) listTasks(c *call) error {
	ids, err := h.tenants.GrantedIDs(c.ctx, c.id.AccountID, tenant.GrantTask)
	if err != nil {
		return err
	}
	return writeList(c, ids, func(id string) (any, error) {
		t, err := h.Client.Task(c.ctx, id)
		if apify.IsStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		return t, err
	})
}

func (h *Handler) listActors(c *call) error {
	ids, err := h.tenants.ActorIDs(c.ctx, c.id.AccountID)
	if err != nil {
		return err
	}
	return writeList(c, ids, func(id string) (any, error) {
		a, err := h.Client.Actor(c.ctx, id)
		if apify.IsStatus(err, http.StatusNotFound) {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		return map[string]string{"id": a.ID, "name": a.Name, "username": a.Username}, nil
	})
}

// --- Runs ---

// resolveRun resolves the run in the path and the caller's access to it.
func (h *Handler) resolveRun(c *call) (string, tenant.Access, error) {
	if c.m.Run != "last" || (c.m.Actor == "" && c.m.Task == "") {
		access, err := h.tenants.Run(c.ctx, c.id.AccountID, c.m.Run)
		if err != nil {
			return "", tenant.None, err
		}
		if access == tenant.None {
			return "", access, errHidden
		}
		return c.m.Run, access, nil
	}
	var actorID, taskID string
	if c.m.Actor != "" {
		a, err := h.actor(c, c.m.Actor)
		if err != nil {
			return "", tenant.None, err
		}
		actorID = a.ID
	} else {
		t, err := h.task(c, c.m.Task)
		if err != nil {
			return "", tenant.None, err
		}
		taskID = t.ID
	}
	q, _ := url.ParseQuery(c.query)
	status, origin := q.Get("status"), q.Get("origin")
	// These only choose the run. Below it they could mean something else.
	c.query = dropParams(c.query, "status", "origin")
	if status != "" {
		if err := h.Runs.Refresh(c.ctx, c.id.AccountID); err != nil {
			return "", tenant.None, err
		}
	}
	id, err := h.tenants.LastRun(c.ctx, c.id.AccountID, actorID, taskID, status, origin)
	if err != nil {
		return "", tenant.None, err
	}
	if id == "" {
		return "", tenant.None, errHidden
	}
	return id, tenant.Owner, nil
}

func requireOwner(access tenant.Access) error {
	if access != tenant.Owner {
		return fail(http.StatusForbidden, "insufficient-permissions", "You have read-only access because this result came from the shared cache.")
	}
	return nil
}

func (h *Handler) run(c *call) error {
	id, access, err := h.resolveRun(c)
	if err != nil {
		return err
	}
	if c.m.Write {
		if err := requireOwner(access); err != nil {
			return err
		}
		// Deletion and restarts invalidate after checking their preconditions.
		if c.m.Kind == policy.RunUpdate || c.m.Kind == policy.RunAbort {
			if err := h.Runs.Invalidate(c.ctx, id); err != nil {
				return err
			}
		}
	}
	path := "/v2/actor-runs/" + url.PathEscape(id)
	//exhaustive:ignore
	switch c.m.Kind {
	case policy.RunLog:
		return h.forward(c, path+"/log")
	case policy.RunRead:
		b, err := h.fetch(c, http.MethodGet, path, c.query, nil)
		if err != nil {
			return err
		}
		h.observe(c.ctx, b)
		return h.writeRun(c, b, access)
	case policy.RunAbort:
		b, err := h.fetch(c, http.MethodPost, path+"/abort", c.query, nil)
		if err != nil {
			return err
		}
		h.observe(c.ctx, b)
		return h.writeRun(c, b, access)
	case policy.RunMetamorph:
		return h.reopen(c, id, "metamorph")
	case policy.RunReboot:
		return h.reopen(c, id, "reboot")
	case policy.RunResurrect:
		return h.reopen(c, id, "resurrect")
	case policy.RunDelete:
		return h.deleteRun(c, id, path)
	default:
		return h.forward(c, path)
	}
}

// deleteRun refuses until the cost is final, because Apify forgets the cost
// together with the run.
func (h *Handler) deleteRun(c *call, id, path string) error {
	ok, err := h.Runs.Settled(c.ctx, id)
	if err != nil {
		return err
	}
	if !ok {
		return fail(http.StatusConflict, "run-not-settled", "The cost of this run is not final yet. Delete it a day after it ends.")
	}
	if err := h.Runs.Invalidate(c.ctx, id); err != nil {
		return err
	}
	b, err := h.fetch(c, http.MethodDelete, path, c.query, nil)
	if err != nil {
		return err
	}
	if b.Status/100 == 2 {
		if err := h.tenants.HideRun(c.ctx, id); err != nil {
			return err
		}
	}
	writeBuffered(c.w, b)
	return nil
}

// writeRun sends a run object. A reader who does not own the run sees neither
// the owner's client details nor costs, since a cached result is free.
func (h *Handler) writeRun(c *call, b *apify.Response, access tenant.Access) error {
	if access == tenant.Owner || b.Status/100 != 2 {
		writeBuffered(c.w, b)
		return nil
	}
	return h.writeEdited(c, b, redactRun)
}

func redactRun(m map[string]any) {
	for _, k := range []string{"usage", "usageUsd", "containerUrl", "consoleUrl", "generalAccess"} {
		delete(m, k)
	}
	m["usageTotalUsd"] = 0
	origin := any("API")
	if meta, ok := m["meta"].(map[string]any); ok && meta["origin"] != nil {
		origin = meta["origin"]
	}
	m["meta"] = map[string]any{"origin": origin}
}

func (h *Handler) listRuns(c *call) error {
	q, _ := url.ParseQuery(c.query)
	page, err := parsePage(q)
	if err != nil {
		return err
	}
	var f tenant.RunFilter
	if c.m.Actor != "" {
		a, err := h.actor(c, c.m.Actor)
		if err != nil {
			return err
		}
		f.ActorID = a.ID
	}
	if c.m.Task != "" {
		t, err := h.task(c, c.m.Task)
		if err != nil {
			return err
		}
		f.TaskID = t.ID
	}
	for _, v := range q["status"] {
		for s := range strings.SplitSeq(v, ",") {
			if s != "" {
				f.Statuses = append(f.Statuses, s)
			}
		}
	}
	for name, dst := range map[string]**time.Time{"startedAfter": &f.After, "startedBefore": &f.Before} {
		if v := q.Get(name); v != "" {
			t, err := time.Parse(time.RFC3339Nano, v)
			if err != nil {
				return fail(http.StatusBadRequest, "invalid-value", name+" must be an ISO 8601 date and time.")
			}
			*dst = &t
		}
	}
	if err := h.Runs.Refresh(c.ctx, c.id.AccountID); err != nil {
		return err
	}
	items, total, err := h.tenants.Runs(c.ctx, c.id.AccountID, f, page)
	if err != nil {
		return err
	}
	writePage(c.w, page, total, items)
	return nil
}

// --- Storages ---

func (h *Handler) storage(c *call) error {
	ident := c.m.StorageID
	if ident == "" {
		runID, _, err := h.resolveRun(c)
		if err != nil {
			return err
		}
		if ident, err = h.tenants.RunStorage(c.ctx, runID, c.m.Storage); err != nil {
			return err
		}
	}
	id, access, err := h.tenants.Storage(c.ctx, c.id.AccountID, c.m.Storage, ident)
	if err != nil {
		return err
	}
	if access == tenant.None {
		return errHidden
	}
	if c.m.Write {
		if err := requireOwner(access); err != nil {
			return err
		}
		if c.r.Method != http.MethodDelete {
			if err := h.mayStore(c); err != nil {
				return err
			}
		}
		if err := h.Runs.InvalidateStorage(c.ctx, c.m.Storage, id); err != nil {
			return err
		}
	}
	// Names and run-relative paths become the storage ID that was checked, so
	// upstream cannot resolve them differently.
	path := "/v2/" + c.m.Storage + "s/" + url.PathEscape(id) + c.m.Rest
	if c.m.Storage == policy.KeyValueStore && c.m.Rest == "/keys" && access != tenant.Owner {
		b, err := h.fetch(c, http.MethodGet, path, c.query, nil)
		if err != nil {
			return err
		}
		return h.writeEdited(c, b, redactKeys)
	}
	if c.m.Rest != "" || (c.r.Method == http.MethodGet && access == tenant.Owner) {
		return h.forward(c, path)
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	b, err := h.fetch(c, c.r.Method, path, c.query, body)
	if err != nil {
		return err
	}
	if b.Status/100 == 2 {
		switch c.r.Method {
		case http.MethodDelete:
			if err := h.tenants.RemoveStorage(c.ctx, c.m.Storage, id); err != nil {
				return err
			}
		case http.MethodPut:
			var s storageInfo
			if err := apify.DecodeData(b.Body, &s); err == nil {
				if err := h.tenants.RenameStorage(c.ctx, c.m.Storage, id, s.Name); err != nil {
					return err
				}
			}
		default:
			return h.writeEdited(c, b, redactStorage)
		}
	}
	writeBuffered(c.w, b)
	return nil
}

func redactStorage(m map[string]any) {
	for _, k := range []string{"urlSigningSecretKey", "itemsPublicUrl", "keysPublicUrl", "recordsPublicUrl", "generalAccess"} {
		delete(m, k)
	}
}

// redactKeys removes the signed URL of each record from a list of keys. What is
// not such a list is dropped.
func redactKeys(m map[string]any) {
	if m["items"] == nil {
		return
	}
	all, ok := m["items"].([]any)
	if !ok {
		delete(m, "items")
		return
	}
	items := []any{}
	for _, v := range all {
		if v, ok := v.(map[string]any); ok {
			delete(v, "recordPublicUrl")
			items = append(items, v)
		}
	}
	m["items"] = items
}

func (h *Handler) listStorages(c *call) error {
	q, _ := url.ParseQuery(c.query)
	page, err := parsePage(q)
	if err != nil {
		return err
	}
	items, total, err := h.tenants.Storages(c.ctx, c.id.AccountID, c.m.Storage, truthy(q.Get("unnamed")), page)
	if err != nil {
		return err
	}
	writePage(c.w, page, total, items)
	return nil
}

// --- Identity ---

func (h *Handler) userMe(c *call) error {
	username := strings.Map(func(r rune) rune {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			return r
		case r >= 'A' && r <= 'Z':
			return r + 'a' - 'A'
		}
		return '-'
	}, c.id.AccountName)
	writeJSON(c.w, http.StatusOK, map[string]any{"data": map[string]any{
		"id": c.id.AccountID, "username": username, "profile": map[string]any{"name": c.id.AccountName},
	}})
	return nil
}

// --- Plumbing ---

// body reads the whole request body.
func (c *call) body() ([]byte, error) {
	b, err := io.ReadAll(c.r.Body)
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		return nil, fail(http.StatusRequestEntityTooLarge, "request-too-large", "The request body is too large.")
	}
	if err != nil {
		return nil, fail(http.StatusBadRequest, "invalid-request", "The request body could not be read.")
	}
	return b, nil
}

// fetch makes an upstream request for the caller and reads the whole answer.
func (h *Handler) fetch(c *call, method, path, query string, body []byte) (*apify.Response, error) {
	header := upstreamHeader(c.r.Header)
	values, err := url.ParseQuery(query)
	if err != nil {
		return nil, fail(http.StatusBadRequest, "invalid-query", "The query string is malformed.")
	}
	return h.Client.Exchange(c.ctx, method, path, values, header, body)
}

// upstreamHeader prepares client headers for a request the proxy builds.
func upstreamHeader(in http.Header) http.Header {
	h := cleanHeader(in)
	for _, k := range []string{"Accept-Encoding", "Content-Length", "Connection", "Keep-Alive", "Te", "Trailer", "Transfer-Encoding",
		"Proxy-Authorization", "Proxy-Connection", "Expect", "Forwarded", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Proto",
		"If-None-Match", "If-Modified-Since", "Range", "Cache-Control", "Pragma"} {
		h.Del(k)
	}
	return h
}

func writeBuffered(w http.ResponseWriter, b *apify.Response) {
	h := w.Header()
	maps.Copy(h, b.Header.Clone())
	for _, k := range []string{"Connection", "Keep-Alive", "Transfer-Encoding", "Trailer", "Upgrade", "Set-Cookie", "Content-Length", "Date"} {
		h.Del(k)
	}
	w.WriteHeader(b.Status)
	_, _ = w.Write(b.Body)
}

// writeEdited changes the data object before sending it. If the object cannot
// be read, nothing is sent, since it may hold what the edit should remove.
func (h *Handler) writeEdited(c *call, b *apify.Response, edit func(map[string]any)) error {
	if b.Status/100 != 2 {
		writeBuffered(c.w, b)
		return nil
	}
	dec := json.NewDecoder(bytes.NewReader(b.Body))
	dec.UseNumber()
	var v map[string]any
	if err := dec.Decode(&v); err != nil {
		return errors.New("upstream returned an unreadable object")
	}
	data, ok := v["data"].(map[string]any)
	if !ok {
		return errors.New("upstream returned an object without data")
	}
	edit(data)
	out, err := json.Marshal(v)
	if err != nil {
		return err
	}
	b.Header.Del("Etag")
	writeBuffered(c.w, &apify.Response{Status: b.Status, Header: b.Header, Body: out})
	return nil
}

func dropParams(raw string, names ...string) string {
	var kept []string
	for part := range strings.SplitSeq(raw, "&") {
		name, _, _ := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(name)
		drop := err != nil || part == ""
		for _, n := range names {
			drop = drop || decoded == n
		}
		if !drop {
			kept = append(kept, part)
		}
	}
	return strings.Join(kept, "&")
}

func truthy(s string) bool { return s == "1" || strings.EqualFold(s, "true") }

const maxPage = 1000

func parsePage(q url.Values) (tenant.Page, error) {
	p := tenant.Page{Limit: maxPage, Desc: truthy(q.Get("desc"))}
	for name, dst := range map[string]*int{"offset": &p.Offset, "limit": &p.Limit} {
		if v := q.Get(name); v != "" {
			n, err := strconv.Atoi(v)
			if err != nil || n < 0 || n > 1_000_000_000 {
				return p, fail(http.StatusBadRequest, "invalid-value", name+" must be a whole number that is not negative.")
			}
			*dst = n
		}
	}
	if p.Limit == 0 || p.Limit > maxPage {
		p.Limit = maxPage
	}
	return p, nil
}

func writePage[T any](w http.ResponseWriter, p tenant.Page, total int, items []T) {
	if items == nil {
		items = []T{}
	}
	writeJSON(w, http.StatusOK, map[string]any{"data": map[string]any{
		"total": total, "offset": p.Offset, "limit": p.Limit, "count": len(items), "desc": p.Desc, "items": items,
	}})
}

// writeList pages through IDs and describes the ones on the page.
func writeList(c *call, ids []string, describe func(string) (any, error)) error {
	q, _ := url.ParseQuery(c.query)
	page, err := parsePage(q)
	if err != nil {
		return err
	}
	var items []any
	for _, id := range ids[min(page.Offset, len(ids)):min(page.Offset+page.Limit, len(ids))] {
		v, err := describe(id)
		if err != nil {
			return err
		}
		if v != nil {
			items = append(items, v)
		}
	}
	writePage(c.w, page, len(ids), items)
	return nil
}
