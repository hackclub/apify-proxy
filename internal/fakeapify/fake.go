// Package fakeapify is an in-memory imitation of the upstream API for tests.
// It behaves like one shared account: it knows nothing about proxy tenants.
package fakeapify

import (
	"compress/gzip"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// Token is the only credential the fake accepts, unless TwoTokens is set.
const Token = "upstream-token-example"

// RunToken is the credential for starting runs when TwoTokens is set.
const RunToken = "start-only-credential-example"

// Outcome says how a run ends.
type Outcome struct {
	Status string // default SUCCEEDED
	Items  string // JSON array, default one item
	Output string // the OUTPUT record, optional
	Cost   string // usageTotalUsd, default 0.01; "missing" omits it
	// Delay is how long the run lasts. Negative means until Finish is called.
	Delay time.Duration
}

// Run is one upstream run.
type Run struct {
	ID, ActID, TaskID, Status, Cost, UserAgent, Parent string
	Dataset, Store, Queue                              string
	Started                                            time.Time
	Finished                                           *time.Time
	MaxCharge                                          string
	Memory                                             string
	Query                                              string
	Body                                               []byte
	outcome                                            Outcome
}

// Storage is one upstream storage.
type Storage struct {
	Kind, ID, Name string
	Created        time.Time
	Items          string
	Records        map[string]string
}

// Request is one request the fake received.
type Request struct{ Method, Path, Query, Auth string }

// Server is the fake.
type Server struct {
	*httptest.Server
	mu       sync.Mutex
	n        int
	runs     map[string]*Run
	storages map[string]*Storage
	requests []Request

	// TwoTokens makes the fake accept RunToken for starting a run and Token for
	// everything else, and refuse each of them for the other's requests.
	TwoTokens bool
	// Memory is the default memory in MB of an Actor or a saved task.
	Memory map[string]int
	// HideEnd leaves finishedAt out of run objects.
	HideEnd bool
	// Plan chooses the outcome of a new run.
	Plan func(actor string, body []byte) Outcome
	// Intercept runs first. Returning true means it answered.
	Intercept func(w http.ResponseWriter, r *http.Request) bool
	// AfterStart runs once a run exists but before the answer. Returning true
	// means it answered, which imitates an answer lost on the way.
	AfterStart func(w http.ResponseWriter, run *Run) bool
}

// Actors known to the fake: ID to attributes.
var actors = map[string]map[string]any{
	"actPublic1":  {"id": "actPublic1", "name": "scraper", "username": "example", "isPublic": true, "actorPermissionLevel": "LIMITED_PERMISSIONS"},
	"actPublic2":  {"id": "actPublic2", "name": "crawler", "username": "example", "isPublic": true, "actorPermissionLevel": "LIMITED_PERMISSIONS"},
	"actFull":     {"id": "actFull", "name": "full", "username": "example", "isPublic": true, "actorPermissionLevel": "FULL_PERMISSIONS"},
	"actPrivate1": {"id": "actPrivate1", "name": "private", "username": "shared", "isPublic": false, "actorPermissionLevel": "LIMITED_PERMISSIONS"},
}

// New starts a fake that stops with the test.
func New(t testing.TB) *Server {
	s := &Server{runs: map[string]*Run{}, storages: map[string]*Storage{}}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

func (s *Server) id(prefix string) string {
	s.n++
	return fmt.Sprintf("%s%06d", prefix, s.n)
}

// Change sets hooks while the fake is in use.
func (s *Server) Change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

// Requests returns what was received so far.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Request(nil), s.requests...)
}

// Runs returns copies of all runs in start order.
func (s *Server) Runs() []Run {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Run
	for _, r := range s.runs {
		s.tick(r)
		out = append(out, *r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// Start creates a run directly, as another user of the shared account would.
func (s *Server) Start(actor, parent, cost string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.start(actor, "", nil, "", Outcome{Cost: cost})
	r.Parent = parent
	return r.ID
}

// StartRunning is Start for a run that lasts until Finish.
func (s *Server) StartRunning(actor, parent string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.start(actor, "", nil, "", Outcome{Delay: -1})
	r.Parent = parent
	return r.ID
}

// Finish ends a run now.
func (s *Server) Finish(id, status, cost string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := time.Now().UTC()
	r := s.known(id)
	r.Status, r.Finished, r.Cost = status, &now, cost
}

// SetCost changes the reported cost of a run.
func (s *Server) SetCost(id, cost string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known(id).Cost = cost
}

// Age moves every run into the past.
func (s *Server) Age(d time.Duration) {
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, r := range s.runs {
		s.tick(r)
		r.Started = r.Started.Add(-d)
		if r.Finished != nil {
			end := r.Finished.Add(-d)
			r.Finished = &end
		}
	}
}

func (s *Server) known(id string) *Run {
	r, ok := s.runs[id]
	if !ok || r == nil {
		panic("fakeapify: no run " + id)
	}
	return r
}

// Forget deletes a run.
func (s *Server) Forget(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.runs, id)
}

// AddStorage creates a storage outside the proxy.
func (s *Server) AddStorage(kind, name string, created time.Time) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.storage(kind, name, created).ID
}

// DeleteStorage removes a storage, as retention would.
func (s *Server) DeleteStorage(id string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.storages, id)
}

func (s *Server) storage(kind, name string, created time.Time) *Storage {
	st := &Storage{Kind: kind, ID: s.id("st"), Name: name, Created: created.UTC(), Items: "[]", Records: map[string]string{}}
	s.storages[st.ID] = st
	return st
}

func (s *Server) start(actor, task string, body []byte, userAgent string, o Outcome) *Run {
	if o.Status == "" {
		o.Status = "SUCCEEDED"
	}
	if o.Items == "" {
		o.Items = `[{"title":"Example"}]`
	}
	if o.Cost == "" {
		o.Cost = "0.01"
	}
	now := time.Now().UTC()
	r := &Run{ID: s.id("run"), ActID: actor, TaskID: task, Status: "RUNNING", Cost: "0", UserAgent: userAgent, Started: now, Body: body, outcome: o}
	d, kv, q := s.storage("dataset", "", now), s.storage("key-value-store", "", now), s.storage("request-queue", "", now)
	d.Items = o.Items
	kv.Records["INPUT"] = string(body)
	if o.Output != "" {
		kv.Records["OUTPUT"] = o.Output
	}
	r.Dataset, r.Store, r.Queue = d.ID, kv.ID, q.ID
	s.runs[r.ID] = r
	return r
}

// tick ends a run whose time has come.
func (s *Server) tick(r *Run) {
	if r.Finished == nil && r.outcome.Delay >= 0 && time.Since(r.Started) >= r.outcome.Delay {
		end := r.Started.Add(r.outcome.Delay)
		r.Status, r.Finished, r.Cost = r.outcome.Status, &end, r.outcome.Cost
	}
}

// JSON renders a run like the upstream API.
func (r *Run) JSON() map[string]any {
	m := map[string]any{
		"id": r.ID, "actId": r.ActID, "userId": "sharedUser", "status": r.Status, "startedAt": r.Started, "finishedAt": r.Finished,
		"buildId": "build1", "buildNumber": "1.0.1", "containerUrl": "https://container.example.com",
		"meta":             map[string]any{"origin": "API", "clientIp": "192.0.2.10", "userAgent": r.UserAgent},
		"options":          map[string]any{"maxTotalChargeUsd": json.RawMessage(orNull(r.MaxCharge)), "memoryMbytes": json.RawMessage(orNull(r.Memory))},
		"defaultDatasetId": r.Dataset, "defaultKeyValueStoreId": r.Store, "defaultRequestQueueId": r.Queue,
	}
	if r.Parent != "" {
		m["meta"].(map[string]any)["actorRunId"] = r.Parent
	}
	if r.TaskID != "" {
		m["actorTaskId"] = r.TaskID
	}
	if r.Cost != "missing" {
		m["usageTotalUsd"] = json.RawMessage(r.Cost)
		m["usageUsd"] = map[string]any{"ACTOR_COMPUTE_UNITS": json.RawMessage(r.Cost)}
	}
	return m
}

func orNull(s string) string {
	if s == "" {
		return "null"
	}
	return s
}

func data(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"data": v})
}

