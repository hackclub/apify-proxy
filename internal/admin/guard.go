package admin

import (
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"fmt"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/hackclub/apify-proxy/internal/secret"
)

const (
	// freeGuesses is how many wrong passwords in a row need no wait. Then the
	// wait doubles from firstWait to longestWait. That is short, because an
	// operator can share the network of a guesser.
	freeGuesses = 10
	firstWait   = time.Second
	longestWait = time.Minute
	// forgetGuesses is how long after the last wrong one they stop counting.
	// It is so long that a pause never allows more guesses than longestWait.
	forgetGuesses = time.Hour
	// maxGuessers bounds the memory for networks.
	maxGuessers = 10_000
)

// guard slows down whoever sends wrong passwords. Each network has its own
// count, so nobody can make another network wait. It is per process.
type guard struct {
	mu      sync.Mutex
	guesses map[string]guesses
}

type guesses struct {
	wrong       int
	last, until time.Time
}

// try counts a password and returns how long the sender must wait, or zero if
// the password may be used or refused now. During a wait even the right one
// gets no other answer, or guessing would go on. A right one does not reset the
// count, since somebody else in that network may be guessing.
func (g *guard) try(who string, right bool, now time.Time) time.Duration {
	g.mu.Lock()
	defer g.mu.Unlock()
	a, known := g.guesses[who]
	if now.Before(a.until) {
		return a.until.Sub(now) // does not make the wait longer
	}
	if right {
		return 0
	}
	if now.Sub(a.last) > forgetGuesses {
		a = guesses{}
	}
	if !known {
		g.room(now)
	}
	a.wrong, a.last = a.wrong+1, now
	if over := a.wrong - freeGuesses; over >= 0 {
		a.until = now.Add(min(longestWait, firstWait<<min(over, 16)))
	}
	g.guesses[who] = a
	return 0
}

// room makes sure that another entry fits.
func (g *guard) room(now time.Time) {
	if g.guesses == nil {
		g.guesses = map[string]guesses{}
	}
	if len(g.guesses) < maxGuessers {
		return
	}
	for who, a := range g.guesses {
		if now.Sub(a.last) > forgetGuesses {
			delete(g.guesses, who)
		}
	}
	if len(g.guesses) >= maxGuessers {
		// Turning people away would be worse than forgetting.
		clear(g.guesses)
	}
}

// --- Known browsers ---

// A browser that has signed in gets a cookie with a name and its tag. It is no
// password, but gives the browser a count of its own. So a stranger in the same
// network, or behind a reverse proxy that is missing in the settings, cannot
// make it wait.

const browserCookieAge = 90 * 24 * time.Hour

func (s *server) browserCookie() string {
	if strings.HasPrefix(s.PublicURL, "https://") {
		return "__Host-admin-browser" // the browser then keeps other hosts out
	}
	return "admin-browser"
}

// tag signs the name of a browser. Another password ends all of them.
func (s *server) tag(name string) string {
	m := hmac.New(sha256.New, s.Key)
	_, _ = fmt.Fprintf(m, "admin browser %q %q %q", s.Username, s.Password, name)
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

// browser returns the name of a known browser.
func (s *server) browser(r *http.Request) (string, bool) {
	c, err := r.Cookie(s.browserCookie())
	if err != nil {
		return "", false
	}
	name, tag, _ := strings.Cut(c.Value, ".")
	return name, subtle.ConstantTimeCompare([]byte(tag), []byte(s.tag(name))) == 1
}

func (s *server) newBrowser() (*http.Cookie, error) {
	name, err := secret.Random(16)
	if err != nil {
		return nil, err
	}
	return &http.Cookie{Name: s.browserCookie(), Value: name + "." + s.tag(name), Path: "/", HttpOnly: true, Secure: strings.HasPrefix(s.PublicURL, "https://"),
		SameSite: http.SameSiteLaxMode, MaxAge: int(browserCookieAge / time.Second)}, nil
}

// admit counts a password and reports whether the request may go on to be
// answered. If not, it has told the sender to wait.
func (s *server) admit(w http.ResponseWriter, r *http.Request, right bool) bool {
	who, known := s.browser(r)
	if known {
		who = "browser " + who
	} else {
		who = s.Networks.Of(r)
	}
	if wait := s.guard.try(who, right, time.Now()); wait > 0 {
		seconds := strconv.Itoa(int(math.Ceil(wait.Seconds())))
		w.Header().Set("Retry-After", seconds)
		writeJSON(w, http.StatusTooManyRequests, object{"error": "Too many wrong passwords. Try again in " + seconds + " seconds."})
		return false
	}
	if right && !known {
		c, err := s.newBrowser()
		if err != nil {
			s.Log.Error("a browser got no cookie", "err", err)
			return true
		}
		http.SetCookie(w, c)
	}
	return true
}
