// Package mcp serves the Model Context Protocol at /mcp over Streamable HTTP.
//
// It does two jobs. It lets agents ask for limited tokens, with an MCP App in
// which a person chooses the HCB organization that pays (see tools.go). And it
// stands in for Apify's own MCP server (see apify.go).
//
// The server is stateless: it has no sessions, sends no notifications, and
// answers each POST with plain JSON. It speaks the revisions that start with
// initialize and the later ones that describe the client in each request.
package mcp

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"

	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

// Options configures the server.
type Options struct {
	Store  *store.Store
	Tokens *tokens.Service
	Runs   *runs.Service
	// API is the proxy's own /v2 handler. Everything that costs money or
	// reads data goes through it.
	API http.Handler
	// Apify is Apify's MCP server.
	Apify *Upstream
	// PublicURL is where people and agents reach this service.
	PublicURL string
	// Origins are the web origins that may call the server.
	Origins []string
	Log     *slog.Logger
}

// Server is the MCP endpoint.
type Server struct {
	Options
	tools []tool
}

// New returns the handler of /mcp.
func New(o Options) *Server {
	s := &Server{Options: o}
	s.tools = append(s.tokenTools(), s.apifyTools()...)
	return s
}

// Protocol revisions.
const (
	stateless = "2026-07-28" // the first one without initialize
	newest    = "2025-11-25" // the last one with it
	assumed   = "2025-03-26" // what a client without a version header speaks
)

var (
	legacy    = []string{newest, "2025-06-18", assumed}
	supported = append([]string{stateless}, legacy...)
)

const (
	// maxAnonymous bounds a message from a client without a token, and
	// maxMessage one that can carry the input of an Actor.
	maxAnonymous = 64 << 10
	maxMessage   = 4 << 20
	// maxBatch bounds the messages in one batch.
	maxBatch = 20
)

// Error codes of JSON-RPC and MCP.
const (
	codeParse          = -32700
	codeInvalid        = -32600
	codeMethod         = -32601
	codeParams         = -32602
	codeInternal       = -32603
	codeNoResource     = -32002
	codeHeaderMismatch = -32020
	codeVersion        = -32022
)

type object = map[string]any

type message struct {
	Version string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params"`
}

// rpcError is an error of the protocol, in contrast to the failure of a tool.
type rpcError struct {
	status  int
	code    int
	message string
	data    any
}

func (e *rpcError) Error() string { return e.message }

// call is one request with what is known about its sender.
type call struct {
	ctx context.Context
	r   *http.Request
	// key is the token from the Authorization header, unchecked.
	key    string
	params json.RawMessage
	modern bool
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	h := w.Header()
	h.Set("Cache-Control", "no-store")
	h.Set("X-Content-Type-Options", "nosniff")
	// A browser sends its page's origin. Strangers' pages must not use this
	// server with what the browser or its network can reach.
	if origin := r.Header.Get("Origin"); origin != "" {
		if !slices.Contains(s.Origins, origin) && !strings.EqualFold(origin, s.origin()) {
			s.refuse(w, nil, &rpcError{http.StatusForbidden, codeInvalid, "This origin may not use the MCP server.", nil})
			return
		}
		h.Set("Access-Control-Allow-Origin", origin)
		h.Set("Vary", "Origin")
		h.Set("Access-Control-Allow-Methods", "POST")
		h.Set("Access-Control-Allow-Headers", "Authorization, Content-Type, Accept, Mcp-Protocol-Version, Mcp-Method, Mcp-Name, Mcp-Session-Id, Last-Event-Id")
	}
	switch r.Method {
	case http.MethodOptions:
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodPost:
	default:
		// No stream for server messages, and no session to end.
		h.Set("Allow", "POST, OPTIONS")
		s.refuse(w, nil, &rpcError{http.StatusMethodNotAllowed, codeInvalid, "Send MCP messages with POST.", nil})
		return
	}
	if media, _, _ := strings.Cut(r.Header.Get("Content-Type"), ";"); !strings.EqualFold(strings.TrimSpace(media), "application/json") {
		s.refuse(w, nil, &rpcError{http.StatusUnsupportedMediaType, codeInvalid, "The content type must be application/json.", nil})
		return
	}
	c := &call{ctx: r.Context(), r: r}
	if scheme, value, ok := strings.Cut(r.Header.Get("Authorization"), " "); ok && strings.EqualFold(scheme, "bearer") {
		c.key = strings.TrimSpace(value)
	}
	limit := int64(maxAnonymous)
	if c.key != "" {
		if _, err := s.Store.Authenticate(c.ctx, c.key); err == nil {
			limit = maxMessage
		}
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, limit))
	if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
		s.refuse(w, nil, &rpcError{http.StatusRequestEntityTooLarge, codeInvalid, "The message is too large. Large ones need a token in the Authorization header.", nil})
		return
	}
	if err != nil {
		s.refuse(w, nil, &rpcError{http.StatusBadRequest, codeParse, "The message could not be read.", nil})
		return
	}
	if batch := bytes.TrimSpace(body); len(batch) > 0 && batch[0] == '[' {
		s.batch(w, c, batch)
		return
	}
	var m message
	if err := json.Unmarshal(body, &m); err != nil {
		s.refuse(w, nil, &rpcError{http.StatusBadRequest, codeParse, "The message is not valid JSON-RPC.", nil})
		return
	}
	if err := s.revision(c, &m); err != nil {
		s.refuse(w, m.ID, err)
		return
	}
	result, err := s.handle(c, &m)
	if err != nil {
		s.refuse(w, m.ID, err)
		return
	}
	if result == nil {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, answer(m.ID, result))
}

