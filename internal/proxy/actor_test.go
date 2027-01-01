package proxy

import (
	"encoding/json"
	"io"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tenant"
)

// readers are the Actors whose details anybody may get, and who asks.
var readers = map[string]struct{ id, name string }{
	"public Actor":          {"actPublic1", "example~scraper"},
	"granted private Actor": {"actPrivate1", "shared~private"},
}

// actorReader returns a caller who may read both Actors.
func actorReader(e *env, tweak ...func(*store.NewAccount)) *caller {
	e.t.Helper()
	c := e.caller("Example Robotics", tweak...)
	if err := tenant.Grant(e.ctx, e.store.Pool, c.account, tenant.GrantActor, "actPrivate1"); err != nil {
		e.t.Fatal(err)
	}
	return c
}

// wantKeys fails unless m has exactly these keys.
func wantKeys(t *testing.T, what string, v any, keys ...string) {
	t.Helper()
	m, _ := v.(map[string]any)
	want := map[string]bool{}
	for _, k := range keys {
		want[k] = true
		if _, ok := m[k]; !ok {
			t.Errorf("%s lost %s", what, k)
		}
	}
	for k := range m {
		if !want[k] {
			t.Errorf("%s has %s", what, k)
		}
	}
}

func TestActorDetailsLeaveOutVersionSettings(t *testing.T) {
	for name, a := range readers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := actorReader(e)
			for _, path := range []string{"/v2/actors/" + a.id, "/v2/acts/" + a.name, "/v2/actors/" + strings.Replace(a.name, "~", "%7E", 1) + "?x=1"} {
				r := c.want(200, "GET", path, "")
				if strings.Contains(r.body, "version-secret") {
					t.Errorf("%s reveals version settings: %s", path, r.body)
				}
				m := r.data(t)
				// What Apify's clients, CLI and MCP server read.
				wantKeys(t, "the Actor", m, "id", "name", "username", "isPublic", "actorPermissionLevel", "userId", "title", "description", "createdAt", "modifiedAt",
					"stats", "versions", "defaultRunOptions", "exampleRunInput", "taggedBuilds", "pricingInfos", "actorStandby", "readmeSummary", "isDeprecated", "categories")
				want := []any{
					map[string]any{"versionNumber": "1.0", "sourceType": "SOURCE_FILES", "buildTag": "latest"},
					map[string]any{"versionNumber": "0.1", "sourceType": nil, "buildTag": nil},
				}
				if !reflect.DeepEqual(m["versions"], want) {
					t.Errorf("versions = %v", m["versions"])
				}
				if m["id"] != a.id || m["title"] != "Example <Actor>" || !strings.Contains(r.body, `"totalRuns":9007199254740993`) {
					t.Errorf("the Actor changed: %s", r.body)
				}
			}
		})
	}
}

func TestDefaultBuildLeavesOutVersionSettings(t *testing.T) {
	for name, a := range readers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := actorReader(e)
			for _, path := range []string{"/v2/actors/" + a.id + "/builds/default?waitForFinish=5", "/v2/acts/" + a.name + "/builds/default?waitForFinish=5"} {
				r := c.want(200, "GET", path, "")
				if strings.Contains(r.body, "version-secret") {
					t.Errorf("%s reveals version settings: %s", path, r.body)
				}
				m := r.data(t)
				wantKeys(t, "the build", m, "id", "actId", "userId", "status", "buildNumber", "startedAt", "finishedAt", "meta", "inputSchema", "readme", "actVersion", "actorDefinition")
				wantKeys(t, "actVersion", m["actVersion"], "versionNumber", "sourceType", "buildTag")
				wantKeys(t, "actorDefinition", m["actorDefinition"], "actorSpecification", "name", "version", "buildTag", "dockerfile", "readme", "input", "storages",
					"minMemoryMbytes", "webServerSchema", "webServerMcpPath")
				// An input field may have the name of a setting.
				if !strings.Contains(r.body, `"properties":{"envVars":{"type":"array"}}`) {
					t.Errorf("the input schema changed: %s", r.body)
				}
				all := e.fake.Requests()
				if q := all[len(all)-1]; q.Query != "waitForFinish=5" {
					t.Errorf("upstream got %+v", q)
				}
			}
		})
	}
}

// The OpenAPI definition describes the input and has no version settings, so
// it stays as it is, also where an input field has the name of one.
func TestOpenAPIDefinitionIsUnchanged(t *testing.T) {
	for name, a := range readers {
		t.Run(name, func(t *testing.T) {
			c := actorReader(newEnv(t))
			for _, prefix := range []string{"/v2/actors/" + a.id, "/v2/acts/" + a.name} {
				if r := c.want(200, "GET", prefix+"/builds/default/openapi.json", ""); r.body != fakeapify.OpenAPI {
					t.Errorf("%s", r.body)
				}
			}
		})
	}
}

// answerWith makes upstream answer every request with this.
func answerWith(e *env, status int, body string, header ...string) {
	e.fake.Change(func() {
		e.fake.Intercept = func(w http.ResponseWriter, _ *http.Request) bool {
			w.Header().Set("Content-Type", "application/json")
			for i := 0; i+1 < len(header); i += 2 {
				w.Header().Set(header[i], header[i+1])
			}
			w.WriteHeader(status)
			_, _ = io.WriteString(w, body)
			return true
		}
	})
}