// Fail writes an upstream-shaped error.
func Fail(w http.ResponseWriter, status int, kind string) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_, _ = fmt.Fprintf(w, `{"error":{"type":%q,"message":"example"}}`, kind)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	if r.Header.Get("Content-Encoding") == "gzip" {
		if zr, err := gzip.NewReader(strings.NewReader(string(body))); err == nil {
			body, _ = io.ReadAll(zr)
			_ = zr.Close()
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, Request{r.Method, r.URL.EscapedPath(), r.URL.RawQuery, r.Header.Get("Authorization")})
	intercept, two := s.Intercept, s.TwoTokens
	s.mu.Unlock()
	want, other := Token, ""
	if two {
		other = RunToken
		if StartsRun(r.Method, r.URL.Path) {
			want, other = other, want
		}
	}
	switch token := strings.TrimPrefix(r.Header.Get("Authorization"), "Bearer "); {
	case token == want:
	case token != "" && token == other:
		Fail(w, 403, "insufficient-permissions")
		return
	default:
		Fail(w, 401, "user-or-token-not-found")
		return
	}
	if intercept != nil && intercept(w, r) {
		return
	}
	seg := strings.Split(strings.Trim(r.URL.Path, "/"), "/")
	seg = append(seg, "", "", "", "", "")
	switch seg[1] {
	case "store":
		data(w, 200, map[string]any{"items": []any{}})
	case "users":
		data(w, 200, map[string]any{"id": "sharedUser", "username": "shared", "email": "shared@example.com", "proxy": map[string]any{"password": "proxy-password-example"}})
	case "actors", "acts":
		s.actor(w, r, seg, body)
	case "actor-tasks":
		s.task(w, r, seg, body)
	case "actor-runs":
		s.run(w, r, seg)
	case "logs":
		_, _ = io.WriteString(w, "log of "+seg[2])
	case "datasets", "key-value-stores", "request-queues":
		s.storageHTTP(w, r, seg, body)
	default:
		Fail(w, 404, "page-not-found")
	}
}

