package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/hackclub/apify-proxy/internal/apify"
	"github.com/hackclub/apify-proxy/internal/cache"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/policy"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// startOptions are the query parameters that go to Apify with a start. They
// mean nothing, or something else, to the storage that a sync request returns.
var startOptions = []string{"timeout", "memory", "maxItems", "maxTotalChargeUsd", "restartOnError", "build", permissionOption}

// permissionOption is documented for Actors, but not for tasks.
const permissionOption = "forcePermissionLevel"

// knownOption reports whether Apify documents a query parameter for this way to
// start a run. See https://docs.apify.com/api/v2, where each has its own page.
func knownOption(m policy.Match, name string) bool {
	if slices.Contains(startOptions, name) {
		return name != permissionOption || m.Task == ""
	}
	//exhaustive:ignore
	switch m.Kind {
	case policy.StartRun:
		return name == "waitForFinish"
	case policy.RunSync:
		return name == "outputRecordKey"
	case policy.RunSyncItems:
		return slices.Contains(cache.ItemParams, name)
	}
	return false
}

// startQuery reads the query of a start and refuses options that are not known.
func startQuery(c *call) (url.Values, error) {
	query, err := url.ParseQuery(c.query)
	if err != nil {
		return nil, fail(http.StatusBadRequest, "invalid-query", "The query string is malformed.")
	}
	const kind = "start-option-not-allowed"
	if query.Has("webhooks") {
		return nil, fail(http.StatusBadRequest, kind, "This proxy does not support webhooks. Start the run without them, then poll GET /v2/actor-runs/{runId}, where waitForFinish can wait for the end.")
	}
	for _, name := range slices.Sorted(maps.Keys(query)) {
		if !knownOption(c.m, name) {
			return nil, fail(http.StatusBadRequest, kind, fmt.Sprintf("%.50q is not a known option of this endpoint. Names are case-sensitive.", name))
		}
	}
	return query, nil
}

// target is a resolved Actor or task to start.
type target struct {
	actorID, taskID string
	path            string // upstream path of the start
	cacheID         string
	memoryMB        int64 // what its runs have by default, or zero
}

func (h *Handler) target(c *call) (*target, error) {
	if c.m.Task != "" {
		t, err := h.task(c, c.m.Task)
		if err != nil {
			return nil, err
		}
		return &target{actorID: t.ActID, taskID: t.ID, path: "/v2/actor-tasks/" + url.PathEscape(t.ID) + "/runs",
			cacheID: "task " + t.ID + " " + t.ModifiedAt, memoryMB: t.Memory.MB()}, nil
	}
	a, err := h.actor(c, c.m.Actor)
	if err != nil {
		return nil, err
	}
	return &target{actorID: a.ID, path: "/v2/actors/" + url.PathEscape(a.ID) + "/runs", cacheID: "actor " + a.ID, memoryMB: a.Memory.MB()}, nil
}

// Values of the cache header on start responses.
const (
	cacheHeader = "X-Apify-Proxy-Cache"
	runHeader   = "X-Apify-Proxy-Run-Id"
	cacheHit    = "HIT"
	cacheMiss   = "MISS"
	cacheBypass = "BYPASS"
)

// maxKeying is how many cache keys are computed at once. Each can take some
// megabytes for a moment.
const maxKeying = 4

// plan says how one start uses the cache.
type plan struct {
	key         []byte // nil when the result must stay private
	read        bool
	ttl         time.Duration
	description string
	// wait is the client's waitForFinish. A wait for a shared run uses it up.
	wait  time.Duration
	until time.Time
}

// left is how long the client still wants to wait.
func (p *plan) left() time.Duration {
	if p.until.IsZero() {
		return p.wait
	}
	return time.Until(p.until)
}

