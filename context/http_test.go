package context

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

type closeIdleRoundTripper struct {
	rt         roundTripFunc
	closeCount int
}

func (c *closeIdleRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return c.rt(req)
}

func (c *closeIdleRoundTripper) CloseIdleConnections() {
	c.closeCount++
}

func TestExtractHTTPHeaders(t *testing.T) {
	t.Run("extracts trims ignores unrelated and picks first multi-value", func(t *testing.T) {
		h := http.Header{}
		h.Set(HeaderEnv, " prod ")
		h.Set(HeaderCluster, "   ")
		h.Set(HeaderUserID, "\tu-100\n")
		h.Add(HeaderColor, " blue ")
		h.Add(HeaderColor, "green")
		h.Set("X-Trace-Id", "should-be-ignored")

		ctx := ExtractHTTPHeaders(context.Background(), h)
		want := Meta{Env: "prod", Cluster: "", UserID: "u-100", Color: "blue"}
		got, ok := Lookup(ctx)
		if !ok || got != want {
			t.Fatalf("Lookup = (%+v, %v), want (%+v, true)", got, ok, want)
		}
	})

	t.Run("nil ctx and nil headers are safe", func(t *testing.T) {
		ctx := ExtractHTTPHeaders(nil, nil)
		if ctx == nil {
			t.Fatal("ExtractHTTPHeaders(nil, nil) returned nil context")
		}
		got, ok := Lookup(ctx)
		if !ok || got != (Meta{}) {
			t.Fatalf("Lookup = (%+v, %v), want (Meta{}, true)", got, ok)
		}
	})

	t.Run("overwrites parent meta completely on ingress", func(t *testing.T) {
		parent := WithMeta(context.Background(), Meta{
			Env:     "prod",
			Cluster: "cn",
			UserID:  "old-user",
			Color:   "red",
		})

		emptyChild := ExtractHTTPHeaders(parent, http.Header{})
		if got, ok := Lookup(emptyChild); !ok || got != (Meta{}) {
			t.Fatalf("empty header ingress = (%+v, %v), want (Meta{}, true)", got, ok)
		}

		nilChild := ExtractHTTPHeaders(parent, nil)
		if got, ok := Lookup(nilChild); !ok || got != (Meta{}) {
			t.Fatalf("nil header ingress = (%+v, %v), want (Meta{}, true)", got, ok)
		}

		if got := From(parent); got != (Meta{Env: "prod", Cluster: "cn", UserID: "old-user", Color: "red"}) {
			t.Fatalf("parent Meta mutated: got %+v", got)
		}
	})
}

func TestInjectHTTPHeaders(t *testing.T) {
	t.Run("nil ctx or nil headers are no-op", func(t *testing.T) {
		h := http.Header{}
		InjectHTTPHeaders(nil, h)
		if len(h) != 0 {
			t.Fatalf("expected empty header for nil ctx, got %v", h)
		}
		InjectHTTPHeaders(WithEnv(context.Background(), "prod"), nil)
	})

	t.Run("writes non-empty skips empty overwrites existing preserves unrelated", func(t *testing.T) {
		ctx := WithMeta(context.Background(), Meta{
			Env:    "prod",
			UserID: "u42",
		})
		h := http.Header{}
		h.Set(HeaderEnv, "old-env")
		h.Set("Authorization", "Bearer token")

		InjectHTTPHeaders(ctx, h)

		if got := h.Get(HeaderEnv); got != "prod" {
			t.Fatalf("HeaderEnv = %q, want %q", got, "prod")
		}
		if got := h.Get(HeaderUserID); got != "u42" {
			t.Fatalf("HeaderUserID = %q, want %q", got, "u42")
		}
		if vals := h.Values(HeaderCluster); len(vals) != 0 {
			t.Fatalf("HeaderCluster should not be set, got %v", vals)
		}
		if vals := h.Values(HeaderColor); len(vals) != 0 {
			t.Fatalf("HeaderColor should not be set, got %v", vals)
		}
		if got := h.Get("Authorization"); got != "Bearer token" {
			t.Fatalf("Authorization = %q, want %q", got, "Bearer token")
		}
	})

	t.Run("works through wrapped contexts", func(t *testing.T) {
		type k struct{}
		base := WithMeta(context.Background(), Meta{
			Env:     "staging",
			Cluster: "eu",
			UserID:  "u7",
			Color:   "canary",
		})
		wrapped, cancel := context.WithTimeout(context.WithValue(base, k{}, 123), time.Second)
		defer cancel()

		h := http.Header{}
		InjectHTTPHeaders(wrapped, h)

		if h.Get(HeaderEnv) != "staging" ||
			h.Get(HeaderCluster) != "eu" ||
			h.Get(HeaderUserID) != "u7" ||
			h.Get(HeaderColor) != "canary" {
			t.Fatalf("injected headers mismatch: %v", h)
		}
	})
}