func TestUnreadableActorsAndBuildsAreNotSent(t *testing.T) {
	for name, a := range readers {
		t.Run(name, func(t *testing.T) {
			e := newEnv(t)
			c := actorReader(e)
			c.want(200, "GET", "/v2/actors/"+a.id, "") // the access decision is remembered
			for _, body := range []string{
				``, `null`, `[]`, `"version-secret"`, `version-secret`, `{"versions":[{"envVars":"version-secret"}]}`, `{"data":null,"x":"version-secret"}`,
				`{"data":["version-secret"]}`, `{"data":"version-secret"}`, `{"data":{"versions":[{"envVars":["version-secret"]}]`, "\x1f\x8b\x08version-secret",
			} {
				answerWith(e, 200, body)
				for _, path := range []string{"/v2/actors/" + a.id, "/v2/actors/" + a.id + "/builds/default"} {
					if r := c.want(503, "GET", path, ""); strings.Contains(r.body, "version-secret") || !strings.Contains(r.body, "proxy-unavailable") {
						t.Errorf("%s for %q = %s", path, body, r.body)
					}
				}
			}
			// A failure has no such object and passes on.
			for _, status := range []int{401, 404, 429, 500} {
				answerWith(e, status, `{"error":{"type":"example"}}`)
				for _, path := range []string{"/v2/actors/" + a.id, "/v2/actors/" + a.id + "/builds/default"} {
					if r := c.want(status, "GET", path, ""); r.body != `{"error":{"type":"example"}}` {
						t.Errorf("%s = %s", path, r.body)
					}
				}
			}
		})
	}
}

func TestUnexpectedVersionsRevealNothing(t *testing.T) {
	e := newEnv(t)
	c := actorReader(e)
	c.want(200, "GET", "/v2/actors/actPublic1", "")
	const actor, build = "/v2/actors/actPublic1", "/v2/actors/actPublic1/builds/default"
	for _, v := range []struct{ path, data, want string }{
		{actor, `{"id":"x"}`, `{"id":"x"}`},
		{actor, `{"versions":null}`, `{"versions":null}`},
		{actor, `{"versions":[]}`, `{"versions":[]}`},
		{actor, `{"versions":{"envVars":"version-secret"}}`, `{}`},
		{actor, `{"versions":"version-secret"}`, `{}`},
		{actor, `{"versions":[null,"version-secret",["version-secret"],{"versionNumber":"1.0","EnvVars":"version-secret","new":"version-secret"}]}`, `{"versions":[{"versionNumber":"1.0"}]}`},
		{actor, `{"versions":[{"envVars":"version-secret"}],"versions":[{"envVars":"version-secret"}]}`, `{"versions":[{}]}`},
		{build, `{"id":"x"}`, `{"id":"x"}`},
		{build, `{"actVersion":null,"actorDefinition":null}`, `{"actVersion":null,"actorDefinition":null}`},
		{build, `{"actVersion":["version-secret"],"actorDefinition":"version-secret"}`, `{}`},
		{build, `{"actVersion":{},"actorDefinition":{}}`, `{"actVersion":{},"actorDefinition":{}}`},
	} {
		answerWith(e, 200, `{"data":`+v.data+`}`, "Etag", `"example"`, "X-RateLimit-Limit", "60")
		r := c.want(200, "GET", v.path, "", "If-None-Match", `"example"`)
		var got, want any
		if json.Unmarshal([]byte(r.body), &got) != nil || json.Unmarshal([]byte(`{"data":`+v.want+`}`), &want) != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("%s with %s = %s", v.path, v.data, r.body)
		}
		if r.header.Get("Etag") != "" || r.header.Get("X-RateLimit-Limit") != "60" || r.header.Get("Content-Type") != "application/json" {
			t.Errorf("headers = %v", r.header)
		}
	}
}

// A suspended account can still read, and sees no more than others. Without a
// grant a private Actor stays hidden.
func TestVersionSettingsAreHiddenFromEveryCaller(t *testing.T) {
	e := newEnv(t)
	suspended := actorReader(e)
	if err := e.store.SuspendAccount(e.ctx, suspended.account, "manual"); err != nil {
		t.Fatal(err)
	}
	stranger := e.caller("Beta")
	for _, rest := range []string{"", "/builds/default"} {
		for _, a := range readers {
			if r := suspended.want(200, "GET", "/v2/actors/"+a.id+rest, ""); strings.Contains(r.body, "version-secret") {
				t.Errorf("%s%s reveals version settings", a.id, rest)
			}
		}
		if r := stranger.want(200, "GET", "/v2/actors/actPublic1"+rest, ""); strings.Contains(r.body, "version-secret") {
			t.Errorf("%s reveals version settings", rest)
		}
		stranger.want(404, "GET", "/v2/actors/actPrivate1"+rest, "")
		stranger.want(403, "HEAD", "/v2/actors/actPublic1"+rest, "")
		stranger.want(403, "GET", "/v2/actors/actPublic1"+rest+"/", "")
	}
}
