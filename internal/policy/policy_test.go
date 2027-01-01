package policy

import (
	"bufio"
	"os"
	"regexp"
	"strings"
	"testing"
)

var param = regexp.MustCompile(`\{[^}]+\}`)

// TestEveryUpstreamOperation checks the policy against the full list of
// upstream operations, so a new upstream route cannot be allowed by accident.
func TestEveryUpstreamOperation(t *testing.T) {
	f, err := os.Open("testdata/routes.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	allowed := map[string]bool{}
	n := 0
	for sc := bufio.NewScanner(f); sc.Scan(); {
		if strings.HasPrefix(sc.Text(), "#") {
			continue
		}
		fields := strings.Fields(sc.Text())
		verdict, method, path := fields[0], fields[1], fields[2]
		n++
		concrete := param.ReplaceAllString(path, "ex4mple")
		_, ok := Classify(method, concrete)
		if ok != (verdict == "allow") {
			t.Errorf("%s %s: allowed=%v, want %s", method, path, ok, verdict)
		}
		if legacy := strings.Replace(concrete, "/v2/actors", "/v2/acts", 1); legacy != concrete {
			if _, legacyOK := Classify(method, legacy); legacyOK != ok {
				t.Errorf("%s %s differs from its /v2/actors form", method, legacy)
			}
		}
		if verdict == "allow" {
			allowed[method+" "+param.ReplaceAllString(path, "{}")] = true
		}
	}
	if n < 200 {
		t.Fatalf("only %d operations read", n)
	}
	// The other direction: the proxy must not allow anything upstream lacks.
	for _, r := range Routes() {
		if !allowed[param.ReplaceAllString(r, "{}")] {
			t.Errorf("the policy allows %s, which is not an upstream operation", r)
		}
	}
}

// The route is for the logs, so it names no parameter's value.
func TestRouteOfAMatch(t *testing.T) {
	for _, r := range Routes() {
		method, pattern, _ := strings.Cut(r, " ")
		m, ok := Classify(method, param.ReplaceAllString(pattern, "ex4mple"))
		if !ok || m.Route != pattern {
			t.Errorf("%s: %q %v", r, m.Route, ok)
		}
	}
	if m, _ := Classify("GET", "/v2/acts/ex4mple"); m.Route != "/v2/actors/{actor}" {
		t.Errorf("%q", m.Route)
	}
	if m, ok := Classify("GET", "/v2/datasets/ex4mple/ex4mple"); ok || m.Route != "" {
		t.Errorf("%q", m.Route)
	}
}

func TestDeniesOddPaths(t *testing.T) {
	for _, path := range []string{
		"/", "/v2", "/v2/", "/v1/actor-runs", "/v2/unknown", "/v2//actor-runs", "/v2/actor-runs/", "/v2/datasets/../users/me",
		"/v2/datasets/%2e%2e/users", "/v2/datasets/a%2Fb/items", "/v2/datasets/a%5Cb/items", "/v2/datasets/./items",
		"/v2/actors/x/runs/last/dataset/items/extra", "/v2/datasets/a%00b", "/v2/key-value-stores/s/records/a%2F..%2Fb",
		"/v2/users/me/limits", "/v2/USERS/me", "/v2/datasets/%zz",
	} {
		if m, ok := Classify("GET", path); ok {
			t.Errorf("GET %s allowed as %+v", path, m)
		}
	}
	for _, method := range []string{"PATCH", "TRACE", "CONNECT", "OPTIONS", "get", ""} {
		if _, ok := Classify(method, "/v2/actor-runs"); ok {
			t.Errorf("method %q allowed", method)
		}
	}
}

func TestClassifyFields(t *testing.T) {
	cases := []struct {
		method, path string
		want         Match
	}{
		{"POST", "/v2/acts/example~scraper/runs", Match{Kind: StartRun, Actor: "example~scraper"}},
		{"GET", "/v2/acts/a1", Match{Kind: ActorRead, Actor: "a1"}},
		{"GET", "/v2/acts/a1/builds/default", Match{Kind: ActorBuild, Actor: "a1"}},
		{"GET", "/v2/acts/a1/builds/default/openapi.json", Match{Kind: ActorInput, Actor: "a1"}},
		{"POST", "/v2/acts/a1/validate-input", Match{Kind: ActorInput, Actor: "a1"}},
		{"GET", "/v2/actors/a1/run-sync", Match{Kind: RunSync, Actor: "a1"}},
		{"POST", "/v2/actor-tasks/t1/run-sync-get-dataset-items", Match{Kind: RunSyncItems, Task: "t1"}},
		{"GET", "/v2/actors/a1/runs/last/dataset/items", Match{Kind: Storage, Actor: "a1", Run: "last", Storage: Dataset, Rest: "/items"}},
		{"GET", "/v2/actor-tasks/t1/runs/last/log", Match{Kind: RunLog, Task: "t1", Run: "last"}},
		{"DELETE", "/v2/actor-runs/r1/key-value-store/records/my%20key", Match{Kind: Storage, Run: "r1", Storage: KeyValueStore, Rest: "/records/my%20key", Write: true}},
		{"POST", "/v2/request-queues/q1/head/lock", Match{Kind: Storage, Storage: RequestQueue, StorageID: "q1", Rest: "/head/lock", Write: true}},
		{"HEAD", "/v2/datasets/d1/items", Match{Kind: Storage, Storage: Dataset, StorageID: "d1", Rest: "/items"}},
		{"PUT", "/v2/datasets/d1", Match{Kind: Storage, Storage: Dataset, StorageID: "d1", Write: true}},
		{"POST", "/v2/actor-runs/r1/metamorph", Match{Kind: RunMetamorph, Run: "r1", Write: true}},
		{"GET", "/v2/logs/r1", Match{Kind: RunLog, Run: "r1"}},
		{"POST", "/v2/key-value-stores", Match{Kind: StorageCreate, Storage: KeyValueStore, Write: true}},
		{"GET", "/v2/users/me", Match{Kind: UserMe}},
	}
	for _, c := range cases {
		got, ok := Classify(c.method, c.path)
		got.Route = "" // see TestRouteOfAMatch
		if !ok || got != c.want {
			t.Errorf("%s %s = %+v %v, want %+v", c.method, c.path, got, ok, c.want)
		}
	}
}
