package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/hackclub/apify-proxy/internal/logx"
	"github.com/hackclub/apify-proxy/internal/store"
)

// This file stands in for Apify's own MCP server, with its tool names and
// arguments. That server cannot be given the shared Apify token: it would run
// Actors directly at Apify, where no limit holds and nobody is billed, and read
// any run or storage of the shared account. So the work is split:
//
//   - Finding Actors and reading documentation goes to Apify's server, without
//     any token (see Upstream).
//   - Running Actors and reading runs and storages becomes a request to the
//     proxy's own /v2 API with the caller's token. There it gets what every
//     other request gets: the allowlist, the ownership check, the cache, the
//     reservation against the token and the account, metering, and the bill to
//     the organization that the token draws on.
//
// Every one of these tools needs a valid token. Actors that Apify's server
// offers as tools of their own run through call-actor here.

const needToken = toolError("this needs an Apify token. Call request_token to ask a person for one, and then pass it as the token argument")

// maxResult bounds the data in one answer.
const maxResult = 512 << 10

// authenticate finds the caller's token, in the arguments or in the header,
// and makes sure that it works.
func (s *Server) authenticate(c *call, argument string) (string, error) {
	key := argument
	if key == "" {
		key = c.key
	}
	if key == "" {
		return "", needToken
	}
	id, err := s.Store.Authenticate(c.ctx, key)
	if errors.Is(err, store.ErrNotFound) {
		if k, err := s.Runs.Key(c.ctx, key); err == nil {
			return "", toolError("this token is " + k.Status + ". Call request_token to ask for a new one")
		}
		return "", toolError("this token is not valid. Call request_token to ask for one")
	}
	if err != nil {
		return "", err
	}
	logx.SetAccount(c.ctx, id.AccountID)
	return key, nil
}

// --- Discovery, at Apify's server ---

// discovery lists the upstream tools, each with a token argument.
func (s *Server) discovery(ctx context.Context) []object {
	all, err := s.Apify.list(ctx)
	if err != nil {
		s.Log.Warn("the tools of Apify's MCP server could not be listed", "err", err)
	}
	out := []object{}
	for _, t := range all {
		in, ok := t["inputSchema"].(object)
		if !ok {
			continue
		}
		p := object{}
		if own, ok := in["properties"].(object); ok {
			maps.Copy(p, own)
		}
		p["token"] = tokenArgument
		schema := object{}
		maps.Copy(schema, in)
		schema["properties"] = p
		def := object{"name": t["name"], "inputSchema": schema}
		// The rest could point to things that only that server has.
		for _, k := range []string{"title", "description", "annotations"} {
			if t[k] != nil {
				def[k] = t[k]
			}
		}
		out = append(out, def)
	}
	return out
}

func (s *Server) discover(c *call, name string, raw json.RawMessage) (object, error) {
	args := object{}
	if err := json.Unmarshal(raw, &args); err != nil {
		return nil, toolError("the arguments must be an object")
	}
	token, _ := args["token"].(string)
	if _, err := s.authenticate(c, token); err != nil {
		return nil, err
	}
	delete(args, "token") // it stays here
	out, err := s.Apify.call(c.ctx, name, args)
	if err != nil {
		if c.ctx.Err() == nil {
			s.Log.Warn("a tool of Apify's MCP server failed", "tool", name, "err", err)
		}
		return nil, toolError("Apify's MCP server did not answer as expected; try again in a minute")
	}
	return out, nil
}

// --- Runs and storages, through the proxy's own API ---

// response keeps an answer of the API in memory, up to a size.
type response struct {
	header http.Header
	status int
	body   bytes.Buffer
	// tail keeps the end of a long body, not the start.
	tail     bool
	overflow bool
}

var errFull = errors.New("the answer is too large")

func (r *response) Header() http.Header { return r.header }

func (r *response) WriteHeader(status int) {
	if r.status == 0 && status >= 200 {
		r.status = status
	}
}

func (r *response) Write(b []byte) (int, error) {
	r.WriteHeader(http.StatusOK)
	n := len(b)
	if r.body.Len()+n > maxResult {
		r.overflow = true
		if !r.tail {
			return 0, errFull
		}
		if n > maxResult {
			b = b[n-maxResult:]
		}
		r.body.Next(max(0, r.body.Len()+len(b)-maxResult))
	}
	_, _ = r.body.Write(b)
	return n, nil
}

