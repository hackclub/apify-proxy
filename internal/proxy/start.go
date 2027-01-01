package proxy

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"time"

	"apify-proxy/internal/apify"
	"apify-proxy/internal/policy"
	"apify-proxy/internal/runs"
	"apify-proxy/internal/tenant"
)

// startOptions are query parameters of a start. They mean nothing, or
// something else, to the storage that a sync request returns.
var startOptions = []string{"timeout", "memory", "maxItems", "maxTotalChargeUsd", "restartOnError", "build", "webhooks",
	"forcePermissionLevel", "waitForFinish", "outputRecordKey"}

// target is a resolved Actor or task to start.
type target struct {
	actorID, taskID string
	path            string // upstream path of the start
}

func (h *Handler) target(c *call) (*target, error) {
	if c.m.Task != "" {
		t, err := h.task(c, c.m.Task)
		if err != nil {
			return nil, err
		}
		return &target{actorID: t.ActID, taskID: t.ID, path: "/v2/actor-tasks/" + url.PathEscape(t.ID) + "/runs"}, nil
	}
	a, err := h.actor(c, c.m.Actor)
	if err != nil {
		return nil, err
	}
	return &target{actorID: a.ID, path: "/v2/actors/" + url.PathEscape(a.ID) + "/runs"}, nil
}

// startRun handles async starts and both sync forms. A sync request becomes an
// async start plus a wait, because the upstream sync endpoints do not say
// which run they started.
func (h *Handler) startRun(c *call) error {
	began := time.Now()
	t, err := h.target(c)
	if err != nil {
		return err
	}
	body, err := c.body()
	if err != nil {
		return err
	}
	query, _ := url.ParseQuery(c.query)
	run, resp, err := h.launch(c, t, query, body)
	if err != nil {
		return err
	}
	if run == nil {
		writeBuffered(c.w, resp)
		return nil
	}
	if c.m.Kind == policy.StartRun {
		return h.answerAsync(c, run.ID, query, resp)
	}
	if run, err = h.await(c.ctx, run, began.Add(h.SyncTimeout)); err != nil {
		return err
	}
	return h.answerSync(c, run)
}

func (h *Handler) launch(c *call, t *target, query url.Values, body []byte) (*apify.Run, *apify.Response, error) {
	p, err := h.Runs.Begin(c.ctx, runs.Spec{AccountID: c.id.AccountID, KeyID: c.id.KeyID, ActorID: t.actorID, TaskID: t.taskID})
	if err != nil {
		return nil, nil, startError(err)
	}
	q := url.Values{}
	for k, v := range query {
		q[k] = v
	}
	// The proxy waits by itself, after it has recorded the run.
	q.Del("waitForFinish")
	q.Del("outputRecordKey")
	if !h.AllowFullPermissionActors {
		// A full-permission run could read every tenant's data.
		q.Set("forcePermissionLevel", "LIMITED_PERMISSIONS")
	}
	run, resp, err := h.Runs.Launch(c.ctx, p, t.path, q, upstreamHeader(c.r.Header), body)
	return run, resp, startError(err)
}

func startError(err error) error {
	switch {
	case errors.Is(err, runs.ErrSuspended):
		return fail(http.StatusPaymentRequired, "account-suspended", "This account is suspended. Contact the proxy operator.")
	case errors.Is(err, runs.ErrUnconfirmed):
		return fail(http.StatusBadGateway, "run-start-unconfirmed", "Apify did not confirm the start. The run may exist, so check before you start it again.")
	}
	return err
}

// answerAsync returns the started run, waiting for it first when asked to.
func (h *Handler) answerAsync(c *call, runID string, query url.Values, started *apify.Response) error {
	if wait, err := strconv.ParseFloat(query.Get("waitForFinish"), 64); err == nil && wait >= 1 {
		q := url.Values{"waitForFinish": {strconv.Itoa(int(min(wait, 60)))}}
		b, err := h.Client.Exchange(c.ctx, http.MethodGet, "/v2/actor-runs/"+url.PathEscape(runID), q, nil, nil)
		if err == nil && b.Status == http.StatusOK {
			h.observe(c.ctx, b)
			b.Status = started.Status
			writeBuffered(c.w, b)
			return nil
		}
		// The run has started, so a failed wait must not look like a failed
		// start.
	}
	writeBuffered(c.w, started)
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
				return nil, ctx.Err()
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
			return nil, ctx.Err()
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
	if err := h.Runs.Reopen(c.ctx, runID); err != nil {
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
