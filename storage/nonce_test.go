package storage_test

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
)

// Finish a competing operation after a snapshot is taken, before it reaches Manager.
type afterTokenRead struct {
	core.Store
	after func()
}

func (s afterTokenRead) GetTokenState(c context.Context, k core.TokenValue) (*core.TokenState, bool, error) {
	st, found, err := s.Store.GetTokenState(c, k)
	if found && err == nil {
		s.after()
	}
	return st, found, err
}

func TestRenewPreservesNonceConsumption(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		for _, mode := range []string{"atomic", "legacy"} {
			t.Run(mode, func(t *testing.T) {
				base := core.NewManager(s)
				subject := core.LoginSubject{LoginID: mode}.Normalize()
				n, err := base.GenerateNonce(ctx, core.WithNonceSubject(subject), core.WithNoncePurpose("login"))
				must(t, err)
				wins := 0
				var wrapped core.Store = afterTokenRead{s, func() {
					got, err := base.ConsumeNonce(ctx, n)
					must(t, err)
					wins++
					if !got.IsConsumed() || got.Subject() != subject || got.Nonce.Purpose != "login" {
						t.Fatal("missing consumed state or binding metadata")
					}
				}}
				want := core.ErrUnsupportedKind
				if mode == "atomic" {
					wrapped = struct {
						core.Store
						core.AtomicStore
					}{wrapped, s.(core.AtomicStore)}
					want = core.ErrTokenInvalid
				}
				if err := core.NewManager(wrapped).Renew(ctx, n, time.Hour); !errors.Is(err, want) {
					t.Errorf("renew=%v, want %v", err, want)
				}
				if _, err := base.ConsumeNonce(ctx, n); err == nil {
					wins++
				} else if !errors.Is(err, core.ErrNonceReplayed) {
					t.Fatal(err)
				}
				states, err := s.FindTokenStates(ctx, subject, core.TokenKindNonce)
				must(t, err)
				if wins != 1 || len(states) != 1 || !states[0].IsConsumed() {
					t.Errorf("wins=%d, states=%v", wins, states)
				}
			})
		}
	})
}