func TestNewTransportNilBaseFallsBackToDefault(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get(HeaderEnv) != "prod" || r.Header.Get(HeaderUserID) != "u1" {
			t.Errorf("unexpected headers: env=%q user=%q", r.Header.Get(HeaderEnv), r.Header.Get(HeaderUserID))
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	tr := NewTransport(nil)
	if tr == nil {
		t.Fatal("NewTransport(nil) returned nil")
	}

	ctx := WithMeta(context.Background(), Meta{Env: "prod", UserID: "u1"})
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatalf("NewRequestWithContext: %v", err)
	}
	client := &http.Client{Transport: tr}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatalf("client.Do: %v", err)
	}
	_ = resp.Body.Close()
}

func TestNewTransportNilRequestDelegatesWithoutPanic(t *testing.T) {
	wantErr := errors.New("nil request")
	called := false
	stub := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		called = true
		if req != nil {
			t.Fatalf("expected nil req, got %v", req)
		}
		return nil, wantErr
	})

	resp, err := NewTransport(stub).RoundTrip(nil)
	if !called {
		t.Fatal("base RoundTrip was not called")
	}
	if resp != nil || !errors.Is(err, wantErr) {
		t.Fatalf("RoundTrip(nil) = (%v, %v), want (nil, %v)", resp, err, wantErr)
	}
}

func TestNewTransportNoOverwriteAndRequestImmutability(t *testing.T) {
	ctx := WithMeta(context.Background(), Meta{
		Env:     "prod",
		Cluster: "cn",
		UserID:  "u1",
		Color:   "blue",
	})

	t.Run("preserves explicit headers and does not mutate original request", func(t *testing.T) {
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com", nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		req.Header.Set(HeaderColor, "override")
		req.Header.Set("X-Custom", "keep")

		var received *http.Request
		stub := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			received = r
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		resp, err := NewTransport(stub).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		_ = resp.Body.Close()

		if received == nil || received == req {
			t.Fatal("expected cloned request distinct from original req")
		}
		if received.Header.Get(HeaderEnv) != "prod" ||
			received.Header.Get(HeaderCluster) != "cn" ||
			received.Header.Get(HeaderUserID) != "u1" ||
			received.Header.Get(HeaderColor) != "override" ||
			received.Header.Get("X-Custom") != "keep" {
			t.Fatalf("received headers mismatch: %v", received.Header)
		}

		// Original request headers must remain untouched.
		if len(req.Header) != 2 || req.Header.Get(HeaderColor) != "override" || req.Header.Get("X-Custom") != "keep" {
			t.Fatalf("original req.Header was mutated: %v", req.Header)
		}
	})

	t.Run("handles nil req.Header without panic or mutating original", func(t *testing.T) {
		req := (&http.Request{}).WithContext(ctx)
		req.Header = nil

		var received *http.Request
		stub := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			received = r
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		resp, err := NewTransport(stub).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip with nil Header: %v", err)
		}
		_ = resp.Body.Close()

		if received == nil || received == req {
			t.Fatal("expected cloned request")
		}
		if received.Header.Get(HeaderEnv) != "prod" ||
			received.Header.Get(HeaderCluster) != "cn" ||
			received.Header.Get(HeaderUserID) != "u1" ||
			received.Header.Get(HeaderColor) != "blue" {
			t.Fatalf("received headers mismatch: %v", received.Header)
		}
		if req.Header != nil {
			t.Fatalf("original req.Header should stay nil, got %v", req.Header)
		}
	})
}

