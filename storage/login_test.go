package storage_test

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/authnly/storage/memory"
)

type sessionFailure struct {
	core.Store
	op   string
	fail func() error
}

func (s sessionFailure) GetSession(ctx context.Context, subject core.LoginSubject) (*core.Session, bool, error) {
	if s.op == "read" {
		return nil, false, s.fail()
	}
	return s.Store.GetSession(ctx, subject)
}

func (s sessionFailure) SaveSession(context.Context, *core.Session, time.Duration) error {
	return s.fail()
}

type ensureFailure struct {
	core.Store
	core.AtomicStore
	fail func() error
}

func (s ensureFailure) EnsureSession(context.Context, core.LoginSubject, time.Duration) error {
	return s.fail()
}

func TestLoginSessionFailure(t *testing.T) {
	for _, op := range []string{"read", "write", "ensure"} {
		t.Run(op, func(t *testing.T) {
			s := memory.NewStore()
			base := core.NewManager(s)
			_, err := base.Login(ctx, "alice", "previous")
			must(t, err)
			injected := errors.New("session unavailable")
			fail := func() error {
				_, err := base.Login(ctx, "bob", "other")
				must(t, err)
				return injected
			}
			var wrapped core.Store = sessionFailure{s, op, fail}
			if op == "ensure" {
				wrapped = ensureFailure{s, s, fail}
			}
			bus := core.NewEventBus()
			bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
				if e.Type == core.EventLogin {
					t.Error("unexpected login event")
				}
				return nil
			}))
			cfg := core.DefaultConfig()
			cfg.RequireNonce = true
			cfg.Concurrent = false
			m := core.NewManager(wrapped, core.WithConfig(cfg), core.WithEventBus(bus))
			for _, token := range []core.TokenValue{"new", "other"} {
				n, err := m.GenerateNonce(ctx)
				must(t, err)
				if _, err = m.Login(ctx, "alice", token, core.WithNonce(n)); !errors.Is(err, injected) {
					t.Fatalf("login: %v", err)
				}
				if _, err = m.ConsumeNonce(ctx, n); !errors.Is(err, core.ErrNonceReplayed) {
					t.Fatalf("nonce: %v", err)
				}
				if _, err = plugins.Authenticate(ctx, base, "new"); err == nil {
					t.Error("failed login issued access")
				}
				if !base.IsValid(ctx, "previous") {
					t.Error("old access removed")
				}
				if auth, err := plugins.Authenticate(ctx, base, "other"); err != nil || auth.LoginID != "bob" {
					t.Error("concurrent login lost")
				}
			}
		})
	}
}

// A Store may omit defaults and persist timestamps at lower precision.
type compactStore struct {
	*memory.Store
	truncate    bool
	failRefresh error
	onFailure   func()
}

func (s compactStore) SaveTokenState(c context.Context, st *core.TokenState, ttl time.Duration) error {
	if st.Kind == core.TokenKindRefresh && s.failRefresh != nil {
		if s.onFailure != nil {
			s.onFailure()
		}
		return s.failRefresh
	}
	if s.truncate {
		st = st.Clone()
		st.CreatedAt = st.CreatedAt.Truncate(time.Millisecond)
		st.LastActiveAt = st.LastActiveAt.Truncate(time.Millisecond)
	}
	return s.Store.SaveTokenState(c, st, ttl)
}

func (s compactStore) GetTokenState(c context.Context, key core.TokenValue) (*core.TokenState, bool, error) {
	st, found, err := s.Store.GetTokenState(c, key)
	if !s.truncate && found && st.Kind == core.TokenKindAccess && st.LoginType == core.DefaultLoginType {
		st.Kind, st.LoginType = "", ""
		if st.Status == core.TokenStatusActive {
			st.Status = ""
		}
	}
	return st, found, err
}