// api sends a request to the proxy's own API as the caller.
func (s *Server) api(c *call, key, method, path string, query url.Values, header http.Header, body []byte, tail bool) (out *response, err error) {
	// The caller leaving ends this too, as for any other request.
	req, err := http.NewRequestWithContext(c.ctx, method, path+"?"+query.Encode(), bytes.NewReader(body))
	if err != nil {
		return nil, toolError("an argument is malformed")
	}
	maps.Copy(req.Header, header)
	req.Header.Set("Authorization", "Bearer "+key)
	req.RemoteAddr = c.r.RemoteAddr
	out = &response{header: http.Header{}, tail: tail}
	func() {
		defer func() {
			// This is how net/http's proxy ends a response that broke off.
			if p := recover(); p != nil && p != http.ErrAbortHandler {
				panic(p)
			}
		}()
		s.API.ServeHTTP(out, req)
	}()
	if out.overflow && !tail {
		return nil, toolError("the result is too large for a tool; ask for less, or read it over HTTP at " + s.PublicURL + path + " with the token")
	}
	if c.ctx.Err() != nil {
		return nil, c.ctx.Err()
	}
	if out.status/100 == 2 {
		return out, nil
	}
	var e struct {
		Error struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(out.body.Bytes(), &e) != nil || e.Error.Message == "" {
		return nil, toolError(fmt.Sprintf("the request failed with status %d", out.status))
	}
	return nil, toolError(fmt.Sprintf("%s (%d %s)", strings.TrimSuffix(e.Error.Message, "."), out.status, e.Error.Type))
}

// apiTool describes a tool that is one request to the API.
type apiTool struct {
	name, title, description string
	required                 []string
	properties               object
	writes                   bool
	// request turns the arguments into a request.
	request func(a *arguments) (method, path string, query url.Values)
	// shape makes the result. By default that is the data object.
	shape func(a *arguments, r *response) (object, error)
}

// arguments are the arguments of any of these tools.
type arguments struct {
	Token   string          `json:"token"`
	Actor   string          `json:"actor"`
	Input   json.RawMessage `json:"input"`
	Wait    *int            `json:"waitSecs"`
	NoCache bool            `json:"noCache"`
	Options struct {
		Memory    json.Number `json:"memory"`
		Timeout   json.Number `json:"timeout"`
		Build     string      `json:"build"`
		MaxItems  json.Number `json:"maxItems"`
		MaxCharge json.Number `json:"maxTotalChargeUsd"`
	} `json:"callOptions"`
	RunID      string      `json:"runId"`
	Gracefully bool        `json:"gracefully"`
	Lines      *int        `json:"lines"`
	ActorID    string      `json:"actorId"`
	Status     string      `json:"status"`
	Dataset    string      `json:"datasetId"`
	Store      string      `json:"keyValueStoreId"`
	Key        string      `json:"recordKey"`
	StartKey   string      `json:"exclusiveStartKey"`
	Offset     json.Number `json:"offset"`
	Limit      json.Number `json:"limit"`
	Desc       bool        `json:"desc"`
	Unnamed    bool        `json:"unnamed"`
	Clean      bool        `json:"clean"`
	Fields     string      `json:"fields"`
	Omit       string      `json:"omit"`
	Flatten    string      `json:"flatten"`
}

const (
	maxWait     = 45
	defaultWait = 30
)

func (a *arguments) wait() string {
	if a.Wait == nil {
		return strconv.Itoa(defaultWait)
	}
	return strconv.Itoa(min(max(*a.Wait, 0), maxWait))
}

// query builds query parameters from pairs and leaves out empty ones.
func query(pairs ...string) url.Values {
	q := url.Values{}
	for i := 0; i+1 < len(pairs); i += 2 {
		if pairs[i+1] != "" {
			q.Set(pairs[i], pairs[i+1])
		}
	}
	return q
}

func flag(b bool) string {
	if b {
		return "1"
	}
	return ""
}

func or(n json.Number, fallback string) string {
	if n == "" {
		return fallback
	}
	return n.String()
}

func actorPath(actor string) string { return url.PathEscape(strings.Replace(actor, "/", "~", 1)) }

// storage is the path of a storage, given by its ID or by its run.
func (a *arguments) storage(kind, id string) string {
	if id == "" {
		return "/v2/actor-runs/" + url.PathEscape(a.RunID) + "/" + kind
	}
	return "/v2/" + kind + "s/" + url.PathEscape(strings.Replace(id, "/", "~", 1))
}

func (s *Server) apifyTools() []tool {
	runID := object{"runId": text("The ID of the run.")}
	wait := typed("integer", "How long to wait for the run to end, in seconds.", object{"minimum": 0, "maximum": maxWait, "default": defaultWait})
	page := object{"offset": typed("integer", "How many to skip.", object{"minimum": 0}), "limit": typed("integer", "How many to return.", object{"minimum": 1, "maximum": 20, "default": 10}),
		"desc": typed("boolean", "Newest first.")}
	join := func(all ...object) object {
		out := object{}
		for _, o := range all {
			maps.Copy(out, o)
		}
		return out
	}
	list := func(name, title, kind string) apiTool {
		return apiTool{name: name, title: title, description: "Lists those that this token's account made. Without unnamed, only the ones with a name.",
			properties: join(page, object{"unnamed": typed("boolean", "Also list those without a name, such as the results of runs.")}),
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", "/v2/" + kind, query("offset", a.Offset.String(), "limit", or(a.Limit, "10"), "desc", flag(a.Desc), "unnamed", flag(a.Unnamed))
			}}
	}
	all := []apiTool{
		{name: "call-actor", title: "Run an Actor", writes: true,
			description: "Runs an Apify Actor and pays for it with the token. Look up the Actor's input with fetch-actor-details first. Returns the run and, once it has ended, where its results are. Read them with get-dataset-items. Equal calls may share one result, and then the later ones are free.",
			required:    []string{"actor", "input"},
			properties: object{"actor": text(`The Actor's ID or its name, such as "apify/rag-web-browser".`), "input": typed("object", "The input of the Actor."), "waitSecs": wait,
				"noCache": typed("boolean", "Run it even if a recent result of an equal call exists."),
				"callOptions": typed("object", "Options of the run.", object{"additionalProperties": false, "properties": object{
					"memory": typed("integer", "Memory in MB, a power of 2 from 128 to 32768."), "timeout": typed("integer", "Seconds after which the run is stopped."),
					"build": text("Tag or number of the build."), "maxItems": typed("integer", "The most results to pay for."),
					"maxTotalChargeUsd": typed("number", "The most that this run may cost. The limits of the token still hold."),
				}})},
			request: func(a *arguments) (string, string, url.Values) {
				o := a.Options
				return "POST", "/v2/actors/" + actorPath(a.Actor) + "/runs", query("waitForFinish", a.wait(), "memory", o.Memory.String(), "timeout", o.Timeout.String(),
					"build", o.Build, "maxItems", o.MaxItems.String(), "maxTotalChargeUsd", o.MaxCharge.String())
			}, shape: describeRun},
		{name: "get-actor-run", title: "Get a run", description: "Shows the state of a run and where its results are.", required: []string{"runId"},
			properties: join(runID, object{"waitSecs": wait}),
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", "/v2/actor-runs/" + url.PathEscape(a.RunID), query("waitForFinish", a.wait())
			}, shape: describeRun},
		{name: "get-actor-run-list", title: "List runs", description: "Lists the runs of this token's account.",
			properties: join(page, object{"actorId": text("Only runs of this Actor."), "status": text("Only runs with this status, such as SUCCEEDED.")}),
			request: func(a *arguments) (string, string, url.Values) {
				path := "/v2/actor-runs"
				if a.ActorID != "" {
					path = "/v2/actors/" + actorPath(a.ActorID) + "/runs"
				}
				return "GET", path, query("offset", a.Offset.String(), "limit", or(a.Limit, "10"), "desc", flag(a.Desc), "status", a.Status)
			}},
		{name: "get-actor-run-log", title: "Get the log of a run", description: "Returns the last lines of a run's log.", required: []string{"runId"},
			properties: join(runID, object{"lines": typed("integer", "How many lines.", object{"minimum": 1, "maximum": 1000, "default": 10})}),
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", "/v2/actor-runs/" + url.PathEscape(a.RunID) + "/log", nil
			},
			shape: func(a *arguments, r *response) (object, error) {
				n := 10
				if a.Lines != nil {
					n = min(max(*a.Lines, 1), 1000)
				}
				lines := strings.Split(strings.TrimRight(strings.ToValidUTF8(r.body.String(), ""), "\n"), "\n")
				log := strings.Join(lines[max(0, len(lines)-n):], "\n")
				return result(object{"log": log}, log), nil
			}},
		{name: "abort-actor-run", title: "Stop a run", description: "Stops a run that this token's account started.", required: []string{"runId"}, writes: true,
			properties: join(runID, object{"gracefully": typed("boolean", "Give the Actor 30 seconds to finish.")}),
			request: func(a *arguments) (string, string, url.Values) {
				return "POST", "/v2/actor-runs/" + url.PathEscape(a.RunID) + "/abort", query("gracefully", flag(a.Gracefully))
			}, shape: describeRun},
		{name: "get-dataset", title: "Get a dataset", description: "Shows the size and dates of a dataset.", required: []string{"datasetId"},
			properties: object{"datasetId": text("The ID of the dataset.")},
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", a.storage("dataset", a.Dataset), nil
			}},
		{name: "get-dataset-items", title: "Read results", description: "Reads the items of a dataset. Give either datasetId or runId.",
			properties: object{"datasetId": text("The ID of the dataset."), "runId": text("Reads the default dataset of this run."),
				"offset": typed("integer", "How many items to skip.", object{"minimum": 0}), "limit": typed("integer", "How many items to return.", object{"minimum": 1, "default": 20}),
				"fields": text("Only these fields, separated by commas."), "omit": text("Leave out these fields."), "flatten": text(`Turn nested fields into names such as "a.b".`),
				"clean": typed("boolean", "Skip empty items and hidden fields."), "desc": typed("boolean", "Newest first.")},
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", a.storage("dataset", a.Dataset) + "/items", query("format", "json", "offset", a.Offset.String(), "limit", or(a.Limit, "20"), "fields", a.Fields, "omit", a.Omit,
					"flatten", a.Flatten, "clean", flag(a.Clean), "desc", flag(a.Desc))
			},
			shape: func(_ *arguments, r *response) (object, error) {
				var items []json.RawMessage
				if err := json.Unmarshal(r.body.Bytes(), &items); err != nil {
					return nil, errors.New("the items are not a JSON list")
				}
				v := object{"items": items, "count": len(items)}
				if total, err := strconv.Atoi(r.header.Get("X-Apify-Pagination-Total")); err == nil {
					v["total"] = total
				}
				return result(v, r.body.String()), nil
			}},
		list("get-dataset-list", "List datasets", "datasets"),
		{name: "get-key-value-store", title: "Get a key-value store", description: "Shows the size and dates of a key-value store.", required: []string{"keyValueStoreId"},
			properties: object{"keyValueStoreId": text("The ID of the store.")},
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", a.storage("key-value-store", a.Store), nil
			}},
		{name: "get-key-value-store-keys", title: "List the keys of a store", description: "Lists the keys of a key-value store. Give either keyValueStoreId or runId.",
			properties: object{"keyValueStoreId": text("The ID of the store."), "runId": text("Reads the default store of this run."),
				"exclusiveStartKey": text("Continue after this key."), "limit": typed("integer", "How many keys to return.", object{"minimum": 1, "maximum": 100, "default": 10})},
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", a.storage("key-value-store", a.Store) + "/keys", query("limit", or(a.Limit, "10"), "exclusiveStartKey", a.StartKey)
			}},
		{name: "get-key-value-store-record", title: "Read a record", description: `Reads one record of a key-value store, such as "OUTPUT". Give either keyValueStoreId or runId.`, required: []string{"recordKey"},
			properties: object{"keyValueStoreId": text("The ID of the store."), "runId": text("Reads the default store of this run."), "recordKey": text("The key of the record.")},
			request: func(a *arguments) (string, string, url.Values) {
				return "GET", a.storage("key-value-store", a.Store) + "/records/" + url.PathEscape(a.Key), nil
			}, shape: describeRecord},
		list("get-key-value-store-list", "List key-value stores", "key-value-stores"),
	}
	out := make([]tool, 0, len(all))
	for _, t := range all {
		p := join(t.properties, object{"token": tokenArgument})
		out = append(out, tool{t.name, object{"name": t.name, "title": t.title, "description": t.description, "inputSchema": props(t.required, p),
			"annotations": object{"readOnlyHint": !t.writes, "destructiveHint": false, "openWorldHint": t.writes}},
			func(c *call, raw json.RawMessage) (object, error) { return s.runTool(c, &t, raw) }})
	}
	return out
}

