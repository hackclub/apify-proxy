package mcp_test

import (
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"

	"github.com/hackclub/apify-proxy/internal/fakeapify"
	"github.com/hackclub/apify-proxy/internal/mcp"
)

type meta struct {
	UI map[string]any `json:"ui"`
}

type resource struct {
	URI  string `json:"uri"`
	MIME string `json:"mimeType"`
	Text string `json:"text"`
	Meta meta   `json:"_meta"`
}

// Hosts may take the policy and the permissions of an app from the list or from
// the document. Both must say the same, wherever this service runs.
func TestAppIsListedAsItIsRead(t *testing.T) {
	const want = `{"csp":{"connectDomains":[],"resourceDomains":[]},"permissions":{"clipboardWrite":{}},"prefersBorder":true}`
	apify := fakeapify.NewMCP(t)
	for _, public := range []string{"https://proxy.example.com", "https://proxy.example.com:8443", "https://example.com/proxy", "http://localhost:8080", "", "not a URL"} {
		for _, version := range []string{"2025-11-25", "2026-07-28"} {
			t.Run(public+" "+version, func(t *testing.T) {
				server := mcp.New(mcp.Options{PublicURL: public, Apify: &mcp.Upstream{Base: apify.URL, HTTP: apify.Client()}, Log: slog.New(slog.DiscardHandler)})
				ask := func(method, uri string, out any) {
					t.Helper()
					params := fmt.Sprintf(`{"uri":%q,"_meta":{"io.modelcontextprotocol/protocolVersion":%q,"io.modelcontextprotocol/clientCapabilities":{}}}`, uri, version)
					r := httptest.NewRequest(http.MethodPost, "/mcp", strings.NewReader(fmt.Sprintf(`{"jsonrpc":"2.0","id":1,"method":%q,"params":%s}`, method, params)))
					r.Header.Set("Content-Type", "application/json")
					r.Header.Set("Mcp-Protocol-Version", version)
					r.Header.Set("Mcp-Method", method)
					r.Header.Set("Mcp-Name", uri)
					w := httptest.NewRecorder()
					server.ServeHTTP(w, r)
					v := struct {
						Result any `json:"result"`
					}{out}
					if err := json.Unmarshal(w.Body.Bytes(), &v); err != nil || w.Code != http.StatusOK {
						t.Fatalf("%s: %d %s %v", method, w.Code, w.Body, err)
					}
				}
				var tools struct {
					Tools []struct {
						Name string `json:"name"`
						Meta meta   `json:"_meta"`
					} `json:"tools"`
				}
				ask("tools/list", "", &tools)
				opens := map[string]any{}
				for _, d := range tools.Tools {
					if uri := d.Meta.UI["resourceUri"]; uri != nil {
						opens[d.Name] = uri
					}
				}
				// Reading the document must not change what the next list says.
				for range 2 {
					var list struct {
						Resources []resource `json:"resources"`
					}
					ask("resources/list", "", &list)
					if len(list.Resources) != 1 {
						t.Fatalf("%v", list)
					}
					listed := list.Resources[0]
					if got, _ := json.Marshal(listed.Meta.UI); string(got) != want {
						t.Errorf("listed with %s, want %s", got, want)
					}
					if listed.Text != "" || listed.MIME != "text/html;profile=mcp-app" {
						t.Errorf("listed as %v", listed)
					}
					if !reflect.DeepEqual(opens, map[string]any{"request_token": listed.URI, "open_token_request_form": listed.URI}) {
						t.Errorf("tools open %v, listed is %s", opens, listed.URI)
					}
					var read struct {
						Contents []resource `json:"contents"`
					}
					ask("resources/read", listed.URI, &read)
					if len(read.Contents) != 1 {
						t.Fatalf("%v", read)
					}
					document := read.Contents[0]
					if got, _ := json.Marshal(document.Meta.UI); string(got) != want {
						t.Errorf("read with %s, want %s", got, want)
					}
					if document.Text == "" || document.URI != listed.URI || document.MIME != listed.MIME {
						t.Errorf("read %s as %s", document.URI, document.MIME)
					}
				}
			})
		}
	}
}
