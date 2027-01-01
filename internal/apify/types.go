package apify

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"time"

	"github.com/hackclub/apify-proxy/internal/money"
)

// Run statuses that matter here.
const (
	StatusSucceeded = "SUCCEEDED"
	StatusFailed    = "FAILED"
	StatusAborted   = "ABORTED"
	StatusTimedOut  = "TIMED-OUT"
)

// Run is the part of an Actor run that the service reads.
type Run struct {
	ID                     string       `json:"id"`
	ActID                  string       `json:"actId"`
	ActorTaskID            string       `json:"actorTaskId"`
	Status                 string       `json:"status"`
	StartedAt              *time.Time   `json:"startedAt"`
	FinishedAt             *time.Time   `json:"finishedAt"`
	BuildID                string       `json:"buildId"`
	BuildNumber            string       `json:"buildNumber"`
	DefaultDatasetID       string       `json:"defaultDatasetId"`
	DefaultKeyValueStoreID string       `json:"defaultKeyValueStoreId"`
	DefaultRequestQueueID  string       `json:"defaultRequestQueueId"`
	UsageTotalUSD          *json.Number `json:"usageTotalUsd"`
	Meta                   struct {
		Origin     string `json:"origin"`
		UserAgent  string `json:"userAgent"`
		ActorRunID string `json:"actorRunId"`
	} `json:"meta"`
	Options struct {
		MaxTotalChargeUSD *json.Number `json:"maxTotalChargeUsd"`
	} `json:"options"`
}

// Terminal reports whether the run has ended.
func (r *Run) Terminal() bool {
	switch r.Status {
	case StatusSucceeded, StatusFailed, StatusAborted, StatusTimedOut:
		return true
	}
	return false
}

// CostMicros returns the reported cost. A missing cost is unknown, not zero.
func (r *Run) CostMicros() (int64, error) {
	if r.UsageTotalUSD == nil {
		return 0, errors.New("run has no usageTotalUsd")
	}
	return money.ParseUSD(r.UsageTotalUSD.String())
}

// Validate rejects a response that does not describe a run.
func (r *Run) Validate() error {
	if r.ID == "" || r.Status == "" {
		return errors.New("response does not describe an Actor run")
	}
	return nil
}

// Run reads one run, waiting up to wait for it to finish.
func (c *Client) Run(ctx context.Context, id string, wait time.Duration) (*Run, error) {
	q := url.Values{}
	if s := int(wait / time.Second); s > 0 {
		q.Set("waitForFinish", strconv.Itoa(min(s, 60)))
	}
	var r Run
	if err := c.JSON(ctx, http.MethodGet, "/v2/actor-runs/"+url.PathEscape(id), q, &r); err != nil {
		return nil, err
	}
	return &r, r.Validate()
}

// Actor is the part of an Actor that decides who may use it.
type Actor struct {
	ID              string `json:"id"`
	Name            string `json:"name"`
	Username        string `json:"username"`
	IsPublic        bool   `json:"isPublic"`
	PermissionLevel string `json:"actorPermissionLevel"`
}

// FullPermissions is the level at which an Actor can read the whole account.
const FullPermissions = "FULL_PERMISSIONS"

type actorCache struct {
	mu      sync.Mutex
	entries map[string]actorEntry
}

type actorEntry struct {
	actor   Actor
	expires time.Time
}

const (
	actorTTL      = 5 * time.Minute
	actorCacheMax = 2000
)

// Actor looks up an Actor by ID or username~name. Successful lookups are
// remembered briefly.
func (c *Client) Actor(ctx context.Context, ident string) (*Actor, error) {
	now := time.Now()
	c.actors.mu.Lock()
	e, ok := c.actors.entries[ident]
	c.actors.mu.Unlock()
	if ok && now.Before(e.expires) {
		return &e.actor, nil
	}
	var a Actor
	if err := c.JSON(ctx, http.MethodGet, "/v2/actors/"+url.PathEscape(ident), nil, &a); err != nil {
		return nil, err
	}
	if a.ID == "" {
		return nil, errors.New("response does not describe an Actor")
	}
	c.actors.mu.Lock()
	defer c.actors.mu.Unlock()
	if c.actors.entries == nil || len(c.actors.entries) >= actorCacheMax {
		c.actors.entries = map[string]actorEntry{}
	}
	c.actors.entries[ident] = actorEntry{actor: a, expires: now.Add(actorTTL)}
	return &a, nil
}

// Task is the part of a saved task that decides what its runs do.
type Task struct {
	ID         string `json:"id"`
	ActID      string `json:"actId"`
	Name       string `json:"name"`
	ModifiedAt string `json:"modifiedAt"`
}

// Task reads a saved task.
func (c *Client) Task(ctx context.Context, ident string) (*Task, error) {
	var t Task
	if err := c.JSON(ctx, http.MethodGet, "/v2/actor-tasks/"+url.PathEscape(ident), nil, &t); err != nil {
		return nil, err
	}
	if t.ID == "" || t.ActID == "" {
		return nil, errors.New("response does not describe a task")
	}
	return &t, nil
}