func TestNewTransportZeroCloneFastPath(t *testing.T) {
	t.Run("no meta passes original request pointer directly", func(t *testing.T) {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, "http://example.com", nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}

		var received *http.Request
		stub := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			received = r
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		resp, err := NewTransport(stub).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		_ = resp.Body.Close()

		if received != req {
			t.Fatal("expected zero-clone fast path to pass original *http.Request pointer")
		}
	})

	t.Run("all non-empty fields already set skips clone", func(t *testing.T) {
		ctx := WithEnv(context.Background(), "prod")
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://example.com", nil)
		if err != nil {
			t.Fatalf("NewRequestWithContext: %v", err)
		}
		req.Header.Set(HeaderEnv, "manual")

		var received *http.Request
		stub := roundTripFunc(func(r *http.Request) (*http.Response, error) {
			received = r
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		})

		resp, err := NewTransport(stub).RoundTrip(req)
		if err != nil {
			t.Fatalf("RoundTrip: %v", err)
		}
		_ = resp.Body.Close()

		if received != req {
			t.Fatal("expected zero-clone fast path when all target headers are already explicitly set")
		}
		if received.Header.Get(HeaderEnv) != "manual" {
			t.Fatalf("HeaderEnv = %q, want %q", received.Header.Get(HeaderEnv), "manual")
		}
	})
}

func TestNewTransportCloseIdleConnections(t *testing.T) {
	stub := &closeIdleRoundTripper{
		rt: func(req *http.Request) (*http.Response, error) {
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
		},
	}

	client := &http.Client{Transport: NewTransport(stub)}
	client.CloseIdleConnections()
	if stub.closeCount != 1 {
		t.Fatalf("base CloseIdleConnections count = %d, want 1", stub.closeCount)
	}

	// Base without CloseIdleConnections must not panic.
	minimal := roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(""))}, nil
	})
	(&http.Client{Transport: NewTransport(minimal)}).CloseIdleConnections()
}

func TestHTTPPropagationEndToEndConcurrent(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := ExtractHTTPHeaders(r.Context(), r.Header)
		m := From(ctx)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(m)
	}))
	defer srv.Close()

	client := &http.Client{
		Transport: NewTransport(srv.Client().Transport),
	}

	const workers = 32
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			want := Meta{
				Env:     fmt.Sprintf("env-%d", id%2),
				Cluster: fmt.Sprintf("cluster-%d", id%3),
				UserID:  fmt.Sprintf("user-%d", id),
				Color:   fmt.Sprintf("color-%d", id%5),
			}
			ctx, cancel := context.WithTimeout(WithMeta(context.Background(), want), 5*time.Second)
			defer cancel()

			req, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.URL, nil)
			if err != nil {
				t.Errorf("worker %d NewRequestWithContext: %v", id, err)
				return
			}
			resp, err := client.Do(req)
			if err != nil {
				t.Errorf("worker %d Do: %v", id, err)
				return
			}
			defer resp.Body.Close()

			var got Meta
			if err := json.NewDecoder(resp.Body).Decode(&got); err != nil {
				t.Errorf("worker %d decode: %v", id, err)
				return
			}
			if got != want {
				t.Errorf("worker %d echoed Meta = %+v, want %+v", id, got, want)
			}
		}(i)
	}
	wg.Wait()
}
