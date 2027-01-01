package mcp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"time"

	"github.com/hackclub/apify-proxy/internal/approve"
	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/money"
	"github.com/hackclub/apify-proxy/internal/runs"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

// The MCP Apps extension.
const (
	extension = "io.modelcontextprotocol/ui"
	appURI    = "ui://apify-proxy/token-request.html"
	appMIME   = "text/html;profile=mcp-app"
)

// appMeta tells hosts how to show the app. Some read it in the list and some in
// the document, so both have it.
func appMeta() object {
	// The app loads nothing and connects to nothing. It talks to the host only.
	return object{"ui": object{"csp": object{"connectDomains": []string{}, "resourceDomains": []string{}}, "prefersBorder": true,
		"permissions": object{"clipboardWrite": object{}}}}
}

func appResource() object {
	return object{"uri": appURI, "name": "token-request", "title": "Approve an Apify token", "mimeType": appMIME,
		"description": "Lets a person choose the HCB organization and the limit of a token.", "_meta": appMeta()}
}

func appContents() object {
	return object{"uri": appURI, "mimeType": appMIME, "text": approve.App(), "_meta": appMeta()}
}

// tool is a tool with its description.
type tool struct {
	name string
	def  object
	run  func(c *call, args json.RawMessage) (object, error)
}

// toolError is a failure that the model should read.
type toolError string

func (e toolError) Error() string { return string(e) }

// schema helpers

func props(required []string, p object) object {
	if required == nil {
		required = []string{}
	}
	return object{"type": "object", "properties": p, "required": required, "additionalProperties": false}
}

func typed(kind, description string, more ...object) object {
	o := object{"type": kind, "description": description}
	for _, m := range more {
		maps.Copy(o, m)
	}
	return o
}

func text(description string) object { return typed("string", description) }

// result makes the answer of a tool: structured data, and text for clients and
// models that read only that.
func result(structured object, words string) object {
	return object{"content": []object{{"type": "text", "text": words}}, "structuredContent": structured}
}

// list returns the tools for tools/list.
func (s *Server) list(ctx context.Context) []object {
	out := []object{}
	for _, t := range s.tools {
		out = append(out, t.def)
	}
	return append(out, s.discovery(ctx)...)
}

// call runs one tool.
func (s *Server) call(c *call) (object, error) {
	var p struct {
		Name string          `json:"name"`
		Args json.RawMessage `json:"arguments"`
	}
	if err := json.Unmarshal(c.params, &p); err != nil || p.Name == "" {
		return nil, badParams
	}
	if len(p.Args) == 0 || string(p.Args) == "null" {
		p.Args = json.RawMessage("{}")
	}
	var out object
	err := error(&rpcError{200, codeParams, "There is no such tool.", nil})
	if discoveryTools[p.Name] {
		out, err = s.discover(c, p.Name, p.Args)
	}
	for _, t := range s.tools {
		if t.name == p.Name {
			out, err = t.run(c, p.Args)
		}
	}
	if err == nil {
		return out, nil
	}
	if _, ok := errors.AsType[*rpcError](err); ok {
		return nil, err
	}
	words, ok := tokens.Explain(err)
	if e, is := errors.AsType[toolError](err); is {
		words, ok = string(e), true
	}
	if e, is := errors.AsType[*apiError](err); is {
		words, ok = e.message, true
	}
	if !ok {
		if c.ctx.Err() == nil {
			s.Log.Error("an MCP tool failed", "tool", p.Name, "err", err)
		}
		words = "something went wrong; try again later"
	}
	return object{"content": []object{{"type": "text", "text": "Error: " + words + "."}}, "isError": true}, nil
}

// decode reads the arguments of a tool. A misspelled limit must not vanish.
func decode(args json.RawMessage, out any) error {
	dec := json.NewDecoder(bytes.NewReader(args))
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return toolError("the arguments do not fit the schema: " + err.Error())
	}
	return nil
}

// --- Token requests ---

// Who can do what:
//
//	The agent has the request ID and the claim secret. It can ask, look and
//	collect.
//	The person's browser has a cookie, set on this site, that no script and no
//	agent can read. Together with a sign-in at HCB it can approve.
//	The MCP App runs in the agent's client, where that cookie does not reach.
//	The person types a code there, which only their browser page shows.
//
// A host hides the tools named app_ from the model, but nothing here relies on
// that. Without the code they tell and do nothing that the agent could not do
// anyway. No tool returns the code.
func (s *Server) tokenTools() []tool {
	all := s.tokenToolList()
	for _, t := range all {
		t.def["name"] = t.name
	}
	return all
}

