// Package policy decides which upstream operations a caller may use. It is an
// allowlist: an operation without an entry is denied.
package policy

import (
	"net/url"
	"strings"
)

// Kind tells the proxy how to handle an allowed operation.
type Kind int

// Kinds of allowed operation.
const (
	Public Kind = iota + 1 // the same for every caller
	ActorList
	ActorRead  // details of one Actor
	ActorBuild // the default build of one Actor
	ActorInput // what one Actor takes as input
	TaskList
	TaskRead
	RunList
	StartRun
	RunSync      // start, wait, return the output record
	RunSyncItems // start, wait, return the dataset items
	RunRead
	RunUpdate
	RunDelete
	RunAbort
	RunMetamorph
	RunReboot
	RunResurrect
	RunLog
	StorageList
	StorageCreate
	Storage
	UserMe
)

// Storage kinds. They are also stored in the database.
const (
	Dataset       = "dataset"
	KeyValueStore = "key-value-store"
	RequestQueue  = "request-queue"
)

// Match is an allowed operation with its path parameters.
type Match struct {
	Kind Kind
	// Route is the pattern that the path matched. Unlike the path it can be
	// logged.
	Route   string
	Actor   string
	Task    string
	Run     string // a run ID, or "last"
	Storage string // a storage kind
	// StorageID is empty when the storage is the default one of a run.
	StorageID string
	// Rest is the escaped path below the storage, such as "/items".
	Rest string
	// Write is true when the operation changes a run or a storage.
	Write bool
}

type route struct {
	method   string
	segments []string
	match    Match
}

func (r route) String() string { return r.method + " /" + strings.Join(r.segments, "/") }

var routes = build()

// storageRoutes lists the operations below one storage.
var storageRoutes = map[string][]string{
	Dataset: {
		"GET ", "PUT ", "DELETE ",
		"GET /items", "POST /items", "GET /statistics",
	},
	KeyValueStore: {
		"GET ", "PUT ", "DELETE ",
		"GET /keys", "GET /records",
		"GET /records/{key}", "PUT /records/{key}", "POST /records/{key}", "DELETE /records/{key}",
	},
	RequestQueue: {
		"GET ", "PUT ", "DELETE ",
		"GET /head", "POST /head/lock",
		"GET /requests", "POST /requests",
		"POST /requests/batch", "DELETE /requests/batch", "POST /requests/unlock",
		"GET /requests/{request}", "PUT /requests/{request}", "DELETE /requests/{request}",
		"PUT /requests/{request}/lock", "DELETE /requests/{request}/lock",
	},
}

