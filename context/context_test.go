package context

import (
	"context"
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestHeaderConstants(t *testing.T) {
	if HeaderEnv != "X-Env" {
		t.Fatalf("HeaderEnv = %q, want %q", HeaderEnv, "X-Env")
	}
	if HeaderCluster != "X-Cluster" {
		t.Fatalf("HeaderCluster = %q, want %q", HeaderCluster, "X-Cluster")
	}
	if HeaderUserID != "X-User-Id" {
		t.Fatalf("HeaderUserID = %q, want %q", HeaderUserID, "X-User-Id")
	}
	if HeaderColor != "X-Color" {
		t.Fatalf("HeaderColor = %q, want %q", HeaderColor, "X-Color")
	}
}

func TestMetaIsZeroAndComparable(t *testing.T) {
	if !(Meta{}).IsZero() {
		t.Fatal("zero Meta should report IsZero() == true")
	}

	nonZeroCases := []Meta{
		{Env: "dev"},
		{Cluster: "cn"},
		{UserID: "u1"},
		{Color: "blue"},
	}
	for _, m := range nonZeroCases {
		if m.IsZero() {
			t.Fatalf("Meta %+v should report IsZero() == false", m)
		}
	}

	a := Meta{Env: "prod", Cluster: "cn", UserID: "u1", Color: "blue"}
	b := Meta{Env: "prod", Cluster: "cn", UserID: "u1", Color: "blue"}
	if a != b {
		t.Fatalf("expected %+v == %+v", a, b)
	}
}

func TestNilContextSafety(t *testing.T) {
	if m, ok := Lookup(nil); ok || m != (Meta{}) {
		t.Fatalf("Lookup(nil) = (%+v, %v), want (Meta{}, false)", m, ok)
	}
	if m := From(nil); m != (Meta{}) {
		t.Fatalf("From(nil) = %+v, want Meta{}", m)
	}
	if Env(nil) != "" || Cluster(nil) != "" || UserID(nil) != "" || Color(nil) != "" {
		t.Fatal("single-field readers on nil ctx should all return empty string")
	}

	if ctx := WithMeta(nil, Meta{Env: "dev", UserID: "u1"}); ctx == nil || From(ctx) != (Meta{Env: "dev", UserID: "u1"}) {
		t.Fatalf("WithMeta(nil, ...) failed, got %+v", From(ctx))
	}
	if ctx := WithEnv(nil, "dev"); ctx == nil || Env(ctx) != "dev" {
		t.Fatalf("WithEnv(nil, ...) = %q, want %q", Env(ctx), "dev")
	}
	if ctx := WithCluster(nil, "cn"); ctx == nil || Cluster(ctx) != "cn" {
		t.Fatalf("WithCluster(nil, ...) = %q, want %q", Cluster(ctx), "cn")
	}
	if ctx := WithUserID(nil, "u1"); ctx == nil || UserID(ctx) != "u1" {
		t.Fatalf("WithUserID(nil, ...) = %q, want %q", UserID(ctx), "u1")
	}
	if ctx := WithColor(nil, "blue"); ctx == nil || Color(ctx) != "blue" {
		t.Fatalf("WithColor(nil, ...) = %q, want %q", Color(ctx), "blue")
	}
}

func TestWithMetaAndSingleFieldDerivers(t *testing.T) {
	bg := context.Background()
	if m, ok := Lookup(bg); ok || m != (Meta{}) {
		t.Fatalf("Lookup(Background) = (%+v, %v), want (Meta{}, false)", m, ok)
	}

	ctx := WithEnv(bg, "prod")
	ctx = WithCluster(ctx, "cn")
	ctx = WithUserID(ctx, "u1")
	ctx = WithColor(ctx, "blue")

	want := Meta{Env: "prod", Cluster: "cn", UserID: "u1", Color: "blue"}
	got, ok := Lookup(ctx)
	if !ok || got != want {
		t.Fatalf("Lookup = (%+v, %v), want (%+v, true)", got, ok, want)
	}
	if From(ctx) != want {
		t.Fatalf("From = %+v, want %+v", From(ctx), want)
	}
	if Env(ctx) != "prod" || Cluster(ctx) != "cn" || UserID(ctx) != "u1" || Color(ctx) != "blue" {
		t.Fatalf("shortcut getters mismatch: env=%q cluster=%q user=%q color=%q",
			Env(ctx), Cluster(ctx), UserID(ctx), Color(ctx))
	}

	// Mutating local value copy must not affect stored Meta.
	got.UserID = "mutated"
	if UserID(ctx) != "u1" {
		t.Fatalf("mutating returned Meta leaked into ctx: got %q", UserID(ctx))
	}

	// With* preserves raw string without trimming.
	rawCtx := WithEnv(bg, " dev ")
	if Env(rawCtx) != " dev " {
		t.Fatalf("WithEnv trimmed whitespace unexpectedly: got %q", Env(rawCtx))
	}

	// Single-field derive preserves sibling fields and leaves parent untouched.
	child := WithColor(ctx, "green")
	wantChild := Meta{Env: "prod", Cluster: "cn", UserID: "u1", Color: "green"}
	if From(child) != wantChild {
		t.Fatalf("child Meta = %+v, want %+v", From(child), wantChild)
	}
	if From(ctx) != want {
		t.Fatalf("parent Meta mutated by child derive: got %+v, want %+v", From(ctx), want)
	}

	// WithMeta replaces entire Meta (including explicit zero Meta).
	cleared := WithMeta(ctx, Meta{})
	if m, ok := Lookup(cleared); !ok || !m.IsZero() {
		t.Fatalf("Lookup(cleared) = (%+v, %v), want (Meta{}, true)", m, ok)
	}
	if From(cleared) != (Meta{}) {
		t.Fatalf("From(cleared) = %+v, want Meta{}", From(cleared))
	}
	if From(ctx) != want {
		t.Fatalf("parent Meta mutated by WithMeta clear: got %+v, want %+v", From(ctx), want)
	}
}

func TestSurvivesStandardContextWrappers(t *testing.T) {
	type otherKey struct{}

	expected := Meta{Env: "prod", Cluster: "cn", UserID: "u42", Color: "canary"}
	base := WithMeta(context.Background(), expected)
	valCtx := context.WithValue(base, otherKey{}, "keep-me")
	cancelCtx, cancel := context.WithCancel(valCtx)
	timeoutCtx, timeoutCancel := context.WithTimeout(cancelCtx, 5*time.Second)
	defer timeoutCancel()

	got, ok := Lookup(timeoutCtx)
	if !ok || got != expected {
		t.Fatalf("Lookup through wrappers = (%+v, %v), want (%+v, true)", got, ok, expected)
	}
	if From(timeoutCtx) != expected {
		t.Fatalf("From through wrappers = %+v, want %+v", From(timeoutCtx), expected)
	}
	if Env(timeoutCtx) != "prod" || Cluster(timeoutCtx) != "cn" || UserID(timeoutCtx) != "u42" || Color(timeoutCtx) != "canary" {
		t.Fatalf("shortcut getters through wrappers mismatch")
	}
	if v := timeoutCtx.Value(otherKey{}); v != "keep-me" {
		t.Fatalf("otherKey value = %v, want %q", v, "keep-me")
	}

	// Child override inside wrapped chain must not affect outer base.
	inner := WithUserID(timeoutCtx, "u99")
	if UserID(inner) != "u99" || Env(inner) != "prod" {
		t.Fatalf("inner Meta = %+v, want UserID=u99 Env=prod", From(inner))
	}
	if UserID(base) != "u42" {
		t.Fatalf("base UserID mutated: got %q, want %q", UserID(base), "u42")
	}

	// Cancellation signal propagates cleanly through derived contexts.
	cancel()
	select {
	case <-inner.Done():
	case <-time.After(time.Second):
		t.Fatal("cancel signal did not propagate to derived context")
	}
	if err := inner.Err(); err != context.Canceled {
		t.Fatalf("inner.Err() = %v, want context.Canceled", err)
	}
}

func TestConcurrentDeriveAndRead(t *testing.T) {
	parent := WithMeta(context.Background(), Meta{Env: "prod", Cluster: "cn"})
	const workers = 64

	var wg sync.WaitGroup
	wg.Add(workers)
	for i := range workers {
		go func(id int) {
			defer wg.Done()
			uid := fmt.Sprintf("user-%d", id)
			color := fmt.Sprintf("color-%d", id%4)

			child := WithColor(WithUserID(parent, uid), color)
			wantChild := Meta{Env: "prod", Cluster: "cn", UserID: uid, Color: color}
			if got := From(child); got != wantChild {
				t.Errorf("worker %d child Meta = %+v, want %+v", id, got, wantChild)
			}
			if got := From(parent); got != (Meta{Env: "prod", Cluster: "cn"}) {
				t.Errorf("worker %d saw mutated parent Meta = %+v", id, got)
			}
		}(i)
	}
	wg.Wait()
}
