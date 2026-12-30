package autostart

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestNeverStartsRemoteOrForeignServer(t *testing.T) {
	t.Setenv(DisableEnv, "1")
	if _, err := Ensure(t.Context(), Options{URL: "https://example.invalid"}); !errors.Is(err, ErrNotLoopback) {
		t.Errorf("remote: %v", err)
	}
	if _, err := Ensure(t.Context(), Options{URL: "https://user:dummy@localhost:1"}); err == nil || strings.Contains(err.Error(), "dummy") {
		t.Error("unexpected credential handling")
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected credential or redirect")
		}
		http.Redirect(w, r, "/elsewhere", 302)
	}))
	defer srv.Close()
	if _, err := Ensure(t.Context(), Options{URL: srv.URL, Token: "dummy"}); !errors.Is(err, ErrPortHeld) {
		t.Errorf("foreign: %v", err)
	}
}

func TestTLSHealthHasNoToken(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
			t.Error("unexpected probe")
		}
		io.WriteString(w, `{"ok":true}`)
	}))
	defer srv.Close()
	if r, err := Ensure(t.Context(), Options{URL: srv.URL, Token: "dummy"}); err != nil || r.Started || r.URL != srv.URL {
		t.Fatalf("running server: %v", err)
	}
}

type stub struct {
	applies bool
	calls   int
}

func (s *stub) Name() string                          { return "mock starter" }
func (s *stub) Log() string                           { return "mock.log" }
func (s *stub) Applies(context.Context) (bool, error) { return s.applies, nil }
func (s *stub) Start(context.Context, Options) error  { s.calls++; return nil }

func TestStartTimeoutAndLockCancellation(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", home)
	t.Setenv(DisableEnv, "1")
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	skip, first, last := &stub{}, &stub{applies: true}, &stub{applies: true}
	opts := Options{URL: srv.URL, Wait: 30 * time.Millisecond, Token: "dummy", Starters: []Starter{skip, first, last}}
	_, err := Ensure(t.Context(), opts)
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "mock starter (mock.log)") || strings.Contains(err.Error(), "dummy") || first.calls != 1 || last.calls != 0 || skip.calls != 0 {
		t.Fatal("unexpected starter selection or timeout")
	}
	cache, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	f, err := os.Open(cache + "/loupe/start.lock")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	if err := lockStart(t.Context(), f); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if _, err := Ensure(ctx, opts); !errors.Is(err, context.DeadlineExceeded) || first.calls != 1 {
		t.Fatal("started with lock held")
	}
}

func TestFailedReadinessRedactsServerBody(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/healthz" {
			io.WriteString(w, `{"ok":true}`)
			return
		}
		if r.URL.Path != "/api/version" || r.Header.Get("Authorization") != "Bearer dummy" {
			t.Error("wrong version request")
		}
		http.Error(w, "dummy", 401)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	if err := waitReady(t.Context(), server.Client(), u, Options{Token: "dummy"}); err == nil || strings.Contains(err.Error(), "dummy") || !strings.Contains(err.Error(), "401") {
		t.Fatal("bad readiness failure")
	}
}

func TestSlowOrDroppedHealthDoesNotStartAnotherServer(t *testing.T) {
	for _, slow := range []bool{true, false} {
		var attempts atomic.Int32
		server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/healthz" || r.Header.Get("Authorization") != "" {
				t.Error("unexpected request")
			}
			if attempts.Add(1) == 1 {
				if !slow {
					panic(http.ErrAbortHandler)
				}
				time.Sleep(2500 * time.Millisecond)
			}
			io.WriteString(w, `{"ok":true}`)
		}))
		defer server.Close()
		starter := &stub{applies: true}
		got, err := Ensure(t.Context(), Options{URL: server.URL, Wait: 5 * time.Second, Starters: []Starter{starter}})
		if err != nil || got.Started || starter.calls != 0 || got.URL != server.URL {
			t.Errorf("slow=%t: got %+v, starts %d, err %v", slow, got, starter.calls, err)
		}
	}
}

func TestReadinessRetriesDroppedHealthAndVersion(t *testing.T) {
	var health, version atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if r.Header.Get("Authorization") != "" {
				t.Error("credential on probe")
			}
			if health.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			io.WriteString(w, `{"ok":true}`)
		case "/api/version":
			if version.Add(1) == 1 {
				panic(http.ErrAbortHandler)
			}
			io.WriteString(w, `{"version":"dev","protocol":1}`)
		}
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	if err := waitReady(ctx, server.Client(), u, Options{Token: "fixture"}); err != nil || version.Load() != 2 {
		t.Errorf("version attempts %d, err %v", version.Load(), err)
	}
}

func TestReadinessTimeoutIncludesLastFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		panic(http.ErrAbortHandler)
	}))
	defer server.Close()
	u, _ := url.Parse(server.URL)
	ctx, cancel := context.WithTimeout(t.Context(), 150*time.Millisecond)
	defer cancel()
	err := waitReady(ctx, server.Client(), u, Options{Token: "fixture"})
	if !errors.Is(err, context.DeadlineExceeded) || !strings.Contains(err.Error(), "EOF") || errors.Is(err, ErrPortHeld) {
		t.Fatalf("lost transport failure: %v", err)
	}
}