func TestPairedIssuanceUsesPersistedSnapshots(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		for _, truncate := range []bool{false, true} {
			t.Run(fmt.Sprintf("legacy=%t/truncate=%t", legacy, truncate), func(t *testing.T) {
				now := time.Now().UTC().Truncate(time.Millisecond).Add(42)
				clock := core.Runtime{Now: func() time.Time { return now }}
				s := &compactStore{Store: memory.NewStore(memory.WithRuntime(clock)), truncate: truncate}
				var store core.Store = s
				if legacy {
					store = legacyWrapper{s}
				}
				m := core.NewManager(store, core.WithRuntime(clock))
				s.failRefresh = errors.New("refresh write failed")
				s.onFailure = func() {
					if err := m.MarkOnline(ctx, "a", core.OnlineInfo{}); err == nil {
						t.Error("uncommitted access was already active")
					}
				}
				_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
				if !errors.Is(err, s.failRefresh) || m.IsValid(ctx, "a") {
					t.Errorf("failed issue: %v, access valid=%t", err, m.IsValid(ctx, "a"))
				}

				listed, err := m.ListTokenStates(ctx, "alice")
				must(t, err)
				if len(listed) != 0 {
					t.Error("failed issuance leaked a pending access")
				}
				s.onFailure = func() {
					now = now.Add(time.Second)
					_, err := m.Login(ctx, "alice", "other")
					must(t, err)
				}
				_, err = m.LoginWithRefresh(ctx, "alice", "other", "failed")
				if !errors.Is(err, s.failRefresh) || !m.IsValid(ctx, "other") {
					t.Fatal("compensation removed a later issuance")
				}

				s.failRefresh = nil
				_, err = m.LoginWithRefresh(ctx, "alice", "b", "r1")
				must(t, err)
				_, err = m.Refresh(ctx, "r1", "c", core.WithNextRefreshToken("r2"))
				must(t, err)
				if !m.IsValid(ctx, "c") || !m.IsValid(ctx, "r2") || m.IsValid(ctx, "r1") {
					t.Fatal("rotation lost its successor")
				}
			})
		}
	}
}

func TestRenewWithOmittedDefaults(t *testing.T) {
	now := time.Now().UTC()
	clock := core.Runtime{Now: func() time.Time { return now }}
	s := &compactStore{Store: memory.NewStore(memory.WithRuntime(clock))}
	cfg := core.DefaultConfig()
	cfg.Timeout = time.Minute
	cfg.AutoRenew = true
	cfg.ActiveTimeout = time.Hour
	m := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(clock))
	_, err := m.Login(ctx, "alice", "a")
	must(t, err)
	_, err = plugins.Authenticate(ctx, m, "a")
	must(t, err)
	now = now.Add(2 * time.Minute)
	if !core.NewManager(s, core.WithRuntime(clock)).IsValid(ctx, "a") {
		t.Fatal("CAS conflict masked failed renewal")
	}
}

// Run another login between the access write and the refresh write, or
// reject the new access before any replacement should have taken effect.
type loginWriteHook struct {
	core.Store
	core.AtomicStore
	before func(core.TokenKind) error
}

func (s loginWriteHook) SaveTokenState(c context.Context, st *core.TokenState, ttl time.Duration) error {
	if err := s.before(st.Kind); err != nil {
		return err
	}
	return s.Store.SaveTokenState(c, st, ttl)
}

func TestSingleSessionLateRefresh(t *testing.T) {
	for _, linked := range []bool{true, false} {
		t.Run(fmt.Sprint("linked=", linked), func(t *testing.T) {
			stores(t, func(t *testing.T, s core.Store) {
				cfg := core.DefaultConfig()
				cfg.Concurrent = false
				cfg.Refresh.RevokeRefreshOnLogout = linked
				m := core.NewManager(s, core.WithConfig(cfg))
				w := loginWriteHook{s, s.(core.AtomicStore), func(kind core.TokenKind) error {
					if kind == core.TokenKindRefresh {
						_, err := m.LoginWithRefresh(ctx, "alice", "b", "s")
						return err
					}
					return nil
				}}
				_, err := core.NewManager(w, core.WithConfig(cfg)).LoginWithRefresh(ctx, "alice", "a", "r")
				must(t, err)
				if m.IsValid(ctx, "a") || !m.IsValid(ctx, "b") || !m.IsValid(ctx, "s") {
					t.Fatal("wrong winning pair")
				}
				_, err = m.Refresh(ctx, "r", "late", core.WithNextRefreshToken("later"))
				if linked {
					if err == nil || m.IsValid(ctx, "r") || m.IsValid(ctx, "late") || !m.IsValid(ctx, "b") {
						t.Fatal("late refresh displaced the winner")
					}
				} else {
					must(t, err)
				}
			})
		})
	}
}

