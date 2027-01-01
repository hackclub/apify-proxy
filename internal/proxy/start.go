package proxy

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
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

// startOptions are query parameters of a start. They mean nothing, or
// something else, to the storage that a sync request returns.
var startOptions = []string{"timeout", "memory", "maxItems", "maxTotalChargeUsd", "restartOnError", "build", "webhooks",
	"forcePermissionLevel", "waitForFinish", "outputRecordKey"}

// target is a resolved Actor or task to start.
type target struct {
	actorID, taskID string
	path            string // upstream path of the start
	cacheID         string
}

func (h *Handler) target(c *call) (*target, error) {
	if c.m.Task != "" {
		t, err := h.task(c, c.m.Task)
		if err != nil {
			return nil, err
		}
		return &target{actorID: t.ActID, taskID: t.ID, path: "/v2/actor-tasks/" + url.PathEscape(t.ID) + "/runs",
			cacheID: "task " + t.ID + " " + t.ModifiedAt}, nil
	}
	a, err := h.actor(c, c.m.Actor)
	if err != nil {
		return nil, err
	}
	return &target{actorID: a.ID, path: "/v2/actors/" + url.PathEscape(a.ID) + "/runs", cacheID: "actor " + a.ID}, nil
}

// Values of the cache header on start responses.
const (
	cacheHeader = "X-Apify-Proxy-Cache"
	runHeader   = "X-Apify-Proxy-Run-Id"
	cacheHit    = "HIT"
	cacheMiss   = "MISS"
	cacheBypass = "BYPASS"
)

// plan says how one start uses the cache.
type plan struct {
	key         []byte // nil when the result must stay private
	read        bool
	ttl         time.Duration
	description string
}

