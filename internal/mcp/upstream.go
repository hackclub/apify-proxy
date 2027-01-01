package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

// Upstream is Apify's own MCP server. Only its tools for finding Actors and
// reading documentation are used, and they need no account. So no token is ever
// sent there, neither the shared one nor the caller's, and it can neither spend
// money nor see anything private.
type Upstream struct {
	Base string
	HTTP *http.Client

	mu     sync.Mutex
	tools  []object
	nextAt time.Time
}

// discoveryTools are the upstream tools that are passed on. Any other one
// stays hidden, even if the server starts to offer more.
var discoveryTools = map[string]bool{"search-actors": true, "fetch-actor-details": true, "search-apify-docs": true, "fetch-apify-docs": true}

const (
	listFor      = time.Hour
	listRetry    = time.Minute
	listTimeout  = 10 * time.Second
	maxUpstream  = 8 << 20
	upstreamPath = "/?tools=search-actors,fetch-actor-details,docs"
)

// list returns the definitions of the discovery tools. It keeps them for a
// while, and the old ones when the server cannot be reached.
func (u *Upstream) list(ctx context.Context) ([]object, error) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if time.Now().Before(u.nextAt) {
		return u.tools, nil
	}
	// The result is for everybody, so one caller who leaves must not end it.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), listTimeout)
	defer cancel()
	var out struct {
		Tools []object `json:"tools"`
	}
	if err := u.send(ctx, "tools/list", "", object{}, &out); err != nil {
		u.nextAt = time.Now().Add(listRetry)
		return u.tools, err
	}
	u.tools = nil
	for _, t := range out.Tools {
		if name, _ := t["name"].(string); discoveryTools[name] {
			u.tools = append(u.tools, t)
		}
	}
	u.nextAt = time.Now().Add(listFor)
	return u.tools, nil
}

func (u *Upstream) call(ctx context.Context, name string, args object) (object, error) {
	var out struct {
		Content    []any  `json:"content"`
		Structured object `json:"structuredContent"`
		Failed     bool   `json:"isError"`
	}
	if err := u.send(ctx, "tools/call", name, object{"name": name, "arguments": args}, &out); err != nil {
		return nil, err
	}
	if out.Content == nil {
		out.Content = []any{}
	}
	v := object{"content": out.Content}
	if out.Structured != nil {
		v["structuredContent"] = out.Structured
	}
	if out.Failed {
		v["isError"] = true
	}
	return v, nil
}

// send makes one stateless request.
func (u *Upstream) send(ctx context.Context, method, name string, params object, out any) error {
	params["_meta"] = object{
		"io.modelcontextprotocol/protocolVersion":    stateless,
		"io.modelcontextprotocol/clientCapabilities": object{},
		"io.modelcontextprotocol/clientInfo":         object{"name": "apify-proxy", "version": "1.0.0"},
	}
	body, err := json.Marshal(object{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	if err != nil {
		return err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, u.Base+upstreamPath, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("User-Agent", "apify-proxy")
	req.Header.Set("Mcp-Protocol-Version", stateless)
	req.Header.Set("Mcp-Method", method)
	if name != "" {
		req.Header.Set("Mcp-Name", name)
	}
	resp, err := u.HTTP.Do(req)
	if err != nil {
		return err
	}
	if resp == nil {
		return errors.New("no response")
	}
	defer resp.Body.Close()
	var m struct {
		Result json.RawMessage `json:"result"`
		Error  *struct {
			Code    int    `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	in := io.LimitReader(resp.Body, maxUpstream)
	if strings.HasPrefix(resp.Header.Get("Content-Type"), "text/event-stream") {
		lines := bufio.NewScanner(in)
		lines.Buffer(nil, maxUpstream)
		// One answer is expected. Notifications may come first.
		for m.Result == nil && m.Error == nil && lines.Scan() {
			if data, ok := strings.CutPrefix(lines.Text(), "data:"); ok {
				_ = json.Unmarshal([]byte(data), &m)
			}
		}
		if err := lines.Err(); err != nil {
			return err
		}
	} else if err := json.NewDecoder(in).Decode(&m); err != nil {
		return fmt.Errorf("the MCP server of Apify answered %d without JSON", resp.StatusCode)
	}
	if m.Error != nil {
		return fmt.Errorf("the MCP server of Apify answered %d: %d %s", resp.StatusCode, m.Error.Code, m.Error.Message)
	}
	if resp.StatusCode != http.StatusOK || m.Result == nil {
		return fmt.Errorf("the MCP server of Apify answered %d without a result", resp.StatusCode)
	}
	return json.Unmarshal(m.Result, out)
}
