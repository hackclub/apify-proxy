package hcb

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func memberships(t *testing.T, status int, body string) (map[string]string, error) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v4/user/organizations" || r.Header.Get("Authorization") != "Bearer token-example" {
			t.Errorf("%s %s", r.Method, r.URL)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	defer srv.Close()
	c := &Client{Base: srv.URL, HTTP: &http.Client{Timeout: time.Second}}
	all, err := c.Memberships(t.Context(), "token-example")
	out := map[string]string{}
	for _, m := range all {
		out[m.ID] = m.Problem
	}
	return out, err
}

func TestMemberships(t *testing.T) {
	const other = `{"id":"usr_2","role":"manager","admin":true}`
	org := func(id, more, users string) string {
		return `{"id":"` + id + `","name":"Example ` + id + `","slug":"` + id + `"` + more + `,"users":[` + users + `]}`
	}
	for name, c := range map[string]struct {
		body string
		want map[string]string
	}{
		"none":                 {`[]`, map[string]string{}},
		"manager":              {"[" + org("a", "", other+`,{"role":"manager","birthday":null}`) + "]", map[string]string{"a": ""}},
		"member":               {"[" + org("a", "", other+`,{"role":"member","birthday":"2000-01-01"}`) + "]", map[string]string{"a": NotManager}},
		"reader":               {"[" + org("a", "", `{"role":"reader","birthday":null}`) + "]", map[string]string{"a": NotManager}},
		"admin":                {"[" + org("a", "", `{"role":"reader","admin":true,"birthday":null}`) + "]", map[string]string{"a": NotManager}},
		"admin without a role": {"[" + org("a", "", `{"admin":true,"birthday":null}`) + "]", map[string]string{"a": NoRole}},
		"admin and manager":    {"[" + org("a", "", `{"role":"manager","admin":true,"birthday":null}`) + "]", map[string]string{"a": ""}},
		"admin below a manager": {"[" + org("child", `,"parent_id":"top"`, `{"role":"reader","admin":true,"birthday":null}`) + "," + org("top", "", `{"role":"reader","admin":true,"birthday":null}`) + "]",
			map[string]string{"child": NotManager, "top": NotManager}},
		// Someone else being a manager proves nothing.
		"no marker":   {"[" + org("a", "", other) + "]", map[string]string{"a": NoRole}},
		"two markers": {"[" + org("a", "", `{"role":"manager","birthday":null},{"role":"manager","birthday":null}`) + "]", map[string]string{"a": NoRole}},
		"no users":    {`[{"id":"a","name":"Example"}]`, map[string]string{"a": NoRole}},
		"frozen":      {"[" + org("a", `,"financially_frozen":true`, `{"role":"manager","birthday":null}`) + "]", map[string]string{"a": Frozen}},
		"playground":  {"[" + org("a", `,"playground_mode":true`, `{"role":"manager","birthday":null}`) + "]", map[string]string{"a": Playground}},
		"manager above": {"[" + org("child", `,"parent_id":"top"`, `{"role":"member","birthday":null}`) + "," + org("top", "", `{"role":"manager","birthday":null}`) + "]",
			map[string]string{"child": "", "top": ""}},
		"parents in a circle": {"[" + org("a", `,"parent_id":"b"`, `{"role":"member","birthday":null}`) + "," + org("b", `,"parent_id":"a"`, `{"role":"member","birthday":null}`) + "]",
			map[string]string{"a": NotManager, "b": NotManager}},
	} {
		t.Run(name, func(t *testing.T) {
			got, err := memberships(t, 200, c.body)
			if err != nil || len(got) != len(c.want) {
				t.Fatalf("%v %v", got, err)
			}
			for id, problem := range c.want {
				if got[id] != problem {
					t.Errorf("%s: %q, want %q", id, got[id], problem)
				}
			}
		})
	}
}

func TestMembershipsErrors(t *testing.T) {
	for name, c := range map[string]struct {
		status int
		body   string
	}{
		"revoked": {401, `{"error":"invalid_auth"}`}, "down": {503, "down"}, "not json": {200, "<html>"}, "an object": {200, `{"data":[]}`},
		"no ID": {200, `[{"name":"Example"}]`}, "no name": {200, `[{"id":"a"}]`}, "cut off": {200, `[{"id":"a","name":"Ex`},
	} {
		if got, err := memberships(t, c.status, c.body); err == nil || len(got) != 0 {
			t.Errorf("%s: %v %v", name, got, err)
		}
	}
}