func (h *Handler) plan(c *call, t *target, query url.Values, body []byte) (plan, error) {
	p := plan{ttl: h.CacheTTL, description: cacheBypass}
	if n, err := strconv.ParseFloat(query.Get("waitForFinish"), 64); err == nil && n >= 1 && c.m.Kind == policy.StartRun {
		p.wait = time.Duration(min(n, 60)) * time.Second
	}
	if s := c.id.CacheTTLSeconds; s != nil {
		p.ttl = time.Duration(*s) * time.Second
	}
	if p.ttl <= 0 {
		return p, nil
	}
	p.read = true
	for v := range strings.SplitSeq(strings.ToLower(strings.Join(c.r.Header.Values("Cache-Control"), ",")), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(v), "=")
		switch name {
		case "no-store":
			p.read = false
			return p, nil
		case "no-cache":
			p.read = false
		case "max-age":
			n, err := strconv.ParseInt(strings.Trim(value, `"`), 10, 64)
			if err != nil || n <= 0 {
				p.read = false
			} else if age := time.Duration(min(n, 1<<31)) * time.Second; age < p.ttl {
				p.ttl = age
			}
		}
	}
	key, err := h.cacheKey(c, t, query, body)
	if err != nil {
		return p, err
	}
	if key == nil {
		p.read = false
		return p, nil
	}
	p.key = key
	if p.read {
		p.description = cacheMiss
	}
	return p, nil
}

// cacheKey returns nil for a start that cannot be shared. It waits for its
// turn, which is short, because nobody who has one waits for anything.
func (h *Handler) cacheKey(c *call, t *target, query url.Values, body []byte) ([]byte, error) {
	select {
	case h.keying <- struct{}{}:
	case <-c.ctx.Done():
		return nil, c.ctx.Err()
	}
	defer func() { <-h.keying }()
	key, ok := cache.Key(t.cacheID, query, c.r.Header, body, h.MaxBodyBytes)
	if !ok {
		return nil, nil
	}
	return key, nil
}

const (
	// maxFollows is how often a request follows a run that then fails, before
	// it starts its own.
	maxFollows = 3
	// maxConflicts bounds the races with other callers for the same key.
	maxConflicts = 10
)

// runMax is the most that one run of the caller may cost. It is from the sign-in
// and describes the request. The runs service reads it again when it decides.
func (h *Handler) runMax(c *call) int64 {
	limit := h.Runs.RunMaxMicros
	if c.id.RunMaxMicros != nil {
		limit = *c.id.RunMaxMicros
	}
	if c.id.KeyRunMaxMicros != nil {
		limit = min(limit, *c.id.KeyRunMaxMicros)
	}
	return limit
}

