// Package hcb is a small client for the HCB v4 API.
package hcb

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

// Client talks to one HCB server as one OAuth application.
type Client struct {
	Base         string
	ClientID     string
	ClientSecret string
	RedirectURL  string
	HTTP         *http.Client
}

// maxBody bounds one response.
const maxBody = 8 << 20

// Error is a response with a failure status. Anything else that goes wrong is
// a transport error.
type Error struct {
	Status   int
	Code     string
	Messages []string
}

func (e *Error) Error() string {
	s := fmt.Sprintf("HCB answered %d %s", e.Status, e.Code)
	if len(e.Messages) > 0 {
		s += ": " + strings.Join(e.Messages, "; ")
	}
	return s
}

// Token is a pair of OAuth tokens.
type Token struct {
	Access, Refresh string
	Expires         time.Time
	Scopes          string
}

// Org is an organization.
type Org struct {
	ID   string `json:"id"`
	Slug string `json:"slug"`
	Name string `json:"name"`
}

// Is reports whether ref is the ID or the slug of the organization.
func (o Org) Is(ref string) bool { return ref != "" && (o.ID == ref || o.Slug == ref) }

// Transfer is money moved between two organizations.
type Transfer struct {
	ID            string `json:"id"`
	Reason        string `json:"reason"`
	Status        string `json:"status"`
	AmountCents   int64  `json:"amount_cents"`
	TransactionID string `json:"incoming_transaction_id"`
	From          Org    `json:"from"`
	To            Org    `json:"to"`
}

// Dead reports a transfer that moved no money in the end.
func (t *Transfer) Dead() bool {
	return t.Status == "rejected" || t.Status == "errored" || t.Status == "failed"
}

// whole reports whether everything that identifies the transfer is there.
func (t *Transfer) whole() bool {
	return t.ID != "" && t.Status != "" && t.AmountCents > 0 && t.From.ID != "" && t.To.ID != ""
}

// Settled reports a transfer that moved its money.
func (t *Transfer) Settled() bool { return t.Status == "completed" }

// InReview reports a transfer that waits for approval. Its transaction shows
// the decision later.
func (t *Transfer) InReview() bool { return t.Status == "pending" && t.TransactionID != "" }

// Transaction is one line of an organization's ledger.
type Transaction struct {
	ID       string    `json:"id"`
	Date     string    `json:"date"`
	Pending  bool      `json:"pending"`
	Transfer *Transfer `json:"transfer"`
}

// AuthorizeURL is where a person approves the connection. Only whoever has the
// verifier can use the code that comes back (PKCE).
func (c *Client) AuthorizeURL(scopes, state, verifier string) string {
	sum := sha256.Sum256([]byte(verifier))
	q := url.Values{"client_id": {c.ClientID}, "redirect_uri": {c.RedirectURL}, "response_type": {"code"}, "scope": {scopes}, "state": {state},
		"code_challenge": {base64.RawURLEncoding.EncodeToString(sum[:])}, "code_challenge_method": {"S256"}}
	// Spaces as %20 are read the same way everywhere.
	return c.Base + "/api/v4/oauth/authorize?" + strings.ReplaceAll(q.Encode(), "+", "%20")
}

// Exchange turns an authorization code into tokens.
func (c *Client) Exchange(ctx context.Context, code, verifier string) (*Token, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "redirect_uri": {c.RedirectURL}}
	if verifier != "" {
		form.Set("code_verifier", verifier)
	}
	return c.token(ctx, form)
}

// Refresh replaces a token pair. The old refresh token stops working.
func (c *Client) Refresh(ctx context.Context, refresh string) (*Token, error) {
	return c.token(ctx, url.Values{"grant_type": {"refresh_token"}, "refresh_token": {refresh}})
}

func (c *Client) token(ctx context.Context, form url.Values) (*Token, error) {
	form.Set("client_id", c.ClientID)
	form.Set("client_secret", c.ClientSecret)
	var out struct {
		Access  string `json:"access_token"`
		Refresh string `json:"refresh_token"`
		Expires int64  `json:"expires_in"`
		Scope   string `json:"scope"`
	}
	err := c.do(ctx, http.MethodPost, "/api/v4/oauth/token", "", "application/x-www-form-urlencoded", []byte(form.Encode()), &out)
	if err != nil {
		return nil, err
	}
	if out.Access == "" || out.Refresh == "" {
		return nil, errors.New("HCB returned no tokens")
	}
	if out.Expires <= 0 {
		out.Expires = 7200
	}
	return &Token{Access: out.Access, Refresh: out.Refresh, Scopes: out.Scope, Expires: time.Now().Add(time.Duration(out.Expires) * time.Second)}, nil
}