func (s *Server) runTool(c *call, t *apiTool, raw json.RawMessage) (object, error) {
	var given map[string]json.RawMessage
	var a arguments
	if err := json.Unmarshal(raw, &given); err != nil {
		return nil, toolError("the arguments must be an object")
	}
	// A misspelled limit or ID must not vanish.
	for k := range given {
		if t.properties[k] == nil && k != "token" {
			return nil, toolError("there is no argument named " + strconv.Quote(clip(k)))
		}
	}
	if err := decode(raw, &a); err != nil {
		return nil, err
	}
	key, err := s.authenticate(c, a.Token)
	if err != nil {
		return nil, err
	}
	for _, k := range t.required {
		if v := string(given[k]); v == "" || v == "null" || v == `""` {
			return nil, toolError(k + " is required")
		}
	}
	either := t.properties["runId"] != nil && (t.properties["datasetId"] != nil || t.properties["keyValueStoreId"] != nil)
	if either && (a.RunID == "") == (a.Dataset+a.Store == "") {
		return nil, toolError("give either the ID of a run or the ID of a storage")
	}
	header := http.Header{}
	if t.writes && a.Input != nil {
		if b := bytes.TrimSpace(a.Input); len(b) == 0 || b[0] != '{' {
			return nil, toolError("input must be an object")
		}
		header.Set("Content-Type", "application/json")
		if a.NoCache {
			header.Set("Cache-Control", "no-cache")
		}
	}
	method, path, q := t.request(&a)
	r, err := s.api(c, key, method, path, q, header, a.Input, t.name == "get-actor-run-log")
	if err != nil {
		return nil, err
	}
	if t.shape != nil {
		return t.shape(&a, r)
	}
	v, err := data(r)
	if err != nil {
		return nil, err
	}
	return result(v, compact(v)), nil
}