// requestedLimit reads maxTotalChargeUsd. It returns zero when it is absent.
func requestedLimit(query url.Values) (int64, error) {
	values, ok := query["maxTotalChargeUsd"]
	if !ok {
		return 0, nil
	}
	if len(values) == 1 {
		if n, err := money.ParseUSD(values[0]); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, fail(http.StatusBadRequest, "invalid-value", "maxTotalChargeUsd must be one positive number.")
}

// requestedMemory reads the memory in MB. It returns zero when it is absent.
func requestedMemory(query url.Values) (int64, error) {
	values, ok := query["memory"]
	if !ok {
		return 0, nil
	}
	if len(values) == 1 {
		if n, err := strconv.ParseInt(values[0], 10, 64); err == nil && n > 0 {
			return n, nil
		}
	}
	return 0, fail(http.StatusBadRequest, "invalid-value", "memory must be one positive whole number of megabytes.")
}

// memory is what a new run will have, as far as that is known.
func (h *Handler) memory(c *call, t *target, requested int64) int64 {
	if requested > 0 {
		return requested
	}
	if t.memoryMB > 0 || t.taskID == "" {
		return t.memoryMB
	}
	// A task without its own setting leaves it to the Actor.
	a, err := h.Client.Actor(c.ctx, t.actorID)
	if err != nil || a == nil {
		// The start assumes enough then.
		h.Log.Warn("the memory of a task's Actor is not known", "actor", t.actorID, "err", err)
		return 0
	}
	return a.Memory.MB()
}

// chargeLimit is the limit of a new run: what the client asked for, within
// what the account allows.
func (h *Handler) chargeLimit(c *call, query url.Values) (int64, error) {
	n, err := requestedLimit(query)
	if limit := h.runMax(c); err == nil && (n == 0 || n > limit) {
		n = limit
	}
	return n, err
}

// startRun handles async starts and both sync forms. A sync request becomes an
// async start plus a wait, because the upstream sync endpoints do not say
// which run they started.
func (h *Handler) startRun(c *call) error {
	if c.m.Kind == policy.StartRun {
		return h.start(c)
	}
	// Everything until the first byte of the result counts.
	client := c.ctx
	ctx, cancel := context.WithTimeout(client, h.SyncTimeout)
	defer cancel()
	c.ctx = ctx
	err := h.start(c)
	if err == nil || ctx.Err() == nil || client.Err() != nil {
		return err
	}
	if _, ok := errors.AsType[*failure](err); ok {
		return err
	}
	if _, ok := errors.AsType[*apify.Error](err); ok {
		return err
	}
	return h.timedOut()
}

// timedOut is the answer of the upstream sync endpoints. The run goes on.
func (h *Handler) timedOut() error {
	return fail(http.StatusRequestTimeout, "run-timeout-exceeded",
		fmt.Sprintf("Actor run exceeded the timeout of %d seconds for this API endpoint", int(h.SyncTimeout.Seconds())))
}

func (h *Handler) start(c *call) error {
	if err := c.active(); err != nil {
		return err
	}
	query, err := startQuery(c)
	if err != nil {
		return err
	}
	t, err := h.target(c)
	if err != nil {
		return err
	}
	// Reading the input and its cache key cost memory and time, so a caller who
	// cannot start anything does not get that far, not even for a shared result.
	if err := h.Runs.CheckRoom(c.ctx, c.id.AccountID, c.id.KeyID); err != nil {
		return startError(err)
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	limit, err := h.chargeLimit(c, query)
	if err != nil {
		return err
	}
	memory, err := requestedMemory(query)
	if err != nil {
		return err
	}
	query.Set("maxTotalChargeUsd", money.USD(limit))
	p, err := h.plan(c, t, query, body)
	if err != nil {
		return err
	}
	for follows, conflicts := 0, 0; ; {
		if p.read && follows < maxFollows {
			result, err := h.fromCache(c, &p)
			if err != nil || result == cacheAnswered {
				return err
			}
			if result == cacheFailed {
				follows++
				continue
			}
		}
		run, resp, err := h.launch(c, t, query, body, p, limit, memory)
		if errors.Is(err, runs.ErrInFlight) {
			if conflicts++; follows >= maxFollows || conflicts >= maxConflicts {
				p.key = nil
			}
			continue
		}
		if err != nil {
			return err
		}
		c.w.Header().Set(cacheHeader, p.description)
		if run == nil {
			writeBuffered(c.w, resp)
			return nil
		}
		c.w.Header().Set(runHeader, run.ID)
		if c.m.Kind == policy.StartRun {
			return h.answerAsync(c, run.ID, p.left(), resp, nil)
		}
		if run, err = h.await(c.ctx, run); err != nil {
			return err
		}
		return h.answerSync(c, run)
	}
}

type cacheResult int

const (
	cacheEmpty    cacheResult = iota // nothing to share
	cacheAnswered                    // the response was sent
	cacheFailed                      // the shared run failed or changed while we waited
)

// fromCache answers from a shared run if it can.
func (h *Handler) fromCache(c *call, p *plan) (cacheResult, error) {
	hit, err := h.cache.Find(c.ctx, p.key, p.ttl)
	if err != nil {
		return h.lookupFailed(c, p, err)
	}
	if hit == nil {
		return cacheEmpty, nil
	}
	async := c.m.Kind == policy.StartRun
	if !hit.Run.Terminal() && (!async || p.left() > 0) {
		ctx := c.ctx
		if async {
			if p.until.IsZero() {
				p.until = time.Now().Add(p.wait)
			}
			var cancel context.CancelFunc
			ctx, cancel = context.WithDeadline(ctx, p.until)
			defer cancel()
		}
		_, err := h.await(ctx, hit.Run)
		if c.ctx.Err() != nil {
			return cacheEmpty, c.ctx.Err()
		}
		if err != nil && ctx.Err() == nil {
			h.Log.Warn("a shared run could not be followed", "apify_run", hit.Run.ID, "err", err)
			return cacheFailed, nil
		}
		// Nobody has looked at the result yet.
		if hit, err = h.cache.Recheck(c.ctx, hit); err != nil {
			return h.lookupFailed(c, p, err)
		}
		if hit == nil || (!async && !hit.Run.Terminal()) {
			return cacheFailed, nil
		}
	}
	err = h.cache.Use(c.ctx, c.id, hit, p.ttl)
	if errors.Is(err, cache.ErrStale) {
		return cacheFailed, nil
	}
	if err != nil {
		return cacheEmpty, err
	}
	c.w.Header().Set(cacheHeader, cacheHit)
	c.w.Header().Set(runHeader, hit.Run.ID)
	if !async {
		return cacheAnswered, h.answerSync(c, hit.Run)
	}
	hit.Response.Status = http.StatusCreated
	wait := p.left()
	if hit.Run.Terminal() {
		wait = 0
	}
	return cacheAnswered, h.answerAsync(c, hit.Run.ID, wait, hit.Response, redactRun)
}

// lookupFailed falls back to a run that stays out of the cache, which may still
// hold a good entry. A paid run is better than an error.
func (h *Handler) lookupFailed(c *call, p *plan, err error) (cacheResult, error) {
	if c.ctx.Err() != nil {
		return cacheEmpty, c.ctx.Err()
	}
	h.Log.Warn("cache lookup failed", "err", err)
	p.key, p.read = nil, false
	return cacheEmpty, nil
}

func (h *Handler) launch(c *call, t *target, query url.Values, body []byte, use plan, limit, memory int64) (*apify.Run, *apify.Response, error) {
	p, err := h.Runs.Begin(c.ctx, runs.Spec{AccountID: c.id.AccountID, KeyID: c.id.KeyID, ActorID: t.actorID, TaskID: t.taskID, MaxMicros: limit, MemoryMB: h.memory(c, t, memory), CacheKey: use.key, Refresh: !use.read})
	if err != nil {
		return nil, nil, startError(err)
	}
	// The rest is for the answer. The proxy also waits by itself, after it has
	// recorded the run.
	q := url.Values{}
	for _, name := range startOptions {
		if v, ok := query[name]; ok {
			q[name] = v
		}
	}
	if !h.AllowFullPermissionActors {
		// A full-permission run could read every tenant's data.
		q.Set(permissionOption, apify.LimitedPermissions)
	}
	run, resp, err := h.Runs.Launch(c.ctx, p, t.path, q, upstreamHeader(c.r.Header), body)
	if resp != nil {
		// It points at the upstream API, where the caller's key is not valid.
		resp.Header.Del("Location")
	}
	return run, resp, startError(err)
}

func startError(err error) error {
	switch {
	case errors.Is(err, runs.ErrSuspended):
		return fail(http.StatusPaymentRequired, "account-suspended", "This account is suspended. Contact the proxy operator.")
	case errors.Is(err, runs.ErrOverLimit):
		return fail(http.StatusPaymentRequired, "spend-limit-reached", "This account has too little room left in its monthly spend limit, which all its keys and tokens share. Open runs hold part of it until they end, and a run with less memory needs less. It starts again on the first day of the next month (UTC). Contact the proxy operator to raise it.")
	case errors.Is(err, runs.ErrKeyLimit):
		return fail(http.StatusPaymentRequired, "token-limit-reached", "This API key has too little room left in its own spend limit. Open runs hold part of it until they end, and a run with less memory needs less. Ask for a new key to spend more.")
	case errors.Is(err, runs.ErrRunLimit):
		return fail(http.StatusPaymentRequired, "run-limit-reached", "This run has used up its charge limit, or the limit is above what one run may cost now. Resurrect it once it has ended, which sets a new limit.")
	case errors.Is(err, runs.ErrRunRoom):
		return fail(http.StatusPaymentRequired, "run-limit-reached", "The limit per run is too low for a run with this much memory. Use less memory.")
	case errors.Is(err, runs.ErrKeyRuns):
		return fail(http.StatusTooManyRequests, "too-many-open-runs", "This API key has too many open runs. Wait until one ends, or abort one.")
	case errors.Is(err, runs.ErrAccountRuns):
		return fail(http.StatusTooManyRequests, "too-many-open-runs", "This account has too many open runs, counting all its keys and tokens. Wait until one ends, or abort one.")
	case errors.Is(err, runs.ErrPayer):
		return fail(http.StatusForbidden, "run-of-another-organization", "This run is from before the account had its current HCB organization, so it cannot go on. Start a new one.")
	case errors.Is(err, runs.ErrKeyEnded):
		return fail(http.StatusUnauthorized, "user-or-token-not-found", "The API key is not valid.")
	case errors.Is(err, runs.ErrOtherKey):
		return fail(http.StatusForbidden, "insufficient-permissions", "An API key with its own spend limit can only continue runs that it started.")
	case errors.Is(err, runs.ErrUnconfirmed):
		return fail(http.StatusBadGateway, "run-start-unconfirmed", "Apify did not confirm the start. The run may exist, so check before you start it again.")
	}
	return err
}

// answerAsync returns a run, waiting for it first when asked to. A non-nil
// edit changes the run object.
func (h *Handler) answerAsync(c *call, runID string, wait time.Duration, started *apify.Response, edit func(map[string]any)) error {
	answer := started
	if wait >= time.Second {
		q := url.Values{"waitForFinish": {strconv.Itoa(int(wait / time.Second))}}
		b, err := h.Client.Exchange(c.ctx, http.MethodGet, "/v2/actor-runs/"+url.PathEscape(runID), q, nil, nil)
		// The run has started, so a failed wait must not look like a failed
		// start.
		if err == nil && b.Status == http.StatusOK {
			h.observe(c.ctx, b)
			b.Status, answer = started.Status, b
		}
	}
	if edit != nil {
		return h.writeEdited(c, answer, edit)
	}
	writeBuffered(c.w, answer)
	return nil
}

// observe records a run object on its way to the client.
func (h *Handler) observe(ctx context.Context, b *apify.Response) {
	var run apify.Run
	if b.Status/100 != 2 {
		return
	}
	err := apify.DecodeData(b.Body, &run)
	if err == nil {
		err = h.Runs.Observe(ctx, &run)
	}
	if err != nil {
		// The background worker reads the run again later.
		h.Log.Warn("run could not be updated", "apify_run", run.ID, "err", err)
	}
}

// await polls a run until it ends or ctx does. It always returns the last copy.
func (h *Handler) await(ctx context.Context, run *apify.Run) (*apify.Run, error) {
	for !run.Terminal() {
		left := time.Minute
		if end, ok := ctx.Deadline(); ok {
			left = time.Until(end)
		}
		next, err := h.Client.Run(ctx, run.ID, left)
		pause := 100 * time.Millisecond
		if err != nil {
			if ctx.Err() != nil {
				return run, ctx.Err()
			}
			if ue, ok := errors.AsType[*apify.Error](err); ok && ue.Status/100 == 4 && ue.Status != http.StatusTooManyRequests && ue.Status != http.StatusRequestTimeout {
				return run, err
			}
			h.Log.Warn("polling a run failed; trying again", "apify_run", run.ID, "err", err)
			pause = time.Second
		} else if run = next; run.Terminal() {
			break
		}
		select {
		case <-ctx.Done():
			return run, ctx.Err()
		case <-time.After(pause):
		}
	}
	if err := h.Runs.Observe(ctx, run); err != nil {
		h.Log.Warn("run could not be updated", "apify_run", run.ID, "err", err)
	}
	return run, nil
}

// answerSync streams the result of a finished run with the status that the
// upstream sync endpoints use.
func (h *Handler) answerSync(c *call, run *apify.Run) error {
	if run.Status != apify.StatusSucceeded {
		return fail(http.StatusBadRequest, "run-failed", fmt.Sprintf("Actor run did not succeed (run ID: %s, status: %s).", run.ID, run.Status))
	}
	// The deadline is for the start of the result. The rest may take longer.
	ctx, cancel := context.WithCancelCause(c.r.Context())
	defer cancel(nil)
	began := func() error { return nil }
	if end, ok := c.ctx.Deadline(); ok {
		late := time.AfterFunc(time.Until(end), func() { cancel(h.timedOut()) })
		defer late.Stop()
		began = func() error {
			if !late.Stop() {
				return h.timedOut()
			}
			return nil
		}
	}
	r := c.r.Clone(ctx)
	r.Method, r.Body, r.ContentLength, r.Header = http.MethodGet, http.NoBody, 0, upstreamHeader(c.r.Header)
	r.Header.Del("Content-Type")
	r.Header.Del("Content-Encoding")
	if v := c.r.Header.Get("Accept-Encoding"); v != "" {
		r.Header.Set("Accept-Encoding", v)
	}
	if c.m.Kind == policy.RunSyncItems {
		h.fwd.forwardAs(c.w, r, "/v2/datasets/"+url.PathEscape(run.DefaultDatasetID)+"/items", dropParams(c.query, startOptions...),
			translation{statuses: map[int]int{http.StatusOK: http.StatusCreated}, began: began})
		return nil
	}
	q, _ := url.ParseQuery(c.query)
	key := q.Get("outputRecordKey")
	if key == "" {
		key = "OUTPUT"
	}
	// An Actor does not have to write an output record.
	h.fwd.forwardAs(c.w, r, "/v2/key-value-stores/"+url.PathEscape(run.DefaultKeyValueStoreID)+"/records/"+url.PathEscape(key), "",
		translation{statuses: map[int]int{http.StatusOK: http.StatusCreated, http.StatusNotFound: http.StatusCreated}, empty: []int{http.StatusNotFound}, began: began})
	return nil
}

// metamorphTarget resolves the Actor that a run is to change into. No option
// of that request limits the permissions, as forcePermissionLevel does for a
// start, so the Actor itself must be known to have limited ones now.
func (h *Handler) metamorphTarget(c *call, ident string) (*apify.Actor, error) {
	if h.AllowFullPermissionActors {
		return h.actor(c, ident)
	}
	a, err := h.usable(c, ident, h.Client.FreshActor)
	if err != nil {
		return nil, err
	}
	if a.PermissionLevel != apify.LimitedPermissions {
		return nil, fail(http.StatusForbidden, "full-permission-actor-not-allowed", "This Actor is not known to have limited permissions. It could have full access to the shared account, so the proxy does not run it.")
	}
	return a, nil
}

// reopen handles the operations that make a run spend again.
func (h *Handler) reopen(c *call, runID, op string) error {
	query, _ := url.ParseQuery(c.query)
	ident := query.Get("targetActorId")
	if c.m.Kind == policy.RunMetamorph && ident == "" {
		return fail(http.StatusBadRequest, "invalid-value", "targetActorId is required.")
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	if c.m.Kind == policy.RunMetamorph {
		// This comes after the body, which a client can send as slowly as it
		// likes, and before anything about the run changes.
		a, err := h.metamorphTarget(c, ident)
		if err != nil {
			return err
		}
		query.Set("targetActorId", a.ID)
	}
	if c.m.Kind == policy.RunResurrect {
		requested, err := requestedLimit(query)
		if err != nil {
			return err
		}
		memory, err := requestedMemory(query)
		if err != nil {
			return err
		}
		limit, err := h.Runs.Resurrect(c.ctx, runID, c.id.KeyID, requested, memory)
		if err != nil {
			return startError(err)
		}
		query.Set("maxTotalChargeUsd", money.USD(limit))
	} else if err := h.Runs.Reopen(c.ctx, runID, c.id.KeyID); err != nil {
		return startError(err)
	}
	// Like a start, this must be recorded even if the client leaves.
	ctx, cancel := h.Runs.Grace.Detach(c.ctx, 90*time.Second)
	defer cancel()
	b, err := h.Client.Exchange(ctx, http.MethodPost, "/v2/actor-runs/"+url.PathEscape(runID)+"/"+op, query, upstreamHeader(c.r.Header), body)
	if err != nil {
		return err
	}
	h.observe(ctx, b)
	return h.writeRun(c, b, tenant.Owner)
}