// StartsRun reports whether a request starts a new run of an Actor or a task.
func StartsRun(method, path string) bool {
	seg := strings.Split(strings.Trim(path, "/"), "/")
	return method == http.MethodPost && len(seg) == 4 && slices.Contains([]string{"actors", "acts", "actor-tasks"}, seg[1]) &&
		slices.Contains([]string{"runs", "run-sync", "run-sync-get-dataset-items"}, seg[3])
}

func findActor(ident string) map[string]any {
	for id, a := range actors {
		if ident == id || ident == a["username"].(string)+"~"+a["name"].(string) {
			return a
		}
	}
	return nil
}

func (s *Server) actor(w http.ResponseWriter, r *http.Request, seg []string, body []byte) {
	if seg[2] == "" {
		data(w, 200, map[string]any{"items": []any{actors["actPrivate1"]}})
		return
	}
	a := findActor(seg[2])
	if a == nil {
		Fail(w, 404, "record-not-found")
		return
	}
	if seg[3] == "runs" && r.Method == "POST" {
		s.startHTTP(w, r, a["id"].(string), "", body)
		return
	}
	switch strings.Join(seg[3:6], "/") {
	case "//":
		data(w, 200, s.withMemory(actorDetails(a), "defaultRunOptions"))
	case "builds/default/":
		data(w, 200, defaultBuild(a))
	case "builds/default/openapi.json":
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		_, _ = io.WriteString(w, OpenAPI)
	default:
		data(w, 200, a)
	}
}

// OpenAPI is the definition of every build. Unlike other answers it has no
// "data" object.
const OpenAPI = `{"openapi":"3.0.1","info":{"title":"Example","version":"1.0","x-build-id":"build1"},"paths":{},"components":{"schemas":{"inputSchema":{"type":"object","properties":{"versions":{"type":"array"},"envVars":{"type":"array"}}}}}}`