// data returns the data object of an answer.
func data(r *response) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(r.body.Bytes()))
	dec.UseNumber()
	var v struct {
		Data object `json:"data"`
	}
	if err := dec.Decode(&v); err != nil || v.Data == nil {
		return nil, errors.New("the API returned no data object")
	}
	return v.Data, nil
}

func compact(v any) string {
	b, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(b)
}

// describeRun keeps what helps an agent to go on.
func describeRun(_ *arguments, r *response) (object, error) {
	all, err := data(r)
	if err != nil {
		return nil, err
	}
	v := object{"runId": all["id"]}
	for _, k := range []string{"actId", "status", "statusMessage", "startedAt", "finishedAt", "exitCode", "usageTotalUsd", "defaultDatasetId", "defaultKeyValueStoreId"} {
		if all[k] != nil {
			v[k] = all[k]
		}
	}
	words := "Read the results with get-dataset-items and this runId."
	switch all["status"] {
	case "READY", "RUNNING":
		words = "The run goes on. Call get-actor-run with this runId to wait for it."
	case "SUCCEEDED":
	default:
		words = "The run did not succeed. get-actor-run-log may show why."
	}
	if r.header.Get("X-Apify-Proxy-Cache") == "HIT" {
		v["fromCache"] = true
		words += " This is the shared result of an equal call and costs nothing."
	}
	return result(v, compact(v)+"\n\n"+words), nil
}

func describeRecord(a *arguments, r *response) (object, error) {
	kind, _, _ := strings.Cut(r.header.Get("Content-Type"), ";")
	b := r.body.Bytes()
	switch {
	case strings.HasPrefix(kind, "image/"):
		return object{"content": []object{{"type": "image", "mimeType": kind, "data": base64.StdEncoding.EncodeToString(b)}}}, nil
	case kind == "application/json" && json.Valid(b):
		return result(object{"key": a.Key, "contentType": kind, "value": json.RawMessage(b)}, string(b)), nil
	case utf8.Valid(b):
		return result(object{"key": a.Key, "contentType": kind, "value": string(b)}, string(b)), nil
	}
	return nil, toolError(fmt.Sprintf("the record holds %d bytes of %s, which a tool cannot show; read it over HTTP with the token", len(b), clip(kind)))
}