func (s *Server) origin() string {
	scheme, rest, _ := strings.Cut(s.PublicURL, "://")
	host, _, _ := strings.Cut(rest, "/")
	return scheme + "://" + host
}

// batch handles the message lists of the revision 2025-03-26.
func (s *Server) batch(w http.ResponseWriter, c *call, body []byte) {
	var list []message
	if v := c.r.Header.Get("Mcp-Protocol-Version"); v != "" && v != assumed {
		s.refuse(w, nil, &rpcError{http.StatusBadRequest, codeInvalid, "Send one message at a time.", nil})
		return
	}
	if err := json.Unmarshal(body, &list); err != nil || len(list) == 0 || len(list) > maxBatch {
		s.refuse(w, nil, &rpcError{http.StatusBadRequest, codeInvalid, "The batch is not valid, empty or too long.", nil})
		return
	}
	var out []object
	for i := range list {
		one := *c
		result, err := s.handle(&one, &list[i])
		if err != nil {
			out = append(out, failure(list[i].ID, s.describe(err)))
		} else if result != nil {
			out = append(out, answer(list[i].ID, result))
		}
	}
	if len(out) == 0 {
		w.WriteHeader(http.StatusAccepted)
		return
	}
	writeJSON(w, http.StatusOK, out)
}

// revision finds out which revision a message follows and checks its headers.
func (s *Server) revision(c *call, m *message) error {
	header := c.r.Header.Get("Mcp-Protocol-Version")
	var p struct {
		Meta map[string]json.RawMessage `json:"_meta"`
		Name string                     `json:"name"`
		URI  string                     `json:"uri"`
	}
	if len(m.Params) > 0 {
		_ = json.Unmarshal(m.Params, &p) // handle reports broken parameters
	}
	var meta string
	_ = json.Unmarshal(p.Meta["io.modelcontextprotocol/protocolVersion"], &meta)
	if header == "" && meta == "" || m.Method == "initialize" {
		return nil
	}
	version := header
	if version == "" {
		version = meta
	}
	if !slices.Contains(supported, version) {
		return &rpcError{http.StatusBadRequest, codeVersion, "Unsupported protocol version.", object{"supported": supported, "requested": clip(version)}}
	}
	if version != stateless {
		return nil
	}
	c.modern = true
	if m.ID == nil {
		return nil
	}
	if meta == "" || p.Meta["io.modelcontextprotocol/clientCapabilities"] == nil {
		return &rpcError{http.StatusBadRequest, codeParams, "_meta needs io.modelcontextprotocol/protocolVersion and io.modelcontextprotocol/clientCapabilities.", nil}
	}
	name := p.Name
	if m.Method == "resources/read" {
		name = p.URI
	}
	if header != meta || unwrap(c.r.Header.Get("Mcp-Method")) != m.Method || unwrap(c.r.Header.Get("Mcp-Name")) != name {
		return &rpcError{http.StatusBadRequest, codeHeaderMismatch, "The headers MCP-Protocol-Version, Mcp-Method and Mcp-Name must match the message.", nil}
	}
	return nil
}

// unwrap decodes a header value that holds more than plain ASCII.
func unwrap(v string) string {
	if rest, ok := strings.CutPrefix(v, "=?base64?"); ok {
		if rest, ok = strings.CutSuffix(rest, "?="); ok {
			if b, err := base64.StdEncoding.DecodeString(rest); err == nil {
				return string(b)
			}
		}
	}
	return v
}

