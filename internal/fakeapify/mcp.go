package fakeapify

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// MCPRequest is one message that the fake MCP server received.
type MCPRequest struct {
	Method, Tool, Query string
	Header              http.Header
	Body                string
}

// MCP imitates Apify's own MCP server in its stateless form. Like the real
// one, it offers a few tools to everybody and answers as an event stream.
type MCP struct {
	*httptest.Server
	mu       sync.Mutex
	requests []MCPRequest

	// Intercept runs first. Returning true means it answered.
	Intercept func(w http.ResponseWriter, method string) bool
}

// NewMCP starts a fake that stops with the test.
func NewMCP(t testing.TB) *MCP {
	s := &MCP{}
	s.Server = httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(s.Close)
	return s
}

// Requests returns what was received so far.
func (s *MCP) Requests() []MCPRequest {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]MCPRequest(nil), s.requests...)
}

// Change sets hooks while the fake is in use.
func (s *MCP) Change(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f()
}

func (s *MCP) serve(w http.ResponseWriter, r *http.Request) {
	body, _ := io.ReadAll(r.Body)
	var m struct {
		ID     json.RawMessage `json:"id"`
		Method string          `json:"method"`
		Params struct {
			Name string                     `json:"name"`
			Args map[string]any             `json:"arguments"`
			Meta map[string]json.RawMessage `json:"_meta"`
		} `json:"params"`
	}
	_ = json.Unmarshal(body, &m)
	s.mu.Lock()
	s.requests = append(s.requests, MCPRequest{m.Method, m.Params.Name, r.URL.RawQuery, r.Header.Clone(), string(body)})
	intercept := s.Intercept
	s.mu.Unlock()
	if intercept != nil && intercept(w, m.Method) {
		return
	}
	version := `"` + r.Header.Get("Mcp-Protocol-Version") + `"`
	if version != `"2026-07-28"` || string(m.Params.Meta["io.modelcontextprotocol/protocolVersion"]) != version || r.Header.Get("Mcp-Method") != m.Method || r.Header.Get("Mcp-Name") != m.Params.Name {
		http.Error(w, `{"jsonrpc":"2.0","id":null,"error":{"code":-32020,"message":"headers do not match"}}`, http.StatusBadRequest)
		return
	}
	var result any
	switch m.Method {
	case "tools/list":
		tool := func(name, arg string) map[string]any {
			return map[string]any{"name": name, "title": "Example " + name, "description": "Imitates " + name, "annotations": map[string]any{"readOnlyHint": true},
				"inputSchema": map[string]any{"type": "object", "properties": map[string]any{arg: map[string]any{"type": "string"}}, "required": []string{arg}},
				"_meta":       map[string]any{"ui": map[string]any{"resourceUri": "ui://widget/example.html"}}}
		}
		// The last two must never be passed on.
		result = map[string]any{"resultType": "complete", "tools": []any{tool("search-actors", "keywords"), tool("fetch-actor-details", "actor"), tool("search-apify-docs", "query"),
			tool("fetch-apify-docs", "url"), tool("call-actor", "actor"), tool("apify-api-write", "path")}}
	case "tools/call":
		result = map[string]any{"resultType": "complete", "content": []any{map[string]any{"type": "text", "text": fmt.Sprintf("result of %s %v", m.Params.Name, m.Params.Args)}},
			"structuredContent": map[string]any{"tool": m.Params.Name}}
	}
	out, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": m.ID, "result": result})
	w.Header().Set("Content-Type", "text/event-stream")
	_, _ = fmt.Fprintf(w, "event: message\ndata: {\"jsonrpc\":\"2.0\",\"method\":\"notifications/message\",\"params\":{}}\n\nevent: message\ndata: %s\n\n", out)
}