// version has everything that Apify documents for a version. Each setting that
// only the Actor's developer should see contains "version-secret".
func version() map[string]any {
	return map[string]any{
		"versionNumber": "1.0", "sourceType": "SOURCE_FILES", "buildTag": "latest", "applyEnvVarsToBuild": true,
		"envVars":     []any{map[string]any{"name": "API_KEY", "value": "version-secret-env", "isSecret": false}, map[string]any{"name": "HIDDEN", "isSecret": true, "valueHash": "version-secret-hash"}},
		"sourceFiles": []any{map[string]any{"name": "src/main.js", "format": "TEXT", "content": "version-secret-source"}, map[string]any{"name": "src", "folder": true}},
		"gitRepoUrl":  "https://version-secret-git@git.example.com/actor", "gitHubGistUrl": "https://gist.example.com/version-secret-gist",
		"tarballUrl": "https://files.example.com/actor.zip?signature=version-secret-tarball", "actorPath": "actors/version-secret-path",
		"githubWebhookId": 1, "gitlabWebhookId": 2, "bitbucketWebhookId": "version-secret-webhook",
	}
}

func actorDetails(a map[string]any) map[string]any {
	m := maps.Clone(a)
	maps.Copy(m, map[string]any{
		"userId": "sharedUser", "title": "Example <Actor>", "description": "An example", "createdAt": "2026-01-01T00:00:00.000Z", "modifiedAt": "2026-01-02T00:00:00.000Z",
		"stats": map[string]any{"totalRuns": json.RawMessage("9007199254740993")}, "versions": []any{version(), map[string]any{"versionNumber": "0.1", "sourceType": nil, "buildTag": nil}},
		"defaultRunOptions": map[string]any{"build": "latest", "timeoutSecs": 60}, "exampleRunInput": map[string]any{"body": "{}", "contentType": "application/json"},
		"taggedBuilds": map[string]any{"latest": map[string]any{"buildId": "build1", "buildNumber": "1.0.1"}}, "pricingInfos": []any{map[string]any{"pricingModel": "FREE"}},
		"actorStandby": map[string]any{"isEnabled": false}, "readmeSummary": "An example", "isDeprecated": false, "categories": []any{"AI"},
	})
	return m
}

func defaultBuild(a map[string]any) map[string]any {
	return map[string]any{
		"id": "build1", "actId": a["id"], "userId": "sharedUser", "status": "SUCCEEDED", "buildNumber": "1.0.1", "startedAt": "2026-01-01T00:00:00.000Z", "finishedAt": "2026-01-01T00:01:00.000Z",
		"meta": map[string]any{"origin": "WEB"}, "inputSchema": "{}", "readme": "# Example", "actVersion": version(),
		"actorDefinition": map[string]any{
			"actorSpecification": 1, "name": a["name"], "version": "1.0", "buildTag": "latest", "environmentVariables": map[string]any{"API_KEY": "version-secret-definition"},
			"dockerfile": "./Dockerfile", "readme": "# Example", "input": map[string]any{"type": "object", "properties": map[string]any{"envVars": map[string]any{"type": "array"}}},
			"storages": map[string]any{"dataset": map[string]any{"actorSpecification": 1}}, "minMemoryMbytes": 256, "webServerSchema": map[string]any{"openapi": "3.0.1"}, "webServerMcpPath": "/mcp",
		},
	}
}

// withMemory adds the options of an Actor or a task, if it has any.
func (s *Server) withMemory(attributes map[string]any, options string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := map[string]any{}
	maps.Copy(out, attributes)
	if n := s.Memory[fmt.Sprint(out["id"])]; n > 0 {
		out[options] = map[string]any{"build": "latest", "memoryMbytes": n}
	}
	return out
}

func (s *Server) task(w http.ResponseWriter, r *http.Request, seg []string, body []byte) {
	if seg[2] != "task1" && seg[2] != "shared~saved" {
		Fail(w, 404, "record-not-found")
		return
	}
	if seg[3] == "runs" && r.Method == "POST" {
		s.startHTTP(w, r, "actPublic1", "task1", body)
		return
	}
	data(w, 200, s.withMemory(map[string]any{"id": "task1", "actId": "actPublic1", "name": "saved", "modifiedAt": "2026-01-01T00:00:00.000Z"}, "options"))
}

