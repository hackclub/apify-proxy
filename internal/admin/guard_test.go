package admin

import (
	"bytes"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/hackclub/apify-proxy/internal/network"
)

const (
	here, there = "203.0.113.5", "203.0.113.6"
	right       = "right-password-example"
)

type site struct {
	t *testing.T
	h http.Handler
}

func newSite(t *testing.T, edit ...func(*Options)) *site {
	t.Helper()
	log := slog.New(slog.DiscardHandler)
	o := Options{Username: "operator", Password: right, PublicURL: "https://proxy.example.com", Log: log, Key: bytes.Repeat([]byte{7}, 32), Networks: &network.Finder{Log: log}}
	for _, f := range edit {
		f(&o)
	}
	return &site{t, New(o)}
}

// open loads the start page. An empty password sends none.
func (s *site) open(address, pass string, cookies ...*http.Cookie) *http.Response {
	s.t.Helper()
	r := httptest.NewRequest("GET", "/admin/", nil)
	r.RemoteAddr = address + ":1234"
	if pass != "" {
		r.SetBasicAuth("operator", pass)
	}
	for _, c := range cookies {
		r.AddCookie(c)
	}
	w := httptest.NewRecorder()
	s.h.ServeHTTP(w, r)
	return w.Result()
}

func (s *site) want(status int, when, address, pass string, cookies ...*http.Cookie) *http.Response {
	s.t.Helper()
	r := s.open(address, pass, cookies...)
	if r.StatusCode != status {
		s.t.Errorf("%s: %d, want %d", when, r.StatusCode, status)
	}
	return r
}

// slow sends wrong passwords until the next one has to wait.
func (s *site) slow(address string, cookies ...*http.Cookie) {
	s.t.Helper()
	for range freeGuesses {
		s.want(401, "a free guess", address, "wrong", cookies...)
	}
}

func (s *site) cookie() *http.Cookie {
	s.t.Helper()
	all := s.want(200, "sign-in", there, right).Cookies()
	if len(all) != 1 {
		s.t.Fatalf("%v", all)
	}
	return all[0]
}

func TestGuessesSlowDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		s.slow(here)
		for _, wait := range []int{1, 2, 4, 8, 16, 32, 60, 60} {
			// Even the right password says nothing now, or a guesser would
			// not have to wait.
			for _, pass := range []string{"wrong", right} {
				r := s.want(429, "too early", here, pass)
				if r.Header.Get("Retry-After") != strconv.Itoa(wait) || r.Header.Get("WWW-Authenticate") != "" || r.Header.Get("Cache-Control") != "no-store" || len(r.Cookies()) != 0 {
					t.Errorf("want %d seconds: %v", wait, r.Header)
				}
			}
			s.want(401, "no password", here, "")
			s.want(200, "another network", there, right)
			time.Sleep(time.Duration(wait)*time.Second - time.Millisecond)
			s.want(429, "a moment too early", here, right)
			time.Sleep(time.Millisecond)
			s.want(401, "after the wait", here, "wrong")
		}
		// Asking too early did not make the wait longer.
		time.Sleep(time.Minute)
		s.want(200, "the right password after the wait", here, right)
		s.want(200, "and again", here, right)
		// It does not give others in the network new guesses.
		s.want(401, "a guess", here, "wrong")
		s.want(429, "the next guess", here, "wrong")
		time.Sleep(forgetGuesses + time.Second)
		s.slow(here)
		s.want(429, "after a long pause", here, "wrong")
	})
}

func TestGuessesAtOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		var mu sync.Mutex
		var wg sync.WaitGroup
		got := map[int]int{}
		for i := range 200 {
			wg.Go(func() {
				r := s.open(here, fmt.Sprintf("wrong-%d", i))
				mu.Lock()
				got[r.StatusCode]++
				mu.Unlock()
			})
		}
		wg.Wait()
		if got[401] != freeGuesses || got[429] != 200-freeGuesses {
			t.Errorf("%v", got)
		}
	})
}

