// Package approve serves the page on which a person approves or denies an
// agent's request for a token. The same page is the MCP App.
package approve

import (
	"embed"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/hackclub/apify-proxy/internal/billing"
	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/tokens"
)

//go:embed static
var static embed.FS

func file(name string) string {
	b, err := static.ReadFile("static/" + name)
	if err != nil {
		panic(err) // the files are embedded at build time
	}
	return string(b)
}

// App returns the page as one document for an MCP App, which cannot load files.
func App() string {
	return strings.NewReplacer(
		`data-host="web"`, `data-host="mcp"`,
		`<link rel="stylesheet" href="/approve/assets/style.css">`, "<style>"+file("style.css")+"</style>",
		`<script src="/approve/assets/app.js" defer></script>`, "",
		"</body>", "<script>"+file("app.js")+"</script></body>",
	).Replace(file("index.html"))
}

// Options configures the page.
type Options struct {
	Tokens    *tokens.Service
	PublicURL string
	Log       *slog.Logger
}

type server struct{ Options }

const maxBody = 16 << 10

// New returns the handler for everything below /approve/.
func New(o Options) http.Handler {
	s := &server{o}
	mux := http.NewServeMux()
	asset := func(name, kind string) {
		body := file(name)
		mux.HandleFunc("GET /approve/assets/"+name, func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Type", kind)
			_, _ = io.WriteString(w, body)
		})
	}
	asset("app.js", "text/javascript; charset=utf-8")
	asset("style.css", "text/css; charset=utf-8")
	page := func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_, _ = io.WriteString(w, file("index.html"))
	}
	mux.HandleFunc("GET /approve/{$}", page)
	mux.HandleFunc("GET /approve/{id}", page)
	mux.HandleFunc("GET /approve/{id}/sign-in", s.signIn)
	route := func(pattern string, f func(*http.Request) (any, error)) {
		mux.HandleFunc(pattern, func(w http.ResponseWriter, r *http.Request) {
			r.Body = http.MaxBytesReader(w, r.Body, maxBody)
			s.answer(w, r, f)
		})
	}
	route("POST /approve/{$}", s.create)
	route("GET /approve/{id}/state", s.state)
	route("GET /approve/{id}/organizations", func(r *http.Request) (any, error) {
		by, err := s.session(r)
		if err != nil {
			return nil, err
		}
		return s.Tokens.Organizations(r.Context(), by)
	})
	route("POST /approve/{id}/decide", s.decide)
	route("POST /approve/{id}/claim", s.claim)
	protected := http.NewCrossOriginProtection().Handler(mux)
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		h := w.Header()
		// Nobody may frame the page and trick a person into a click.
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; connect-src 'self'; img-src data:; form-action 'none'; base-uri 'none'; frame-ancestors 'none'")
		h.Set("X-Frame-Options", "DENY")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		protected.ServeHTTP(w, r)
	})
}

// --- Cookies ---

// Cookie returns the cookie that holds a session's secret. Each request has
// its own, so that one browser can decide several. The admin site has an empty
// request. Scripts cannot read it, and other sites cannot make the browser send
// it with their own requests.
func Cookie(publicURL, request, value string) *http.Cookie {
	secure := strings.HasPrefix(publicURL, "https://")
	c := &http.Cookie{Name: CookieName(publicURL, request), Value: value, Path: "/", HttpOnly: true, Secure: secure, SameSite: http.SameSiteLaxMode, MaxAge: int(time.Hour / time.Second)}
	if value == "" {
		c.MaxAge = -1
	}
	return c
}

// CookieName returns the name of that cookie.
func CookieName(publicURL, request string) string {
	name := "hcb-admin"
	if request != "" {
		name = "hcb-" + request
	}
	if strings.HasPrefix(publicURL, "https://") {
		return "__Host-" + name // the browser then keeps other hosts out
	}
	return name
}

// LinkCookie returns the cookie of the browser that asked for a link which
// nobody else may finish. Each link has its own, so that several can be open.
func LinkCookie(publicURL, link, value string) *http.Cookie {
	return Cookie(publicURL, "link-"+link, value)
}