func build() []route {
	var out []route
	add := func(spec string, m Match) {
		method, path, _ := strings.Cut(spec, " ")
		out = append(out, route{method, strings.Split(strings.TrimPrefix(path, "/"), "/"), m})
	}
	addStorages := func(prefix string) {
		for _, kind := range []string{Dataset, KeyValueStore, RequestQueue} {
			for _, spec := range storageRoutes[kind] {
				method, rest, _ := strings.Cut(spec, " ")
				add(method+" "+prefix+"/"+kind+rest, Match{Kind: Storage, Storage: kind, Write: method != "GET"})
			}
		}
	}

	add("GET /v2/store", Match{Kind: Public})
	add("GET /v2/users/me", Match{Kind: UserMe})

	add("GET /v2/actors", Match{Kind: ActorList})
	add("GET /v2/actors/{actor}", Match{Kind: ActorRead})
	add("GET /v2/actors/{actor}/builds/default", Match{Kind: ActorBuild})
	add("GET /v2/actors/{actor}/builds/{build}/openapi.json", Match{Kind: ActorInput})
	add("POST /v2/actors/{actor}/validate-input", Match{Kind: ActorInput})
	add("GET /v2/actor-tasks", Match{Kind: TaskList})
	add("GET /v2/actor-tasks/{task}", Match{Kind: TaskRead})

	for _, owner := range []string{"/v2/actors/{actor}", "/v2/actor-tasks/{task}"} {
		add("GET "+owner+"/runs", Match{Kind: RunList})
		add("POST "+owner+"/runs", Match{Kind: StartRun})
		for _, method := range []string{"GET ", "POST "} {
			add(method+owner+"/run-sync", Match{Kind: RunSync})
			add(method+owner+"/run-sync-get-dataset-items", Match{Kind: RunSyncItems})
		}
		last := owner + "/runs/last"
		add("GET "+last, Match{Kind: RunRead})
		add("GET "+last+"/log", Match{Kind: RunLog})
		add("POST "+last+"/abort", Match{Kind: RunAbort, Write: true})
		add("POST "+last+"/metamorph", Match{Kind: RunMetamorph, Write: true})
		add("POST "+last+"/reboot", Match{Kind: RunReboot, Write: true})
		addStorages(last)
	}
	add("GET /v2/actors/{actor}/runs/{run}", Match{Kind: RunRead})
	add("POST /v2/actors/{actor}/runs/{run}/abort", Match{Kind: RunAbort, Write: true})
	add("POST /v2/actors/{actor}/runs/{run}/metamorph", Match{Kind: RunMetamorph, Write: true})
	add("POST /v2/actors/{actor}/runs/{run}/resurrect", Match{Kind: RunResurrect, Write: true})

	add("GET /v2/actor-runs", Match{Kind: RunList})
	add("GET /v2/actor-runs/{run}", Match{Kind: RunRead})
	add("PUT /v2/actor-runs/{run}", Match{Kind: RunUpdate, Write: true})
	add("DELETE /v2/actor-runs/{run}", Match{Kind: RunDelete, Write: true})
	add("POST /v2/actor-runs/{run}/abort", Match{Kind: RunAbort, Write: true})
	add("POST /v2/actor-runs/{run}/metamorph", Match{Kind: RunMetamorph, Write: true})
	add("POST /v2/actor-runs/{run}/reboot", Match{Kind: RunReboot, Write: true})
	add("POST /v2/actor-runs/{run}/resurrect", Match{Kind: RunResurrect, Write: true})
	add("GET /v2/actor-runs/{run}/log", Match{Kind: RunLog})
	add("GET /v2/logs/{run}", Match{Kind: RunLog})
	addStorages("/v2/actor-runs/{run}")

	for _, kind := range []string{Dataset, KeyValueStore, RequestQueue} {
		add("GET /v2/"+kind+"s", Match{Kind: StorageList, Storage: kind})
		add("POST /v2/"+kind+"s", Match{Kind: StorageCreate, Storage: kind, Write: true})
		for _, spec := range storageRoutes[kind] {
			method, rest, _ := strings.Cut(spec, " ")
			add(method+" /v2/"+kind+"s/{storage}"+rest, Match{Kind: Storage, Storage: kind, Write: method != "GET"})
		}
	}
	add("HEAD /v2/datasets/{storage}/items", Match{Kind: Storage, Storage: Dataset})
	add("HEAD /v2/key-value-stores/{storage}/records/{key}", Match{Kind: Storage, Storage: KeyValueStore})
	return out
}

// Routes lists the allowed operations, for documentation and tests.
func Routes() []string {
	out := make([]string, len(routes))
	for i, r := range routes {
		out[i] = r.String()
	}
	return out
}

// Classify finds the allowed operation for a request. The path must be in its
// escaped form, exactly as received.
func Classify(method, escapedPath string) (Match, bool) {
	segments, ok := split(escapedPath)
	if !ok {
		return Match{}, false
	}
	if len(segments) > 1 && segments[0] == "v2" && segments[1] == "acts" {
		segments[1] = "actors"
	}
	// Literal segments win over parameters, because "last" is also a valid
	// value for {run}. The literal routes are listed first.
	for _, r := range routes {
		if r.method == method && len(r.segments) == len(segments) {
			if m, ok := r.bind(segments); ok {
				return m, true
			}
		}
	}
	return Match{}, false
}

func (r route) bind(segments []string) (Match, bool) {
	m := r.match
	m.Route = "/" + strings.Join(r.segments, "/")
	restAt := -1
	for i, want := range r.segments {
		got := segments[i]
		switch want {
		case "{actor}":
			m.Actor = got
		case "{task}":
			m.Task = got
		case "{run}":
			m.Run = got
		case "{storage}":
			m.StorageID = got
			restAt = i + 1
		case "{build}", "{key}", "{request}":
		default:
			if want != got {
				return Match{}, false
			}
			if want == "last" && i > 0 && r.segments[i-1] == "runs" {
				m.Run = "last"
			}
			if m.Kind == Storage && want == m.Storage {
				restAt = i + 1
			}
		}
	}
	if m.Kind == Storage {
		for _, s := range segments[restAt:] {
			m.Rest += "/" + url.PathEscape(s)
		}
	}
	return m, true
}

// split decodes the path segments and rejects anything that upstream or a
// server in between could read as a different path.
func split(escapedPath string) ([]string, bool) {
	rest, ok := strings.CutPrefix(escapedPath, "/")
	if !ok || len(escapedPath) > 4096 {
		return nil, false
	}
	segments := strings.Split(rest, "/")
	for i, s := range segments {
		d, err := url.PathUnescape(s)
		if err != nil || d == "" || d == "." || d == ".." || strings.ContainsAny(d, "/\\") {
			return nil, false
		}
		for _, c := range d {
			if c < 0x20 || c == 0x7f {
				return nil, false
			}
		}
		segments[i] = d
	}
	return segments, true
}