func (h *Handler) plan(c *call, t *target, query url.Values, body []byte) plan {
	p := plan{ttl: h.CacheTTL, description: cacheBypass}
	if s := c.id.CacheTTLSeconds; s != nil {
		p.ttl = time.Duration(*s) * time.Second
	}
	// A hit would not fire the caller's webhooks.
	if p.ttl <= 0 || query.Has("webhooks") {
		return p
	}
	p.read = true
	for v := range strings.SplitSeq(strings.ToLower(strings.Join(c.r.Header.Values("Cache-Control"), ",")), ",") {
		name, value, _ := strings.Cut(strings.TrimSpace(v), "=")
		switch name {
		case "no-store":
			p.read = false
			return p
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
	key, ok := cache.Key(t.cacheID, query, c.r.Header, body, h.MaxBodyBytes)
	if !ok {
		p.read = false
		return p
	}
	p.key = key
	if p.read {
		p.description = cacheMiss
	}
	return p
}

const (
	// maxFollows is how often a request follows a run that then fails, before
	// it starts its own.
	maxFollows = 3
	// maxConflicts bounds the races with other callers for the same key.
	maxConflicts = 10
)

// runMax is the most that one run of the caller may cost.
func (h *Handler) runMax(c *call) int64 {
	if c.id.RunMaxMicros != nil {
		return *c.id.RunMaxMicros
	}
	return h.Runs.RunMaxMicros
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
	if err := c.active(); err != nil {
		return err
	}
	deadline := time.Now().Add(h.SyncTimeout)
	t, err := h.target(c)
	if err != nil {
		return err
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	query, _ := url.ParseQuery(c.query)
	limit, err := h.chargeLimit(c, query)
	if err != nil {
		return err
	}
	query.Set("maxTotalChargeUsd", money.USD(limit))
	p := h.plan(c, t, query, body)
	for follows, conflicts := 0, 0; ; {
		if p.read && follows < maxFollows {
			result, err := h.fromCache(c, &p, query, deadline)
			if err != nil || result == cacheAnswered {
				return err
			}
			if result == cacheFailed {
				follows++
				continue
			}
		}
		run, resp, err := h.launch(c, t, query, body, p, limit)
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
			return h.answerAsync(c, run.ID, query, resp, nil)
		}
		if run, err = h.await(c.ctx, run, deadline); err != nil {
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
func (h *Handler) fromCache(c *call, p *plan, query url.Values, deadline time.Time) (cacheResult, error) {
	hit, err := h.cache.Find(c.ctx, p.key, p.ttl)
	if err != nil {
		if c.ctx.Err() != nil {
			return cacheEmpty, errClientGone
		}
		// A paid run is better than an error. It stays out of the cache, which
		// may still hold a good entry.
		h.Log.Warn("cache lookup failed", "err", err)
		p.key, p.read = nil, false
		return cacheEmpty, nil
	}
	if hit == nil {
		return cacheEmpty, nil
	}
	if c.m.Kind != policy.StartRun {
		run, err := h.await(c.ctx, hit.Run, deadline)
		if err != nil {
			return cacheEmpty, err
		}
		if run.Status != apify.StatusSucceeded {
			return cacheFailed, nil
		}
		hit.Run = run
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
	if c.m.Kind != policy.StartRun {
		return cacheAnswered, h.answerSync(c, hit.Run)
	}
	hit.Response.Status = http.StatusCreated
	return cacheAnswered, h.answerAsync(c, hit.Run.ID, query, hit.Response, redactRun)
}

func (h *Handler) launch(c *call, t *target, query url.Values, body []byte, use plan, limit int64) (*apify.Run, *apify.Response, error) {
	p, err := h.Runs.Begin(c.ctx, runs.Spec{AccountID: c.id.AccountID, KeyID: c.id.KeyID, ActorID: t.actorID, TaskID: t.taskID, MaxMicros: limit, CacheKey: use.key, Refresh: !use.read})
	if err != nil {
		return nil, nil, startError(err)
	}
	q := maps.Clone(query)
	// The proxy waits by itself, after it has recorded the run.
	q.Del("waitForFinish")
	q.Del("outputRecordKey")
	if !h.AllowFullPermissionActors {
		// A full-permission run could read every tenant's data.
		q.Set("forcePermissionLevel", "LIMITED_PERMISSIONS")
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
		return fail(http.StatusPaymentRequired, "spend-limit-reached", "This account has reached its monthly spend limit. Contact the proxy operator.")
	case errors.Is(err, runs.ErrUnconfirmed):
		return fail(http.StatusBadGateway, "run-start-unconfirmed", "Apify did not confirm the start. The run may exist, so check before you start it again.")
	}
	return err
}

// answerAsync returns a run, waiting for it first when asked to. A non-nil
// edit changes the run object.
func (h *Handler) answerAsync(c *call, runID string, query url.Values, started *apify.Response, edit func(map[string]any)) error {
	answer := started
	if wait, err := strconv.ParseFloat(query.Get("waitForFinish"), 64); err == nil && wait >= 1 {
		q := url.Values{"waitForFinish": {strconv.Itoa(int(min(wait, 60)))}}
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

var errClientGone = errors.New("the client left")

// await polls a run until it ends or the deadline passes.
func (h *Handler) await(ctx context.Context, run *apify.Run, deadline time.Time) (*apify.Run, error) {
	for !run.Terminal() {
		left := time.Until(deadline)
		if left <= 0 {
			return nil, fail(http.StatusRequestTimeout, "run-timeout-exceeded",
				fmt.Sprintf("Actor run exceeded the timeout of %d seconds for this API endpoint", int(h.SyncTimeout.Seconds())))
		}
		next, err := h.Client.Run(ctx, run.ID, left)
		pause := min(left, 100*time.Millisecond)
		if err != nil {
			if ctx.Err() != nil {
				return nil, errClientGone
			}
			if ue, ok := errors.AsType[*apify.Error](err); ok && ue.Status/100 == 4 && ue.Status != http.StatusTooManyRequests && ue.Status != http.StatusRequestTimeout {
				return nil, err
			}
			h.Log.Warn("polling a run failed; trying again", "apify_run", run.ID, "err", err)
			pause = min(left, time.Second)
		} else if run = next; run.Terminal() {
			break
		}
		select {
		case <-ctx.Done():
			return nil, errClientGone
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
	r := c.r.Clone(c.ctx)
	r.Method, r.Body, r.ContentLength, r.Header = http.MethodGet, http.NoBody, 0, upstreamHeader(c.r.Header)
	r.Header.Del("Content-Type")
	r.Header.Del("Content-Encoding")
	if v := c.r.Header.Get("Accept-Encoding"); v != "" {
		r.Header.Set("Accept-Encoding", v)
	}
	if c.m.Kind == policy.RunSyncItems {
		h.fwd.forwardAs(c.w, r, "/v2/datasets/"+url.PathEscape(run.DefaultDatasetID)+"/items", dropParams(c.query, startOptions...),
			map[int]int{http.StatusOK: http.StatusCreated}, nil)
		return nil
	}
	q, _ := url.ParseQuery(c.query)
	key := q.Get("outputRecordKey")
	if key == "" {
		key = "OUTPUT"
	}
	// An Actor does not have to write an output record.
	h.fwd.forwardAs(c.w, r, "/v2/key-value-stores/"+url.PathEscape(run.DefaultKeyValueStoreID)+"/records/"+url.PathEscape(key), "",
		map[int]int{http.StatusOK: http.StatusCreated, http.StatusNotFound: http.StatusCreated}, []int{http.StatusNotFound})
	return nil
}

// reopen handles the operations that make a run spend again.
func (h *Handler) reopen(c *call, runID, op string) error {
	query, _ := url.ParseQuery(c.query)
	if c.m.Kind == policy.RunMetamorph {
		ident := query.Get("targetActorId")
		if ident == "" {
			return fail(http.StatusBadRequest, "invalid-value", "targetActorId is required.")
		}
		a, err := h.actor(c, ident)
		if err != nil {
			return err
		}
		if a.PermissionLevel == apify.FullPermissions && !h.AllowFullPermissionActors {
			return fail(http.StatusForbidden, "full-permission-actor-not-allowed", "This Actor needs full access to the shared account, so the proxy does not run it.")
		}
		query.Set("targetActorId", a.ID)
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	if c.m.Kind == policy.RunResurrect {
		requested, err := requestedLimit(query)
		if err != nil {
			return err
		}
		limit, err := h.Runs.Resurrect(c.ctx, runID, h.runMax(c), requested)
		if err != nil {
			return startError(err)
		}
		query.Set("maxTotalChargeUsd", money.USD(limit))
	} else if err := h.Runs.Reopen(c.ctx, runID); err != nil {
		return startError(err)
	}
	// Like a start, this must be recorded even if the client leaves.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(c.ctx), 90*time.Second)
	defer cancel()
	b, err := h.Client.Exchange(ctx, http.MethodPost, "/v2/actor-runs/"+url.PathEscape(runID)+"/"+op, query, upstreamHeader(c.r.Header), body)
	if err != nil {
		return err
	}
	h.observe(ctx, b)
	return h.writeRun(c, b, tenant.Owner)
}
