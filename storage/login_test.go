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