func clip(s string) string {
	if len(s) > 40 {
		return s[:40]
	}
	return s
}

const instructions = `This server runs Apify Actors and pays for them from an HCB organization.
Running Actors and reading their data needs a token (apx_...), in the Authorization header or in a tool's "token" argument.
If you have none, call request_token with the most you may need to spend. A person then approves it and chooses who pays, in the app or at the approval link. After that, call check_token_request to collect the token.`

// handle answers one message. A nil result means that none is expected.
func (s *Server) handle(c *call, m *message) (any, error) {
	if m.Version != "2.0" {
		return nil, &rpcError{http.StatusBadRequest, codeInvalid, "jsonrpc must be 2.0.", nil}
	}
	if m.ID == nil {
		return nil, nil // a notification
	}
	if id := string(m.ID); id == "null" || id[0] == '{' || id[0] == '[' {
		return nil, &rpcError{http.StatusBadRequest, codeInvalid, "id must be a string or a number.", nil}
	}
	if m.Method == "" {
		return nil, &rpcError{http.StatusBadRequest, codeInvalid, "method is missing.", nil}
	}
	c.params = m.Params
	info := object{"name": "apify-proxy", "title": "Apify proxy", "version": "1.0.0", "websiteUrl": s.PublicURL}
	capabilities := object{"tools": object{}, "resources": object{}, "extensions": object{extension: object{}}}
	switch {
	case m.Method == "initialize" && !c.modern:
		var p struct {
			Version string `json:"protocolVersion"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return nil, badParams
		}
		if !slices.Contains(legacy, p.Version) {
			p.Version = newest
		}
		return object{"protocolVersion": p.Version, "capabilities": capabilities, "serverInfo": info, "instructions": instructions}, nil
	case m.Method == "server/discover" && c.modern:
		return c.cached(object{"supportedVersions": supported, "capabilities": capabilities, "instructions": instructions,
			"_meta": object{"io.modelcontextprotocol/serverInfo": info}}), nil
	case m.Method == "ping" && !c.modern:
		return object{}, nil
	case m.Method == "tools/list":
		return c.cached(object{"tools": s.list(c.ctx)}), nil
	case m.Method == "tools/call":
		out, err := s.call(c)
		if err == nil && out != nil && c.modern {
			out["resultType"] = "complete"
		}
		return out, err
	case m.Method == "resources/list":
		return c.cached(object{"resources": []object{appResource()}}), nil
	case m.Method == "resources/templates/list":
		return c.cached(object{"resourceTemplates": []object{}}), nil
	case m.Method == "resources/read":
		var p struct {
			URI string `json:"uri"`
		}
		if err := json.Unmarshal(m.Params, &p); err != nil {
			return nil, badParams
		}
		if p.URI != appURI {
			// Apify's server reads any address of its API with its token
			// here. This one has nothing but the app.
			e := &rpcError{http.StatusOK, codeNoResource, "No such resource.", object{"uri": clip(p.URI)}}
			if c.modern {
				e.status, e.code = http.StatusNotFound, codeParams
			}
			return nil, e
		}
		return c.cached(object{"contents": []object{appContents()}}), nil
	}
	e := &rpcError{http.StatusOK, codeMethod, "There is no such method.", nil}
	if c.modern {
		e.status = http.StatusNotFound
	}
	return nil, e
}

var badParams = &rpcError{http.StatusOK, codeParams, "The parameters are not valid.", nil}

// cached adds what later revisions want to know about a list. It is the same
// for everybody.
func (c *call) cached(v object) object {
	if c.modern {
		v["resultType"], v["ttlMs"], v["cacheScope"] = "complete", 300_000, "public"
	}
	return v
}

func answer(id json.RawMessage, result any) object {
	return object{"jsonrpc": "2.0", "id": id, "result": result}
}

func failure(id json.RawMessage, e *rpcError) object {
	out := object{"code": e.code, "message": e.message}
	if e.data != nil {
		out["data"] = e.data
	}
	if id == nil {
		id = json.RawMessage("null")
	}
	return object{"jsonrpc": "2.0", "id": id, "error": out}
}

func (s *Server) describe(err error) *rpcError {
	if e, ok := errors.AsType[*rpcError](err); ok {
		return e
	}
	s.Log.Error("MCP request failed", "err", err)
	return &rpcError{http.StatusInternalServerError, codeInternal, "Something went wrong. Try again later.", nil}
}

func (s *Server) refuse(w http.ResponseWriter, id json.RawMessage, err error) {
	e := s.describe(err)
	writeJSON(w, e.status, failure(id, e))
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}