func (s *server) session(r *http.Request) (*billing.Session, error) {
	id := r.PathValue("id")
	c, err := r.Cookie(CookieName(s.PublicURL, id))
	if err != nil {
		return nil, nil
	}
	return s.Tokens.Billing.Session(r.Context(), c.Value, id)
}

// --- Routes ---

// signIn sends the browser to HCB. A stranger's link can lead here, but what
// comes back belongs to this browser and this request, and nothing happens
// until the person chooses an organization and approves.
func (s *server) signIn(w http.ResponseWriter, r *http.Request) {
	back := "/approve/" + url.PathEscape(r.PathValue("id"))
	q, err := s.Tokens.Lookup(r.Context(), r.PathValue("id"))
	if err == nil && q.Status == tokens.Pending {
		var secret, page string
		if secret, page, err = s.Tokens.Billing.StartSession(r.Context(), q.ID); err == nil {
			http.SetCookie(w, Cookie(s.PublicURL, q.ID, secret))
			http.Redirect(w, r, page, http.StatusSeeOther)
			return
		}
	}
	if _, known := tokens.Explain(err); err != nil && !known {
		s.Log.Error("an HCB sign-in could not start", "err", err)
		back += "?hcb=failed"
	}
	http.Redirect(w, r, back, http.StatusSeeOther)
}

func (s *server) state(r *http.Request) (any, error) {
	q, err := s.Tokens.Lookup(r.Context(), r.PathValue("id"))
	if err != nil {
		return nil, err
	}
	v := s.Tokens.View(q)
	v["configured"] = s.Tokens.Billing.Configured()
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	v["signed_in"] = by.SignedIn()
	if by.SignedIn() {
		if v["code"], err = s.Tokens.Billing.Code(r.Context(), by); err != nil {
			return nil, err
		}
	}
	return v, nil
}

func (s *server) create(r *http.Request) (any, error) {
	var in tokens.Ask
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	q, claim, err := s.Tokens.Request(r.Context(), s.Tokens.Networks.Of(r), in)
	if err != nil {
		return nil, err
	}
	v := s.Tokens.View(q)
	v["claim_token"] = claim
	return v, nil
}

func (s *server) decide(r *http.Request) (any, error) {
	var in tokens.Decision
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	by, err := s.session(r)
	if err != nil {
		return nil, err
	}
	q, err := s.Tokens.Decide(r.Context(), by, r.PathValue("id"), in)
	if err != nil {
		return nil, err
	}
	return s.Tokens.View(q), nil
}

func (s *server) claim(r *http.Request) (any, error) {
	var in struct {
		Claim string `json:"claim_token"`
	}
	if err := decode(r, &in); err != nil {
		return nil, err
	}
	q, token, err := s.Tokens.Claim(r.Context(), r.PathValue("id"), in.Claim)
	if err != nil {
		return nil, err
	}
	v := s.Tokens.View(q)
	if token != "" {
		v["token"], v["base_url"], v["mcp_url"] = token, s.PublicURL, s.PublicURL+"/mcp"
	}
	return v, nil
}

func decode(r *http.Request, out any) error {
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(out); err != nil {
		return tokens.InputError("the body is not the expected JSON object")
	}
	return nil
}

func (s *server) answer(w http.ResponseWriter, r *http.Request, f func(*http.Request) (any, error)) {
	out, err := f(r)
	status := http.StatusOK
	if err != nil {
		words, ok := tokens.Explain(err)
		status = http.StatusBadRequest
		switch {
		case !ok:
			s.Log.Error("an approval request failed", "err", err)
			status, words = http.StatusInternalServerError, "something went wrong; try again later"
		case errors.Is(err, store.ErrNotFound):
			status = http.StatusNotFound
		case errors.Is(err, billing.ErrSignedOut), errors.Is(err, billing.ErrCannotPay):
			status = http.StatusForbidden
		case errors.Is(err, tokens.ErrClosed):
			status = http.StatusConflict
		case errors.Is(err, tokens.ErrBusy), errors.Is(err, tokens.ErrNetworkBusy):
			status = http.StatusTooManyRequests
		}
		out = map[string]string{"error": strings.ToUpper(words[:1]) + words[1:]}
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(out)
}