// A stranger can share the operator's network, or seem to. A browser that
// signed in before has its own count.
func TestKnownBrowserIsNotLockedOut(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		c := s.cookie()
		if !c.HttpOnly || !c.Secure || c.SameSite != http.SameSiteLaxMode || c.Path != "/" || !strings.HasPrefix(c.Name, "__Host-") || c.MaxAge < 86400 {
			t.Errorf("%+v", c)
		}
		s.slow(here)
		s.want(429, "without the cookie", here, right)
		if r := s.want(200, "with it", here, right, c); len(r.Cookies()) != 0 {
			t.Error("a good cookie is replaced")
		}
		// It is no password.
		s.want(401, "only the cookie", here, "", c)
		// Guesses with it have a limit too, which is the same everywhere.
		s.slow(there, c)
		s.want(429, "guesses with the cookie", "203.0.113.7", right, c)
		s.want(200, "another browser there", there, right)
		// After a restart it still works.
		again := newSite(t)
		again.slow(here)
		again.want(200, "after a restart", here, right, c)
	})
}

func TestMadeUpCookies(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s := newSite(t)
		good := s.cookie()
		name, tag, ok := strings.Cut(good.Value, ".")
		if !ok {
			t.Fatal(good.Value)
		}
		others := map[string]string{"empty": "", "dot": ".", "no tag": name, "no name": "." + tag, "another name": "x" + name + "." + tag, "another tag": name + "." + tag[1:] + "A", "long": strings.Repeat("x", 4000)}
		for what, edit := range map[string]func(*Options){
			"another password": func(o *Options) { o.Password = "earlier-password-example" },
			"another user":     func(o *Options) { o.Username = "operatorx" },
			"another key":      func(o *Options) { o.Key = bytes.Repeat([]byte{8}, 32) },
		} {
			o := newSite(t, edit)
			r := httptest.NewRequest("GET", "/admin/", nil)
			user, pass := "operator", right
			switch what {
			case "another password":
				pass = "earlier-password-example"
			case "another user":
				user = "operatorx"
			}
			r.SetBasicAuth(user, pass)
			w := httptest.NewRecorder()
			o.h.ServeHTTP(w, r)
			if all := w.Result().Cookies(); len(all) == 1 {
				others[what] = all[0].Value
			} else {
				t.Fatalf("%s: %v", what, all)
			}
		}
		s.slow(here)
		for what, value := range others {
			s.want(429, what, here, right, &http.Cookie{Name: good.Name, Value: value})
			// The next good sign-in replaces it.
			if r := s.want(200, what, there, right, &http.Cookie{Name: good.Name, Value: value}); len(r.Cookies()) != 1 {
				t.Errorf("%s: kept", what)
			}
		}
	})
}

func TestCookieWithoutTLS(t *testing.T) {
	c := newSite(t, func(o *Options) { o.PublicURL = "http://localhost:8080" }).cookie()
	if c.Secure || strings.HasPrefix(c.Name, "__") {
		t.Errorf("%+v", c)
	}
}

// Somebody with very many networks cannot fill the memory, and forgetting
// them never makes anybody wait.
func TestGuardIsBounded(t *testing.T) {
	var g guard
	now := time.Now()
	for i := range 2*maxGuessers + 10 {
		for range 2 {
			if g.try(strconv.Itoa(i), false, now) != 0 {
				t.Fatal("a new network waits")
			}
		}
		if len(g.guesses) > maxGuessers {
			t.Fatalf("%d entries", len(g.guesses))
		}
	}
	if g.try("operator", true, now) != 0 {
		t.Error("the operator waits")
	}
	// Old entries go first, so that a slow network stays slow.
	g = guard{}
	for i := range maxGuessers - 1 {
		g.try(strconv.Itoa(i), false, now)
	}
	now = now.Add(forgetGuesses + time.Second)
	for range freeGuesses {
		g.try("slow", false, now)
	}
	g.try("new", false, now)
	if g.try("slow", false, now) == 0 || len(g.guesses) != 2 {
		t.Errorf("%d entries", len(g.guesses))
	}
}
