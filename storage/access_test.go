package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/authnly/storage/memory"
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
	clock := time.Now().UTC()
	runtime := core.Runtime{Now: func() time.Time { return clock }}
	storesWithClock(t, runtime, func(t *testing.T, s core.Store, advance func(time.Duration)) {
		cfg := core.DefaultConfig()
		cfg.AutoRenew = true
		cfg.ActiveTimeout = time.Hour
		other := core.NewManager(s, core.WithRuntime(runtime), core.WithConfig(cfg))
		_, err := other.Login(ctx, "alice", "access")
		must(t, err)
		wrapped := &updateHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeUpdate: func() {
			clock = clock.Add(time.Minute)
			advance(time.Minute)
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

// This third-party Store retains the pointer passed to Save and lends it to
// readers. Returning plaintext must never change the retained credential.
type borrowingStore struct {
	core.Store
	state *core.TokenState
	fail  error
}

func (s *borrowingStore) SaveTokenState(_ context.Context, state *core.TokenState, _ time.Duration) error {
	if s.fail != nil {
		return s.fail
	}
	// A successful write ends the lifetime of the previous loan.
	if s.state != nil && len(s.state.Metadata) != 0 {
		s.state.Metadata[0] = '!'
	}
	s.state = state
	return nil
}

func (s *borrowingStore) GetTokenState(_ context.Context, key core.TokenValue) (*core.TokenState, bool, error) {
	if s.state == nil || s.state.Token != key {
		return nil, false, nil
	}
	return s.state, true, nil
}

func TestBorrowedTokenIsolation(t *testing.T) {
	for _, renew := range []bool{false, true} {
		cfg := core.DefaultConfig()
		cfg.AutoRenew = renew
		cfg.ActiveTimeout = time.Hour
		s := &borrowingStore{Store: memory.NewStore()}
		m := core.NewManager(s, core.WithConfig(cfg))
		login, err := m.Login(ctx, "alice", "  access ", core.WithMetadata([]byte(`{"n":1}`)))
		must(t, err)
		key := s.state.Token
		login.Metadata[0] = 'x'
		login.Token = "changed"
		*login.ExpiresAt = time.Time{}
		for _, token := range []core.TokenValue{"access", " \taccess\n", "\u3000access\u00a0"} {
			state, err := m.GetTokenState(ctx, token)
			must(t, err)
			if state.Token != "access" || s.state.Token != key || string(state.Metadata) != `{"n":1}` || state.ExpiresAt.IsZero() {
				t.Fatal("aliased credential or snapshot")
			}
			state.Metadata[0] = 'x'
			state.Token = "other"
			*state.ExpiresAt = time.Time{}
		}
		// An old Store can omit all three defaults.
		s.state.Kind, s.state.Status, s.state.LoginType = "", "", ""
		auth, err := plugins.Authenticate(ctx, m, " access ")
		must(t, err)
		if auth.Token != "access" || auth.LoginType != "login" || auth.Kind != core.TokenKindAccess {
			t.Fatalf("legacy state: %+v", auth)
		}
		auth.Metadata[0] = 'x'
		*auth.ExpiresAt = time.Time{}
		if s.state.Token != key || string(s.state.Metadata) != `{"n":1}` || s.state.ExpiresAt.IsZero() {
			t.Fatal("authentication leaked borrowed data")
		}
		if _, err := m.GetTokenState(ctx, " \t "); !errors.Is(err, core.ErrEmptyToken) {
			t.Fatal(err)
		}
	}
}

func TestFailedRenewDoesNotMutateBorrowedState(t *testing.T) {
	now := time.Now().UTC()
	clock := core.WithRuntime(core.Runtime{Now: func() time.Time { return now }})
	cfg := core.DefaultConfig()
	cfg.Timeout = time.Minute
	cfg.ActiveTimeout = time.Hour
	cfg.AutoRenew = true
	s := &borrowingStore{Store: memory.NewStore()}
	m := core.NewManager(s, clock, core.WithConfig(cfg))
	login, err := m.Login(ctx, "alice", "a")
	must(t, err)
	s.state.Kind, s.state.Status, s.state.LoginType = "", "", ""
	s.fail = errors.New("write failed")
	now = now.Add(time.Second)
	if _, err := plugins.Authenticate(ctx, m, "a"); !errors.Is(err, s.fail) {
		t.Fatalf("auth: %v", err)
	}
	if m.IsValid(ctx, "a") {
		t.Fatal("IsValid ignored auto-renewal failure")
	}
	if !s.state.LastActiveAt.Equal(login.LastActiveAt) || !s.state.ExpiresAt.Equal(*login.ExpiresAt) || s.state.Kind != "" || s.state.Status != "" || s.state.LoginType != "" {
		t.Error("failed renewal mutated borrowed state")
	}
	now = login.ExpiresAt.Add(time.Minute)
	if _, err := plugins.Authenticate(ctx, core.NewManager(s, clock), "a"); !errors.Is(err, core.ErrTokenNotFound) {
		t.Fatalf("auth after initial expiry: %v", err)
	}
}

func TestStoreDeadlineCapsManagerClock(t *testing.T) {
	now := time.Now().UTC()
	storesWithClock(t, core.Runtime{Now: func() time.Time { return now }}, func(t *testing.T, s core.Store, _ func(time.Duration)) {
		cfg := core.DefaultConfig()
		cfg.Timeout = time.Hour
		m := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(core.Runtime{Now: func() time.Time { return now.Add(time.Minute) }}))
		_, err := m.Login(ctx, "alice", "access")
		must(t, err)
		auth, err := plugins.Authenticate(ctx, m, "access")
		must(t, err)
		if auth.ExpiresAt == nil || !auth.ExpiresAt.Equal(now.Add(time.Hour)) {
			t.Fatal("later manager clock hid the store deadline")
		}
	})
}

func TestRenewListenerCanReplaceBorrowedSnapshot(t *testing.T) {
	for _, auth := range []bool{false, true} {
		s := &borrowingStore{Store: memory.NewStore()}
		bus := core.NewEventBus()
		cfg := core.DefaultConfig()
		cfg.AutoRenew = true
		m := core.NewManager(s, core.WithConfig(cfg), core.WithEventBus(bus))
		login, err := m.Login(ctx, "alice", "a", core.WithMetadata([]byte(`{"n":1}`)))
		must(t, err)
		called := false
		bus.Register(core.ListenerFunc(func(ctx context.Context, e core.Event) error {
			if e.Type == core.EventRenewTimeout && !called {
				called = true
				must(t, m.Renew(ctx, "a", time.Hour))
			}
			return nil
		}))
		var got []byte
		if auth {
			a, err := plugins.Authenticate(ctx, m, "a")
			must(t, err)
			got = a.Metadata
		} else {
			state, err := m.GetTokenState(ctx, "a")
			must(t, err)
			got = state.Metadata
		}
		if !called || string(got) != string(login.Metadata) {
			t.Errorf("auth=%t called=%t metadata=%q", auth, called, got)
		}
	}
}