func (s *Server) tokenToolList() []tool {
	limits := object{
		"max_limit_usd":     typed("number", "The most that the token may ever spend, in USD, over all its runs. For example 10.", object{"minimum": 0.01, "maximum": 10000}),
		"reason":            typed("string", "What the token is for. The person who approves reads this.", object{"maxLength": 500}),
		"name":              typed("string", "A short label for the token.", object{"maxLength": 80}),
		"per_run_limit_usd": typed("number", "The most that one run may spend, in USD.", object{"exclusiveMinimum": 0}),
		"expires_in_hours":  typed("integer", "How long the token works after you collect it. Without this it works until the limit is used up.", object{"minimum": 1, "maximum": 8760}),
	}
	id := object{"request_id": text("The request_id from request_token.")}
	ui := func(visibility ...string) object {
		u := object{"visibility": visibility}
		if visibility[0] == "model" {
			u["resourceUri"] = appURI
		}
		return object{"ui": u}
	}
	with := func(a object, b object) object {
		out := maps.Clone(a)
		maps.Copy(out, b)
		return out
	}
	status := typed("string", "How the request stands.", object{"enum": []string{tokens.Pending, tokens.Approved, tokens.Denied, tokens.Claimed, tokens.Expired}})
	request := object{"request_id": text("Identifies the request."), "status": status, "max_limit_usd": text("The limit in USD."), "expires_at": text("When the request or the token expires.")}
	open := func(p object) object { // other fields may follow
		return object{"type": "object", "properties": p}
	}
	code := object{"code": text("The code from the person's browser page.")}
	return []tool{
		{"request_token", object{
			"title":       "Request a limited Apify token",
			"description": "Ask a person for an Apify token with a spending limit. Returns an approval link, a request_id and a claim_token. Show the person the link unless the app is visible. Then call check_token_request until they have decided. You cannot approve the request yourself.",
			"inputSchema": props([]string{"max_limit_usd"}, limits),
			"outputSchema": open(with(request, object{"claim_token": text("Secret. Collects the token after the approval."),
				"approval_url": text("Where a person approves or denies.")})),
			"annotations": object{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": true},
			"_meta":       ui("model", "app"),
		}, s.requestToken},
		{"check_token_request", object{
			"title":       "Check a token request and collect the token",
			"description": "Tells whether the person has decided. After an approval the first call returns the token, and no later call does, so keep it. Wait at least 5 seconds between calls.",
			"inputSchema": props([]string{"request_id", "claim_token"}, with(id, object{"claim_token": text("The claim_token from request_token.")})),
			"outputSchema": open(with(request, object{"token": text("The API token. Present once."), "base_url": text("The base URL for Apify clients."),
				"mcp_url": text("This MCP server, for an Authorization header with the token.")})),
			"annotations": object{"readOnlyHint": false, "destructiveHint": false, "openWorldHint": false},
			"_meta":       ui("app", "model"),
		}, s.checkRequest},
		{"get_token_status", object{
			"title":       "Get what is left of a token",
			"description": "Shows the limit of a token, what it has spent, what open runs hold, and what is left.",
			"inputSchema": props(nil, object{"token": tokenArgument}),
			"outputSchema": open(object{"status": typed("string", "Whether the token works.", object{"enum": []string{runs.KeyActive, runs.KeyExhausted, runs.KeyExpired, runs.KeyRevoked, runs.KeySuspended, runs.KeyMonthOver}}),
				"max_limit_usd": typed("string", "The limit, or null without one.", object{"type": []string{"string", "null"}}), "spent_usd": text("Known costs."),
				"held_usd": text("What open runs may still cost."), "remaining_usd": typed("string", "What new runs may cost.", object{"type": []string{"string", "null"}}),
				"too_many_open_runs": typed("boolean", "Whether the next run has to wait until one ends.")}),
			"annotations": object{"readOnlyHint": true, "openWorldHint": false},
		}, s.tokenStatus},
		{"open_token_request_form", object{
			"title":       "Open the form for a new token",
			"description": "Shows the person a form in which they choose a limit themselves. Use it when they want a token but did not say how much. In a client without MCP Apps, give them the link instead.",
			"inputSchema": props(nil, object{}),
			"annotations": object{"readOnlyHint": true, "openWorldHint": false},
			"_meta":       ui("model"),
		}, func(*call, json.RawMessage) (object, error) {
			link := s.PublicURL + "/approve/"
			return result(object{"form_url": link}, "The form is open. Without the app, the person can use "+link+" and give you the token."), nil
		}},
		{"app_get_request", object{
			"title": "Show a request in the app", "description": "For the app only.",
			"inputSchema": props([]string{"request_id"}, id), "annotations": object{"readOnlyHint": true}, "_meta": ui("app"),
		}, func(c *call, args json.RawMessage) (object, error) {
			var in struct {
				ID string `json:"request_id"`
			}
			if err := decode(args, &in); err != nil {
				return nil, err
			}
			r, err := s.Tokens.Lookup(c.ctx, in.ID)
			if err != nil {
				return nil, err
			}
			return result(s.view(r), "Request "+r.ID+" is "+r.Status+"."), nil
		}},
		{"app_list_organizations", object{
			"title": "List the person's organizations in the app", "description": "For the app only. Needs the code from the person's browser.",
			"inputSchema": props([]string{"request_id", "code"}, with(id, code)), "annotations": object{"readOnlyHint": true}, "_meta": ui("app"),
		}, func(c *call, args json.RawMessage) (object, error) {
			var in struct {
				ID   string `json:"request_id"`
				Code string `json:"code"`
			}
			if err := decode(args, &in); err != nil {
				return nil, err
			}
			by, err := s.Tokens.Billing.CodeSession(c.ctx, in.ID, in.Code)
			if err != nil {
				return nil, err
			}
			all, err := s.Tokens.Organizations(c.ctx, by)
			if err != nil {
				return nil, err
			}
			return result(object{"organizations": all}, fmt.Sprintf("%d organizations.", len(all))), nil
		}},
		{"app_decide_request", object{
			"title": "Approve or deny in the app", "description": "For the app only. An approval needs the code from the person's browser.",
			"inputSchema": props([]string{"request_id", "approve"}, with(with(with(id, code), limits), object{
				"approve": typed("boolean", "Whether to approve."), "hcb_org_id": text("The organization that pays.")})),
			"annotations": object{"readOnlyHint": false, "destructiveHint": false}, "_meta": ui("app"),
		}, func(c *call, args json.RawMessage) (object, error) {
			var in struct {
				tokens.Decision
				ID   string `json:"request_id"`
				Code string `json:"code"`
			}
			if err := decode(args, &in); err != nil {
				return nil, err
			}
			var by *billing.Session
			var err error
			if in.Approve {
				if by, err = s.Tokens.Billing.CodeSession(c.ctx, in.ID, in.Code); err != nil {
					return nil, err
				}
			}
			r, err := s.Tokens.Decide(c.ctx, by, in.ID, in.Decision)
			if err != nil {
				return nil, err
			}
			return result(s.view(r), "Request "+r.ID+" is "+r.Status+"."), nil
		}},
	}
}

// view describes a request with its links.
func (s *Server) view(r *tokens.Request) object {
	v := s.Tokens.View(r)
	v["approval_url"] = s.PublicURL + "/approve/" + url.PathEscape(r.ID)
	v["sign_in_url"] = s.PublicURL + "/approve/" + url.PathEscape(r.ID) + "/sign-in"
	return v
}

func (s *Server) requestToken(c *call, args json.RawMessage) (object, error) {
	var in tokens.Ask
	if err := decode(args, &in); err != nil {
		return nil, err
	}
	r, claim, err := s.Tokens.Request(c.ctx, s.Tokens.Networks.Of(c.r), in)
	if err != nil {
		return nil, err
	}
	v := s.view(r)
	v["claim_token"] = claim
	return result(v, fmt.Sprintf(`A person must now approve a token that may spend at most $%s.

Approval link: %s
request_id: %s
claim_token: %s

Show the link to the person, unless they see the app. Then call check_token_request with the request_id and the claim_token until they have decided. Do not show the claim_token. The request ends at %s.`,
		money.USD(r.MaxMicros), v["approval_url"], r.ID, claim, v["expires_at"])), nil
}

func (s *Server) checkRequest(c *call, args json.RawMessage) (object, error) {
	var in struct {
		ID    string `json:"request_id"`
		Claim string `json:"claim_token"`
	}
	if err := decode(args, &in); err != nil {
		return nil, err
	}
	r, token, err := s.Tokens.Claim(c.ctx, in.ID, in.Claim)
	if err != nil {
		return nil, err
	}
	v := s.view(r)
	if token == "" {
		return result(v, map[string]string{
			tokens.Pending: "The person has not decided yet. Ask again in a few seconds, or remind them: " + fmt.Sprint(v["approval_url"]),
			tokens.Denied:  "The person denied the request. Do not ask again unless they want you to.",
			tokens.Claimed: "The token was collected before and is not shown again. Make a new request if it is lost.",
			tokens.Expired: "The request has expired. Make a new one if you still need a token.",
		}[r.Status]), nil
	}
	v["token"], v["base_url"], v["mcp_url"] = token, s.PublicURL, s.PublicURL+"/mcp"
	return result(v, fmt.Sprintf(`Approved. %s pays at most $%s.

token: %s

Keep the token now: it is not shown again. Use it in one of these ways:
- Pass it as the "token" argument of the Apify tools of this server, such as call-actor.
- Send it as "Authorization: Bearer <token>" to %s/mcp.
- Use %s as the base URL of an Apify client, with this token.`, r.OrgName, money.USD(r.MaxMicros), token, s.PublicURL, s.PublicURL)), nil
}

var tokenArgument = text("A token (apx_...) from check_token_request. Not needed if the connection sends one in its Authorization header.")

func (s *Server) tokenStatus(c *call, args json.RawMessage) (object, error) {
	in := struct {
		Token string `json:"token"`
	}{}
	if err := decode(args, &in); err != nil {
		return nil, err
	}
	if in.Token == "" {
		in.Token = c.key
	}
	if in.Token == "" {
		return nil, needToken
	}
	k, err := s.Runs.Key(c.ctx, in.Token)
	if errors.Is(err, store.ErrNotFound) {
		return nil, toolError("this token is not valid")
	}
	if err != nil {
		return nil, err
	}
	v := tokens.Month(&k.Month)
	maps.Copy(v, object{"name": k.Name, "status": k.Status, "max_limit_usd": nil, "per_run_limit_usd": money.USD(k.RunMaxMicros), "next_run_limit_usd": money.USD(k.NextRunMicros()),
		"billed_usd": money.USD(k.BilledMicros), "unbilled_usd": money.USD(k.UnbilledMicros), "spent_usd": money.USD(k.SpentMicros), "held_usd": money.USD(k.HeldMicros),
		"remaining_usd": nil, "too_many_open_runs": k.RunsFull, "organization": k.Organization, "expires_at": nil})
	words := fmt.Sprintf("The token is %s. It has spent $%s and has no limit of its own.", k.Status, money.USD(k.SpentMicros))
	if k.MaxMicros != nil {
		v["max_limit_usd"], v["remaining_usd"] = money.USD(*k.MaxMicros), money.USD(k.LeftMicros())
		words = fmt.Sprintf("The token is %s. It has spent $%s of $%s, open runs hold $%s, and $%s is left.",
			k.Status, money.USD(k.SpentMicros), money.USD(*k.MaxMicros), money.USD(k.HeldMicros), money.USD(k.LeftMicros()))
	}
	if k.UnbilledMicros > 0 {
		words += fmt.Sprintf(" Its runs cost $%s more than the limit, which the organization does not pay.", money.USD(k.UnbilledMicros))
	}
	words += fmt.Sprintf(" All tokens and keys of the account share $%s a month, of which $%s is available until %s (UTC). One run may cost at most $%s, and the next one $%s.",
		money.USD(k.Month.LimitMicros), money.USD(k.Month.LeftMicros), k.Month.ResetsAt.UTC().Format(time.DateOnly), money.USD(k.RunMaxMicros), money.USD(k.NextRunMicros()))
	if k.RunsFull {
		words += " Too many runs are open, so the next one has to wait until one ends."
	}
	if k.ExpiresAt != nil {
		v["expires_at"] = k.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return result(v, words), nil
}
