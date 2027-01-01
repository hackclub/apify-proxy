// Package apify is a small client for the upstream Apify API.
package apify

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// Client sends requests with the service's own Apify tokens.
type Client struct {
	Base      *url.URL
	Transport http.RoundTripper
	token     string
	runToken  string // only for StartRun
	http      *http.Client
	actors    actorCache
}

// maxJSON bounds the JSON documents that the service itself reads.
const maxJSON = 16 << 20

// New returns a client for one Apify account. Runs are started with runToken, or
// with token when it is empty.
func New(base, token, runToken string) (*Client, error) {
	u, err := url.Parse(strings.TrimRight(base, "/"))
	if err != nil {
		return nil, errors.New("invalid Apify base URL")
	}
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 320 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          200,
		MaxIdleConnsPerHost:   100,
		ForceAttemptHTTP2:     true,
		// Bodies pass through exactly as upstream encoded them.
		DisableCompression: true,
	}
	c := &Client{Base: u, Transport: transport, token: token, runToken: cmp.Or(runToken, token)}
	c.http = &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	return c, nil
}

// Authorize replaces any credentials in h with the upstream token. It is never
// the one that starts runs.
func (c *Client) Authorize(h http.Header) { authorize(h, c.token) }

func authorize(h http.Header, token string) { h.Set("Authorization", "Bearer "+token) }

// URL builds an upstream URL from an escaped path and a raw query.
func (c *Client) URL(escapedPath, rawQuery string) (*url.URL, error) {
	path, err := url.PathUnescape(escapedPath)
	if err != nil {
		return nil, err
	}
	u := *c.Base
	u.Path, u.RawPath, u.RawQuery = c.Base.Path+path, c.Base.EscapedPath()+escapedPath, rawQuery
	return &u, nil
}

// Do sends one request. The caller closes the response body.
func (c *Client) Do(ctx context.Context, method, path string, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	return c.do(ctx, c.token, method, path, query, header, body)
}

func (c *Client) do(ctx context.Context, token, method, path string, query url.Values, header http.Header, body []byte) (*http.Response, error) {
	u, err := c.URL(path, query.Encode())
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, method, u.String(), bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if header != nil {
		req.Header = header.Clone()
	}
	authorize(req.Header, token)
	resp, err := c.http.Do(req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("no response")
	}
	return resp, nil
}

// Error is an upstream response with a failure status.
type Error struct{ Response }

func (e *Error) Error() string { return fmt.Sprintf("apify returned status %d", e.Status) }

// IsStatus reports whether err is an upstream response with this status.
func IsStatus(err error, status int) bool {
	e, ok := errors.AsType[*Error](err)
	return ok && e.Status == status
}

// JSON sends a request and decodes the "data" object of a 2xx response.
func (c *Client) JSON(ctx context.Context, method, path string, query url.Values, out any) error {
	resp, err := c.Exchange(ctx, method, path, query, nil, nil)
	if err != nil {
		return err
	}
	if resp.Status/100 != 2 {
		return &Error{Response: *resp}
	}
	return DecodeData(resp.Body, out)
}

// DecodeData decodes {"data": ...} and rejects a response without it.
func DecodeData(body []byte, out any) error {
	var envelope struct {
		Data json.RawMessage `json:"data"`
	}
	if err := json.Unmarshal(body, &envelope); err != nil {
		return fmt.Errorf("decode Apify response: %w", err)
	}
	if len(envelope.Data) == 0 || string(envelope.Data) == "null" {
		return errors.New("decode Apify response: no data")
	}
	if err := json.Unmarshal(envelope.Data, out); err != nil {
		return fmt.Errorf("decode Apify response: %w", err)
	}
	return nil
}

// ErrTooLarge reports a body over the allowed size.
var ErrTooLarge = errors.New("body is too large")

// ReadAll reads at most limit bytes and fails if there are more.
func ReadAll(r io.Reader, limit int64) ([]byte, error) {
	b, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(b)) > limit {
		return nil, ErrTooLarge
	}
	return b, nil
}

// Response is a whole upstream response.
type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

// Exchange sends a request and reads the whole response, whatever its status.
func (c *Client) Exchange(ctx context.Context, method, path string, query url.Values, header http.Header, body []byte) (*Response, error) {
	return c.exchange(ctx, c.token, method, path, query, header, body)
}

// StartRun is Exchange for the one request that starts a run of an Actor or a
// task. The token of this request decides what the run can access. Requests
// about a run that exists, also to restart or change it, go through Exchange.
func (c *Client) StartRun(ctx context.Context, path string, query url.Values, header http.Header, body []byte) (*Response, error) {
	return c.exchange(ctx, c.runToken, http.MethodPost, path, query, header, body)
}

func (c *Client) exchange(ctx context.Context, token, method, path string, query url.Values, header http.Header, body []byte) (*Response, error) {
	resp, err := c.do(ctx, token, method, path, query, header, body)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	out, err := ReadAll(resp.Body, maxJSON)
	if err != nil {
		return nil, &url.Error{Op: method, URL: path, Err: err}
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: out}, nil
}
