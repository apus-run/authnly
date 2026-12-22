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
