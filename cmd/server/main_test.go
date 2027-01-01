package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hackclub/apify-proxy/internal/store"
	"github.com/hackclub/apify-proxy/internal/testdb"
)

func quiet() *slog.Logger { return slog.New(slog.DiscardHandler) }

func open(t *testing.T, url string) *store.Store {
	t.Helper()
	s, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(s.Close)
	return s
}

func TestPrepareRefusesPendingMigrations(t *testing.T) {
	s := open(t, testdb.URL(t))
	err := prepare(t.Context(), s, false, quiet())
	if err == nil || !strings.Contains(err.Error(), "MIGRATE_ON_START") {
		t.Errorf("want an error that names the setting, got %v", err)
	}
	if pending, err := s.Pending(t.Context()); err != nil || len(pending) == 0 {
		t.Errorf("the schema changed without being asked: %v %v", pending, err)
	}
}

// Several replicas of a new version start at the same moment.
func TestPrepareMigratesFromSeveralReplicas(t *testing.T) {
	url := testdb.URL(t)
	var wg sync.WaitGroup
	for range 4 {
		s := open(t, url)
		wg.Go(func() {
			if err := prepare(t.Context(), s, true, quiet()); err != nil {
				t.Error(err)
			}
		})
	}
	wg.Wait()
	s := open(t, url)
	if err := prepare(t.Context(), s, false, quiet()); err != nil {
		t.Errorf("not migrated: %v", err)
	}
}

// Platforms kill a process about 30 seconds after the stop signal.
func TestDrainLeavesTimeBeforeTheKill(t *testing.T) {
	if linger+drain+settle > 26*time.Second {
		t.Errorf("stopping can take %s", linger+drain+settle)
	}
}

func TestServeStopsInOrder(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	began, finish := make(chan struct{}), make(chan struct{})
	mux := http.NewServeMux()
	mux.HandleFunc("/", func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "ok") })
	mux.HandleFunc("/slow", func(w http.ResponseWriter, _ *http.Request) {
		close(began)
		<-finish
		_, _ = io.WriteString(w, "whole answer")
	})
	get := func(path string) (string, error) {
		c := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
		r, err := c.Get("http://" + l.Addr().String() + path)
		if err != nil {
			return "", err
		}
		defer func() { _ = r.Body.Close() }()
		b, err := io.ReadAll(r.Body)
		return string(b), err
	}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() {
		served <- serve(ctx, &http.Server{Handler: mux, ReadHeaderTimeout: time.Second}, l, 500*time.Millisecond, 10*time.Second)
	}()
	slow := make(chan string, 1)
	go func() {
		body, err := get("/slow")
		slow <- body + errText(err)
	}()
	<-began
	stop()
	// The load balancer may still send requests just after the signal.
	if body, err := get("/"); err != nil || body != "ok" {
		t.Errorf("a request right after the signal: %q %v", body, err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for {
		if _, err := get("/"); err != nil {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("still accepting requests")
		}
		time.Sleep(20 * time.Millisecond)
	}
	select {
	case err := <-served:
		t.Fatalf("stopped before the open request ended: %v", err)
	default:
	}
	close(finish)
	if got := <-slow; got != "whole answer" {
		t.Errorf("open request: %q", got)
	}
	if err := <-served; err != nil {
		t.Error(err)
	}
}

func TestServeCutsEndlessRequests(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	began := make(chan struct{})
	srv := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		close(began)
		<-r.Context().Done()
	})}
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	served := make(chan error, 1)
	go func() { served <- serve(ctx, srv, l, 0, 50*time.Millisecond) }()
	go func() {
		if r, err := http.Get("http://" + l.Addr().String()); err == nil {
			_ = r.Body.Close()
		}
	}()
	<-began
	stop()
	select {
	case err := <-served:
		if err != nil {
			t.Error(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not stop")
	}
}

func TestServeReportsAListenerFailure(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_ = l.Close()
	if err := serve(t.Context(), &http.Server{ReadHeaderTimeout: time.Second}, l, 0, time.Second); err == nil || errors.Is(err, http.ErrServerClosed) {
		t.Errorf("%v", err)
	}
}

func errText(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}