// Organizations lists the organizations of the token's user.
func (c *Client) Organizations(ctx context.Context, access string) ([]Org, error) {
	var out []Org
	err := c.do(ctx, http.MethodGet, "/api/v4/user/organizations", access, "", nil, &out)
	return out, err
}

// CreateTransfer moves money. HCB has no idempotency key: after any error for
// which NotExecuted is false, the transfer may exist.
//
// A successful answer that is broken or incomplete returns an error together
// with the fields that could be read. They can show that HCB made another
// transfer, but not that it made this one.
func (c *Client) CreateTransfer(ctx context.Context, access, from, to string, cents int64, name string) (*Transfer, error) {
	body, err := json.Marshal(map[string]any{"to_organization_id": to, "amount_cents": cents, "name": name})
	if err != nil {
		return nil, err
	}
	raw, err := c.send(ctx, http.MethodPost, "/api/v4/organizations/"+url.PathEscape(from)+"/transfers", access, "application/json", body)
	if err != nil {
		if len(raw) == 0 {
			return nil, err
		}
		return partial(raw), err
	}
	var out Transfer
	if err := decode(raw, &out); err != nil {
		return partial(raw), err
	}
	if out.ID == "" || out.Status == "" {
		return partial(raw), errors.New("HCB returned an incomplete transfer")
	}
	return &out, nil
}

// NotExecuted reports whether an error proves that HCB did not carry out the
// request.
func NotExecuted(err error) bool {
	if he, ok := errors.AsType[*Error](err); ok {
		return he.Status >= 300 && he.Status < 500 && he.Status != http.StatusRequestTimeout
	}
	if op, ok := errors.AsType[*net.OpError](err); ok && op.Op == "dial" {
		return true
	}
	_, ok := errors.AsType[*net.DNSError](err)
	return ok
}

// Page is part of a ledger.
type Page struct {
	Rows []Transaction
	// Total counts the rows of the whole ledger.
	Total int
	// More reports that other pages follow.
	More bool
}

var errPage = errors.New("HCB returned an incomplete list")

// Transactions reads one page of a ledger, pending ones first, then newest
// first. The cursor after is the ID of the last transaction seen.
//
// A transfer that is missing here can be sent again, so a page with anything
// odd in it is an error.
func (c *Client) Transactions(ctx context.Context, access, org, after string) (*Page, error) {
	q := url.Values{"limit": {strconv.Itoa(100)}}
	if after != "" {
		q.Set("after", after)
	}
	var out struct {
		More  *bool          `json:"has_more"`
		Total *int           `json:"total_count"`
		Data  *[]Transaction `json:"data"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/v4/organizations/"+url.PathEscape(org)+"/transactions?"+q.Encode(), access, "", nil, &out); err != nil {
		return nil, err
	}
	if out.More == nil || out.Total == nil || out.Data == nil || *out.Data == nil {
		return nil, errPage
	}
	for _, x := range *out.Data {
		if x.ID == "" || (x.Transfer != nil && !x.Transfer.whole()) {
			return nil, errPage
		}
	}
	return &Page{Rows: *out.Data, Total: *out.Total, More: *out.More}, nil
}

// Transaction reads one transaction.
func (c *Client) Transaction(ctx context.Context, access, id string) (*Transaction, error) {
	var out Transaction
	err := c.do(ctx, http.MethodGet, "/api/v4/transactions/"+url.PathEscape(id), access, "", nil, &out)
	return &out, err
}

func (c *Client) do(ctx context.Context, method, path, access, contentType string, body []byte, out any) error {
	raw, err := c.send(ctx, method, path, access, contentType, body)
	if err != nil {
		return err
	}
	return decode(raw, out)
}

func decode(raw []byte, out any) error {
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decode HCB response: %w", err)
	}
	return nil
}

// send returns the body of a successful answer. When the body breaks off, it
// returns the part that arrived and an error.
func (c *Client) send(ctx context.Context, method, path, access, contentType string, body []byte) ([]byte, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.Base+path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	if contentType != "" {
		req.Header.Set("Content-Type", contentType)
	}
	req.Header.Set("Accept", "application/json")
	if access != "" {
		req.Header.Set("Authorization", "Bearer "+access)
	}
	client := *c.HTTP
	// A followed redirect could repeat a transfer or leak a token.
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("no response")
	}
	defer resp.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxBody+1))
	if resp.StatusCode/100 != 2 {
		e := &Error{Status: resp.StatusCode}
		var detail struct {
			Error    string   `json:"error"`
			Messages []string `json:"messages"`
		}
		if json.Unmarshal(raw, &detail) == nil {
			e.Code, e.Messages = detail.Error, detail.Messages
		}
		return nil, e
	}
	if err != nil {
		return raw, err
	}
	if len(raw) > maxBody {
		return raw, errors.New("HCB response is too large")
	}
	return raw, nil
}