func (s *Server) startHTTP(w http.ResponseWriter, r *http.Request, actor, task string, body []byte) {
	o := Outcome{}
	s.mu.Lock()
	plan := s.Plan
	s.mu.Unlock()
	if plan != nil {
		o = plan(actor, body)
	}
	s.mu.Lock()
	run := s.start(actor, task, body, r.UserAgent(), o)
	run.MaxCharge = r.URL.Query().Get("maxTotalChargeUsd")
	run.Memory = r.URL.Query().Get("memory")
	run.Query = r.URL.RawQuery
	after := s.AfterStart
	js := run.JSON()
	s.mu.Unlock()
	if after != nil && after(w, run) {
		return
	}
	w.Header().Set("Location", s.URL+"/v2/actor-runs/"+run.ID)
	data(w, 201, js)
}

func (s *Server) run(w http.ResponseWriter, r *http.Request, seg []string) {
	if seg[2] == "" {
		s.listRuns(w, r)
		return
	}
	wait, _ := strconv.Atoi(r.URL.Query().Get("waitForFinish"))
	deadline := time.Now().Add(time.Duration(wait) * time.Second)
	for {
		s.mu.Lock()
		run := s.runs[seg[2]]
		if run == nil {
			s.mu.Unlock()
			Fail(w, 404, "record-not-found")
			return
		}
		s.tick(run)
		if seg[3] == "log" {
			s.mu.Unlock()
			_, _ = io.WriteString(w, "log of "+seg[2])
			return
		}
		if r.Method == "DELETE" {
			delete(s.runs, run.ID)
			s.mu.Unlock()
			w.WriteHeader(204)
			return
		}
		switch seg[3] {
		case "abort":
			if run.Finished == nil {
				now := time.Now().UTC()
				run.Status, run.Finished = "ABORTED", &now
			}
		case "resurrect", "reboot", "metamorph":
			run.Status, run.Finished = "RUNNING", nil
			run.outcome.Delay = -1
			if v := r.URL.Query().Get("maxTotalChargeUsd"); v != "" {
				run.MaxCharge = v
			}
			if v := r.URL.Query().Get("memory"); v != "" {
				run.Memory = v
			}
		}
		js, done := run.JSON(), run.Finished != nil
		if s.HideEnd {
			js["finishedAt"] = nil
		}
		s.mu.Unlock()
		if done || seg[3] != "" || time.Now().After(deadline) || r.Context().Err() != nil {
			data(w, 200, js)
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
}

func (s *Server) listRuns(w http.ResponseWriter, r *http.Request) {
	all := s.Runs()
	q := r.URL.Query()
	if q.Get("desc") == "1" {
		slices.Reverse(all)
	}
	offset, _ := strconv.Atoi(q.Get("offset"))
	limit, _ := strconv.Atoi(q.Get("limit"))
	after, _ := time.Parse(time.RFC3339Nano, q.Get("startedAfter"))
	items := []any{}
	total := 0
	for _, run := range all {
		if run.Started.Before(after) {
			continue
		}
		total++
		if total <= offset || (limit > 0 && len(items) >= limit) {
			continue
		}
		js := run.JSON()
		js["meta"] = map[string]any{"origin": "API"} // lists leave the rest out
		items = append(items, js)
	}
	data(w, 200, map[string]any{"total": total, "offset": offset, "limit": limit, "count": len(items), "items": items})
}

func (s *Server) storageHTTP(w http.ResponseWriter, r *http.Request, seg []string, body []byte) {
	kind := strings.TrimSuffix(seg[1], "s")
	s.mu.Lock()
	defer s.mu.Unlock()
	describe := func(st *Storage) map[string]any {
		m := map[string]any{"id": st.ID, "userId": "sharedUser", "createdAt": st.Created, "itemCount": 1, "urlSigningSecretKey": "signing-secret-example",
			"schema": map[string]any{"fields": "example"}, "fields": []string{"title", "meta/url", "tags/0/name", "tags/1/name", "0/odd"}}
		if st.Name != "" {
			m["name"] = st.Name
		}
		return m
	}
	if seg[2] == "" {
		name := r.URL.Query().Get("name")
		// Apify documents status 200 for a storage that exists already. The
		// fake does not tell the difference, so that nothing depends on it.
		for _, st := range s.storages {
			if name != "" && st.Kind == kind && st.Name == name {
				data(w, 201, describe(st))
				return
			}
		}
		data(w, 201, describe(s.storage(kind, name, time.Now())))
		return
	}
	st := s.storages[seg[2]]
	if name, ok := strings.CutPrefix(seg[2], "shared~"); ok && name != "" {
		for _, named := range s.storages {
			if named.Kind == kind && named.Name == name {
				st = named
			}
		}
	}
	if st == nil || st.Kind != kind {
		Fail(w, 404, "record-not-found")
		return
	}
	switch {
	case seg[3] == "" && r.Method == "DELETE":
		delete(s.storages, st.ID)
		w.WriteHeader(204)
	case seg[3] == "" && r.Method == "PUT":
		var in struct {
			Name *string `json:"name"`
		}
		_ = json.Unmarshal(body, &in)
		if in.Name != nil {
			st.Name = *in.Name
		}
		data(w, 200, describe(st))
	case seg[3] == "":
		data(w, 200, describe(st))
	case seg[3] == "items" && r.Method == "POST":
		st.Items = string(body)
		data(w, 201, map[string]any{})
	case seg[3] == "items":
		items := []json.RawMessage{}
		_ = json.Unmarshal([]byte(st.Items), &items)
		total := len(items)
		offset, _ := strconv.Atoi(r.URL.Query().Get("offset"))
		items = items[min(offset, total):]
		limit := "250000"
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
			items, limit = items[:min(n, len(items))], strconv.Itoa(n)
		}
		w.Header().Set("X-Apify-Pagination-Total", strconv.Itoa(total))
		w.Header().Set("X-Apify-Pagination-Offset", strconv.Itoa(offset))
		w.Header().Set("X-Apify-Pagination-Limit", limit)
		w.Header().Set("X-Apify-Pagination-Count", strconv.Itoa(len(items)))
		if r.URL.Query().Get("format") == "csv" {
			w.Header().Set("Content-Type", "text/csv; charset=utf-8")
			_, _ = io.WriteString(w, "title\nExample\n")
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		if items == nil {
			items = []json.RawMessage{}
		}
		_ = json.NewEncoder(w).Encode(items)
	case seg[3] == "keys":
		keys := slices.Sorted(maps.Keys(st.Records))
		after, limit := r.URL.Query().Get("exclusiveStartKey"), 1000
		keys = slices.DeleteFunc(keys, func(k string) bool { return k <= after })
		if n, err := strconv.Atoi(r.URL.Query().Get("limit")); err == nil {
			limit = n
		}
		v := map[string]any{"limit": limit, "isTruncated": len(keys) > limit, "exclusiveStartKey": after, "nextExclusiveStartKey": nil}
		if len(keys) > limit {
			keys = keys[:limit]
			v["nextExclusiveStartKey"] = keys[limit-1]
		}
		items := []any{}
		for _, k := range keys {
			items = append(items, map[string]any{"key": k, "size": len(st.Records[k]), "recordPublicUrl": "https://api.example.com/signed"})
		}
		v["items"], v["count"] = items, len(items)
		data(w, 200, v)
	case seg[3] == "records" && seg[4] != "":
		switch r.Method {
		case "PUT", "POST":
			st.Records[seg[4]] = string(body)
			w.WriteHeader(201)
		case "DELETE":
			delete(st.Records, seg[4])
			w.WriteHeader(204)
		default:
			v, ok := st.Records[seg[4]]
			if !ok {
				Fail(w, 404, "record-not-found")
				return
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			_, _ = io.WriteString(w, v)
		}
	default:
		data(w, 200, map[string]any{"items": []any{}})
	}
}
