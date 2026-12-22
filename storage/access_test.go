package storage_test

import (
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
)

func TestExpiryAndSnapshotBoundaries(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := core.Runtime{Now: func() time.Time { return now }}
	storesWithClock(t, clock, func(t *testing.T, s core.Store, _ func(time.Duration)) {
		m := core.NewManager(s, core.WithRuntime(clock))
		pair, err := m.LoginWithRefresh(ctx, "alice", "a", "r", core.WithMetadata([]byte(`{"n":1}`)))
		must(t, err)
		n, err := m.GenerateNonce(ctx)
		must(t, err)
		for _, v := range []core.TokenValue{"r", n} {
			if !m.IsValid(ctx, v) {
				t.Error("live state not found")
			}
			if _, err = plugins.Authenticate(ctx, m, v); err == nil {
				t.Error("non-access accepted")
			}
		}
		expiry := *pair.TokenState.ExpiresAt
		auth, err := plugins.Authenticate(ctx, m, "a")
		must(t, err)
		auth.Metadata[0] = 'x'
		*auth.ExpiresAt = time.Time{}
		auth.Token = "other"
		current, err := m.GetTokenState(ctx, "a")
		must(t, err)
		if current.Token != "a" || string(current.Metadata) != `{"n":1}` || !current.ExpiresAt.Equal(expiry) {
			t.Fatal("caller mutated stored snapshot")
		}
		states, err := s.FindTokenStates(ctx, current.Subject(), core.TokenKindAccess)
		must(t, err)
		if len(states) != 1 {
			t.Fatal("access missing")
		}
		before := states[0]
		now = expiry.Add(-time.Nanosecond)
		_, err = plugins.Authenticate(ctx, m, "a")
		must(t, err)
		now = expiry
		next := before.Clone()
		next.ExpiresAt = nil
		ok, err := s.(core.AtomicStore).CompareAndSwapTokenState(ctx, before, next, time.Hour)
		must(t, err)
		if ok || m.IsValid(ctx, "a") {
			t.Fatal("expired snapshot renewed")
		}
		if _, err = plugins.Authenticate(ctx, m, "a"); err == nil {
			t.Fatal("accepted at expiry")
		}
		must(t, s.SaveTokenState(ctx, next, 0))
		_, err = plugins.Authenticate(ctx, m, "a")
		must(t, err)
		next.ExpiresAt = &time.Time{}
		must(t, s.SaveTokenState(ctx, next, 0))
		if _, err = plugins.Authenticate(ctx, m, "a"); err == nil {
			t.Fatal("accepted non-nil zero expiry")
		}
	})
}

func TestConcurrentAutoRenewReadsCurrentAccess(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		clock := time.Now().UTC()
		runtime := core.Runtime{Now: func() time.Time { return clock }}
		cfg := core.DefaultConfig()
		cfg.AutoRenew = true
		cfg.ActiveTimeout = time.Hour
		other := core.NewManager(s, core.WithRuntime(runtime), core.WithConfig(cfg))
		_, err := other.Login(ctx, "alice", "access")
		must(t, err)
		wrapped := &updateHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeUpdate: func() {
			clock = clock.Add(time.Minute)
			_, err := plugins.Authenticate(ctx, other, "access")
			must(t, err)
		}}
		m := core.NewManager(wrapped, core.WithRuntime(runtime), core.WithConfig(cfg))
		auth, err := plugins.Authenticate(ctx, m, "access")
		must(t, err)
		if auth.LoginID != "alice" || !auth.ExpiresAt.Equal(clock.Add(time.Hour)) {
			t.Fatal("stale access")
		}
	})
}

func TestAutoRenewDoesNotFollowReassignedKey(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		base := core.NewManager(s)
		_, err := base.Login(ctx, "alice", "a")
		must(t, err)
		cfg := core.DefaultConfig()
		cfg.AutoRenew = true
		w := &updateHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeUpdate: func() {
			_, err := base.Login(ctx, "bob", "a")
			must(t, err)
		}}
		if _, err = plugins.Authenticate(ctx, core.NewManager(w, core.WithConfig(cfg)), "a"); err == nil {
			t.Fatal("followed another login")
		}
		auth, err := plugins.Authenticate(ctx, base, "a")
		must(t, err)
		if auth.LoginID != "bob" {
			t.Fatal("overwrote another login")
		}
		must(t, base.Logout(ctx, "a"))
		if _, err = plugins.Authenticate(ctx, base, "a"); err == nil {
			t.Fatal("accepted after logout")
		}
	})
}