func TestSingleSessionFailedReplacement(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		cfg := core.DefaultConfig()
		cfg.Concurrent = false
		injected := errors.New("write refused")
		fail := true
		w := loginWriteHook{s, s.(core.AtomicStore), func(kind core.TokenKind) error {
			if fail && kind == core.TokenKindAccess {
				return injected
			}
			return nil
		}}
		bus := core.NewEventBus()
		var events []core.EventType
		bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
			events = append(events, e.Type)
			return nil
		}))
		m := core.NewManager(w, core.WithConfig(cfg), core.WithEventBus(bus))
		_, err := core.NewManager(s, core.WithConfig(cfg), core.WithEventBus(bus)).LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		if len(events) != 2 || events[0] != core.EventLogin || events[1] != core.EventRefreshIssued {
			t.Errorf("first login: %v", events)
		}
		events = nil
		_, err = m.Login(ctx, "alice", "b")
		if !errors.Is(err, injected) || len(events) != 0 || !m.IsValid(ctx, "a") || !m.IsValid(ctx, "r") || m.IsValid(ctx, "b") {
			t.Errorf("failed write changed the old pair or emitted events: %v %v", err, events)
		}
		// Cancellation after revoking R cannot undo that step. Both new
		// credentials must be rolled back despite the canceled context.
		request, cancel := context.WithCancel(ctx)
		defer cancel()
		refuse := &refreshDeleteFailure{s, s.(core.AtomicStore), func() error { cancel(); return request.Err() }}
		_, err = core.NewManager(refuse, core.WithConfig(cfg), core.WithEventBus(bus)).LoginWithRefresh(request, "alice", "d", "t")
		if !errors.Is(err, context.Canceled) || len(events) != 0 || !m.IsValid(ctx, "a") || m.IsValid(ctx, "r") || m.IsValid(ctx, "d") || m.IsValid(ctx, "t") {
			t.Fatalf("cleanup cancellation: %v %v", err, events)
		}
		fail = false
		_, err = m.Login(ctx, "alice", "c")
		must(t, err)
		if len(events) != 2 || events[0] != core.EventReplaced || events[1] != core.EventLogin || m.IsValid(ctx, "a") || m.IsValid(ctx, "r") || !m.IsValid(ctx, "c") {
			t.Fatalf("replacement: %v", events)
		}
	})
}

func TestSingleSessionRoundedRollback(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Millisecond).Add(42)
	clock := core.Runtime{Now: func() time.Time { return now }}
	s := compactStore{Store: memory.NewStore(memory.WithRuntime(clock)), truncate: true}
	cfg := core.DefaultConfig()
	cfg.Concurrent = false
	base := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(clock))
	_, err := base.LoginWithRefresh(ctx, "alice", "a", "r")
	must(t, err)
	now = now.Add(time.Second)
	fail := errors.New("cannot remove refresh")
	w := &refreshDeleteFailure{s, s, func() error { return fail }}
	_, err = core.NewManager(w, core.WithConfig(cfg), core.WithRuntime(clock)).Login(ctx, "alice", "b")
	if !errors.Is(err, fail) || !base.IsValid(ctx, "a") || base.IsValid(ctx, "b") {
		t.Fatalf("failed login left a second access: %v", err)
	}
}

// A competing non-rotating refresh may rebind the key after enumeration.
type afterListing struct {
	core.Store
	core.AtomicStore
	after func()
}

func (s afterListing) FindTokenStates(c context.Context, subject core.LoginSubject, kinds ...core.TokenKind) ([]*core.TokenState, error) {
	states, err := s.Store.FindTokenStates(c, subject, kinds...)
	if core.MatchKind(core.TokenKindRefresh, kinds...) {
		s.after()
	}
	return states, err
}

func TestSingleSessionReboundRefresh(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		cfg := core.DefaultConfig()
		cfg.Concurrent = false
		cfg.Refresh.RotateRefreshToken = false
		base := core.NewManager(s, core.WithConfig(cfg))
		_, err := base.LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		w := afterListing{s, s.(core.AtomicStore), func() {
			_, err := base.Refresh(ctx, "r", "c")
			must(t, err)
		}}
		_, err = core.NewManager(w, core.WithConfig(cfg)).Login(ctx, "alice", "b")
		if err != nil && !errors.Is(err, core.ErrTokenInvalid) {
			t.Fatal(err)
		}
		if !base.IsValid(ctx, "c") || !base.IsValid(ctx, "r") || base.IsValid(ctx, "b") {
			t.Fatal("stale deletion removed the winning refresh")
		}
	})
}

type failSecondDelete struct {
	core.Store
	core.AtomicStore
	calls int
}

func (s *failSecondDelete) DeleteTokenState(c context.Context, key core.TokenValue) error {
	s.calls++
	if s.calls == 2 {
		return context.Canceled
	}
	return s.Store.DeleteTokenState(c, key)
}

func TestSingleSessionPartialReplacement(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		base := core.NewManager(s)
		for _, v := range []core.TokenValue{"old1", "old2"} {
			_, err := base.Login(ctx, "alice", v)
			must(t, err)
		}
		cfg := core.DefaultConfig()
		cfg.Concurrent = false
		bus := core.NewEventBus()
		var events []core.EventType
		bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
			events = append(events, e.Type)
			return nil
		}))
		m := core.NewManager(&failSecondDelete{Store: s, AtomicStore: s.(core.AtomicStore)}, core.WithConfig(cfg), core.WithEventBus(bus))
		_, err := m.Login(ctx, "alice", "new")
		if !errors.Is(err, context.Canceled) || len(events) != 1 || events[0] != core.EventReplaced {
			t.Fatalf("partial replacement: %v %v", err, events)
		}
		if base.IsValid(ctx, "new") || base.IsValid(ctx, "old1") == base.IsValid(ctx, "old2") {
			t.Fatal("expected one original login to survive")
		}
	})
}
