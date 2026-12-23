package storage_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	redisstore "github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/rdb"
)

// Pause a refresh after its claim while a different manager completes logout.
type claimHook struct {
	core.Store
	core.AtomicStore
	after func()
}

func (s claimHook) ConsumeTokenStateOfKind(c context.Context, token core.TokenValue, kind core.TokenKind) (*core.TokenState, bool, error) {
	st, ok, err := s.AtomicStore.ConsumeTokenStateOfKind(c, token, kind)
	if ok && err == nil {
		s.after()
	}
	return st, ok, err
}

func (s claimHook) ConsumeTokenState(c context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	return s.ConsumeTokenStateOfKind(c, token, core.TokenKindRefresh)
}

// Insert one complete peer operation at a Store boundary, without sleeps.
type pairSteps struct {
	claimHook
	step func(string)
}

func (s pairSteps) SaveTokenState(c context.Context, st *core.TokenState, ttl time.Duration) error {
	err := s.Store.SaveTokenState(c, st, ttl)
	if err == nil && st.Kind == core.TokenKindAccess {
		s.step("staged")
	}
	return err
}

func (s pairSteps) CompareAndSwapTokenState(c context.Context, old, next *core.TokenState, ttl time.Duration) (bool, error) {
	if !old.IsConsumed() || next.Status != core.TokenStatusActive {
		return s.AtomicStore.CompareAndSwapTokenState(c, old, next, ttl)
	}
	if next.Kind == core.TokenKindRefresh {
		s.step("before-commit")
	}
	ok, err := s.AtomicStore.CompareAndSwapTokenState(c, old, next, ttl)
	if ok && err == nil {
		if next.Kind == core.TokenKindAccess {
			s.step("activated")
		} else {
			s.step("committed")
		}
	}
	return ok, err
}

// A backend error must never count as evidence of revocation.
func checkAccess(t *testing.T, m *core.Manager, token core.TokenValue, live bool) {
	t.Helper()
	_, err := plugins.Authenticate(ctx, m, token)
	if (err == nil) != live || err != nil && !errors.Is(err, core.ErrTokenNotFound) && !errors.Is(err, core.ErrTokenInvalid) {
		t.Fatalf("%s want live=%t, got %v", token, live, err)
	}
}

// Redeeming a live refresh changes its chain. Check the original access first.
func checkRefresh(t *testing.T, m *core.Manager, token core.TokenValue, live bool, loginType string) {
	t.Helper()
	access := token + "-probe-a"
	_, err := m.Refresh(ctx, token, access, core.WithNextRefreshToken(token+"-probe-r"))
	if !live {
		if !errors.Is(err, core.ErrRefreshTokenNotFound) && !errors.Is(err, core.ErrRefreshTokenRevoked) {
			t.Fatalf("refresh %s should be unusable, got %v", token, err)
		}
		return
	}
	must(t, err)
	auth, err := plugins.Authenticate(ctx, m, access)
	must(t, err)
	if auth.LoginID != "alice" || auth.LoginType != loginType {
		t.Fatalf("refresh %s issued for %s/%s", token, auth.LoginType, auth.LoginID)
	}
}

func TestLogoutAndRefresh(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		for _, revoke := range []bool{true, false} {
			for _, phase := range []string{"legacy-claim", "claimed", "staged", "before-commit", "committed", "activated"} {
				t.Run(fmt.Sprintf("rotate=%t/revoke=%t/%s", rotate, revoke, phase), func(t *testing.T) {
					cfg := core.DefaultConfig()
					cfg.Refresh.RotateRefreshToken = rotate
					cfg.Refresh.RevokeRefreshOnLogout = revoke
					twoClients(t, func(t *testing.T, s, other core.Store) {
						peer := core.NewManager(other, core.WithConfig(cfg))
						_, err := peer.LoginWithRefresh(ctx, "alice", "a", "r")
						must(t, err)
						_, err = peer.LoginWithRefresh(ctx, "alice", "staff", "staff-r", core.WithLoginType("staff"))
						must(t, err)
						loggedOut := false
						step := func(at string) {
							// A failed reusable commit can also attempt a restore CAS.
							if !loggedOut && (at == phase || phase == "legacy-claim" && at == "claimed") {
								loggedOut = true
								must(t, peer.LogoutByLoginID(ctx, "alice"))
							}
						}
						h := claimHook{s, s.(core.AtomicStore), func() { step("claimed") }}
						var wrapped core.Store = pairSteps{h, step}
						if phase == "legacy-claim" {
							wrapped = legacyWrapper{wrapped}
						}
						m := core.NewManager(wrapped, core.WithConfig(cfg))
						_, err = m.Refresh(ctx, "r", "new", core.WithNextRefreshToken("next"))
						early := phase == "claimed" || phase == "legacy-claim"
						success := phase == "activated" || early && !revoke
						checkAccess(t, peer, "a", false)
						checkAccess(t, peer, "new", early && !revoke)
						checkAccess(t, peer, "staff", true)
						checkRefresh(t, peer, "r", !rotate && !revoke, core.DefaultLoginType)
						checkRefresh(t, peer, "next", rotate && !revoke && success, core.DefaultLoginType)
						checkRefresh(t, peer, "staff-r", true, "staff")
						if !loggedOut || (err == nil) != success {
							t.Fatalf("logout=%t, refresh success=%t, err=%v", loggedOut, success, err)
						}
					})
				})
			}
		}
	}
}

type accessHook struct {
	claimHook
	beforeWrite func(*core.TokenState)
}

func (s accessHook) CompareAndSwapTokenState(c context.Context, before, after *core.TokenState, ttl time.Duration) (bool, error) {
	if after.Kind == core.TokenKindAccess {
		s.beforeWrite(after)
	}
	return s.AtomicStore.CompareAndSwapTokenState(c, before, after, ttl)
}

// An update between the failed refresh's read and its compensating CAS
// used to keep a derived access alive after a successful subject logout.
func TestLogoutDuringRefreshCannotLeaveActiveAccess(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		t.Run(fmt.Sprintf("rotate=%t", rotate), func(t *testing.T) {
			stores(t, func(t *testing.T, s core.Store) {
				cfg := core.DefaultConfig()
				cfg.Refresh.RotateRefreshToken = rotate
				base := core.NewManager(s, core.WithConfig(cfg))
				_, err := base.LoginWithRefresh(ctx, "alice", "a", "r")
				must(t, err)
				hook := claimHook{s, s.(core.AtomicStore), func() { must(t, base.LogoutByLoginID(ctx, "alice")) }}
				wrapped := accessHook{hook, func(after *core.TokenState) {
					if !after.IsRevoked() {
						return
					}
					if _, err := plugins.Authenticate(ctx, base, "new"); err == nil {
						must(t, base.MarkOnline(ctx, "new", core.OnlineInfo{ConnectionID: "other"}))
					}
				}}
				_, err = core.NewManager(wrapped, core.WithConfig(cfg)).Refresh(ctx, "r", "new", core.WithNextRefreshToken("next"))
				if err == nil {
					t.Fatal("refresh succeeded after logout")
				}
				if _, err := plugins.Authenticate(ctx, base, "new"); err == nil {
					t.Fatal("derived access survived logout")
				}
				if base.IsValid(ctx, "r") || base.IsValid(ctx, "next") {
					t.Fatal("refresh survived logout")
				}
			})
		})
	}
}

func TestReissueBeforeAccessActivation(t *testing.T) {
	for _, rotate := range []bool{false, true} {
		for _, logout := range []bool{false, true} {
			t.Run(fmt.Sprintf("rotate=%t/logout=%t", rotate, logout), func(t *testing.T) {
				stores(t, func(t *testing.T, s core.Store) {
					cfg := core.DefaultConfig()
					cfg.Refresh.RotateRefreshToken = rotate
					base := core.NewManager(s, core.WithConfig(cfg))
					_, err := base.LoginWithRefresh(ctx, "alice", "a", "r")
					must(t, err)
					wrapped := accessHook{claimHook{s, s.(core.AtomicStore), func() {}}, func(after *core.TokenState) {
						if after.Status != core.TokenStatusActive {
							return
						}
						if base.IsValid(ctx, "new") {
							t.Fatal("access active before commit")
						}
						if logout {
							must(t, base.LogoutByLoginID(ctx, "alice"))
						}
						_, err := base.Login(ctx, "bob", "new")
						must(t, err)
					}}
					bus := core.NewEventBus()
					bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
						if e.Type == core.EventLogin || e.Type == core.EventRefresh {
							t.Error("published failed issuance")
						}
						return nil
					}))
					_, err = core.NewManager(wrapped, core.WithConfig(cfg), core.WithEventBus(bus)).Refresh(ctx, "r", "new", core.WithNextRefreshToken("next"))
					if err == nil || base.IsValid(ctx, "next") {
						t.Fatal("lost race during activation")
					}
					if !logout && !rotate {
						_, err = base.Refresh(ctx, "r", "retry")
						must(t, err)
					}
					auth, err := plugins.Authenticate(ctx, base, "new")
					must(t, err)
					if auth.LoginID != "bob" {
						t.Fatal("overwrote concurrent login")
					}
				})
			})
		}
	}
}

// Pause the earlier login after reading prior access, before saving its own.
type replacementBarrier struct {
	core.Store
	core.AtomicStore
	ready, resume chan struct{}
}

func (s replacementBarrier) FindTokenStates(c context.Context, subject core.LoginSubject, kinds ...core.TokenKind) ([]*core.TokenState, error) {
	states, err := s.Store.FindTokenStates(c, subject, kinds...)
	if len(kinds) == 1 && kinds[0] == core.TokenKindAccess {
		close(s.ready)
		<-s.resume
	}
	return states, err
}

func TestSingleSessionPendingPairCannotDisplaceLogin(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		cfg := core.DefaultConfig()
		cfg.Concurrent = false
		earlier := replacementBarrier{s, s.(core.AtomicStore), make(chan struct{}), make(chan struct{})}
		done := make(chan error, 1)
		resume := sync.OnceFunc(func() { close(earlier.resume) })
		defer resume()
		go func() {
			_, err := core.NewManager(earlier, core.WithConfig(cfg)).Login(ctx, "alice", "plain")
			done <- err
		}()
		select {
		case <-earlier.ready:
		case err := <-done:
			t.Fatalf("login skipped replacement: %v", err)
		case <-time.After(5 * time.Second):
			t.Fatal("login did not reach replacement")
		}
		wrapped := &updateHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeUpdate: func() {
			resume()
			must(t, <-done)
			// Replacement now preserves pending pairs. Force the same lost
			// refresh write with an explicit revocation before its CAS.
			must(t, core.NewManager(s).RevokeRefreshByLoginID(ctx, "alice"))
		}}
		m := core.NewManager(wrapped, core.WithConfig(cfg))
		_, err := m.LoginWithRefresh(ctx, "alice", "pair", "refresh")
		if err == nil || !m.IsValid(ctx, "plain") || m.IsValid(ctx, "pair") || m.IsValid(ctx, "refresh") {
			t.Fatal("an uncommitted pair displaced the successful login")
		}
	})
}

// All logins finish their pre-write work before any credential is visible.
type loginBarrier struct {
	core.Store
	core.AtomicStore
	ready chan struct{}
	start chan struct{}
}

func (s loginBarrier) SaveTokenState(c context.Context, st *core.TokenState, ttl time.Duration) error {
	s.ready <- struct{}{}
	<-s.start
	return s.Store.SaveTokenState(c, st, ttl)
}

func TestSingleSessionConcurrentLogins(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		cfg := core.DefaultConfig()
		cfg.Concurrent = false
		now := time.Now().UTC()
		clock := core.Runtime{Now: func() time.Time { return now }}
		m := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(clock))
		_, err := m.Login(ctx, "alice", "staff", core.WithLoginType("staff"))
		must(t, err)
		const count = 8
		barrier := loginBarrier{s, s.(core.AtomicStore), make(chan struct{}, count), make(chan struct{})}
		var wg sync.WaitGroup
		for i := range count {
			wg.Go(func() {
				other := core.NewManager(barrier, core.WithConfig(cfg), core.WithRuntime(clock))
				if _, err := other.Login(ctx, "alice", core.TokenValue(fmt.Sprintf("a%d", i))); err != nil {
					t.Error(err)
				}
			})
		}
		timeout := time.After(5 * time.Second)
		for range count {
			select {
			case <-barrier.ready:
			case <-timeout:
				close(barrier.start)
				wg.Wait()
				t.Fatal("login did not reach save")
			}
		}
		close(barrier.start)
		wg.Wait()
		valid := 0
		for i := range count {
			if m.IsValid(ctx, core.TokenValue(fmt.Sprintf("a%d", i))) {
				valid++
			}
		}
		if valid != 1 || !m.IsValid(ctx, "staff") {
			t.Fatalf("got %d valid logins or changed unrelated subject", valid)
		}
		_, err = m.Login(ctx, "alice", "last")
		must(t, err)
		states, err := m.ListTokenStates(ctx, "alice")
		must(t, err)
		if len(states) != 1 || !m.IsValid(ctx, "last") {
			t.Fatal("later login did not replace the winner on a frozen clock")
		}
	})
}

func TestRotationPreservesMetadata(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		m := core.NewManager(s)
		_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		_, err = m.Refresh(ctx, "r", "a2", core.WithNextRefreshToken("r2"), core.WithRefreshMetadata([]byte(`{ "n": "<" }`)))
		must(t, err)
		next, err := m.GetTokenState(ctx, "r2")
		must(t, err)
		var metadata map[string]string
		must(t, json.Unmarshal(next.Metadata, &metadata))
		if metadata["n"] != "<" || m.IsValid(ctx, "r") || !m.IsValid(ctx, "a2") {
			t.Fatal("incorrect rotation")
		}
	})
}

func TestDeviceLogoutAndSharedSessionTTL(t *testing.T) {
	for _, revoke := range []bool{true, false} {
		t.Run(fmt.Sprintf("revoke=%t", revoke), func(t *testing.T) {
			now := time.Now().UTC().Truncate(time.Second)
			clock := core.Runtime{Now: func() time.Time { return now }}
			storesWithClock(t, clock, func(t *testing.T, s core.Store, advance func(time.Duration)) {
				cfg := core.DefaultConfig()
				cfg.Refresh.RevokeRefreshOnLogout = revoke
				m := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(clock))
				for _, d := range []core.TokenValue{"phone", "desktop", "tablet"} {
					_, err := m.LoginWithRefresh(ctx, "alice", d, d+"-r", core.WithDevice(string(d)))
					must(t, err)
				}
				must(t, m.LogoutByDevice(ctx, "alice", "phone"))
				if m.IsValid(ctx, "phone") || m.IsValid(ctx, "phone-r") == revoke || !m.IsValid(ctx, "desktop-r") {
					t.Fatal("wrong device or refresh scope")
				}
				must(t, m.Renew(ctx, "tablet", time.Minute))
				now = now.Add(time.Minute)
				advance(time.Minute)
				if _, err := m.GetSession(ctx, "alice"); !errors.Is(err, core.ErrSessionNotFound) {
					t.Fatalf("shared session after shorter renewal: %v", err)
				}
				must(t, m.LogoutByDevice(ctx, "alice", "tablet"))
				if m.IsValid(ctx, "tablet") || !m.IsValid(ctx, "tablet-r") || !m.IsValid(ctx, "desktop") {
					t.Fatal("expired access must not imply device-wide refresh lookup")
				}
			})
		})
	}
}

func TestRotationFailureConsumesClaim(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		m := core.NewManager(s)
		_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		fail := errors.New("delete failed")
		w := &refreshDeleteFailure{s, s.(core.AtomicStore), func() error { return fail }}
		_, err = core.NewManager(w).Refresh(ctx, "r", "b", core.WithNextRefreshToken("r2"))
		if !errors.Is(err, fail) {
			t.Fatal(err)
		}
		_, err = m.Refresh(ctx, "r", "c", core.WithNextRefreshToken("r3"))
		if !errors.Is(err, core.ErrRefreshTokenRevoked) || !m.IsValid(ctx, "a") || m.IsValid(ctx, "b") {
			t.Fatalf("failed rotation reused the claim or changed access: %v", err)
		}
	})
}

// Simulate a store that enumerates keys before deleting them. A rotation
// between those operations creates a successor outside the deletion set.
type rotationDuringDelete struct {
	core.Store
	core.AtomicStore
	rotate func()
}

func (s rotationDuringDelete) DeleteTokenStates(c context.Context, subject core.LoginSubject, kinds ...core.TokenKind) error {
	if len(kinds) != 1 || kinds[0] != core.TokenKindRefresh {
		return s.Store.DeleteTokenStates(c, subject, kinds...)
	}
	states, err := s.FindTokenStates(c, subject, kinds...)
	if err != nil {
		return err
	}
	s.rotate()
	for _, st := range states {
		if err := s.DeleteTokenState(c, st.Token); err != nil {
			return err
		}
	}
	return nil
}

func TestSubjectRevocationRescan(t *testing.T) {
	for _, logout := range []bool{false, true} {
		for _, rotations := range []int{1, 32} {
			t.Run(fmt.Sprintf("logout=%t/rotations=%d", logout, rotations), func(t *testing.T) {
				stores(t, func(t *testing.T, s core.Store) {
					cfg := core.DefaultConfig()
					cfg.Refresh.RevokeRefreshOnLogout = logout
					base := core.NewManager(s, core.WithConfig(cfg))
					a, r := core.TokenValue("a"), core.TokenValue("r")
					_, err := base.LoginWithRefresh(ctx, "alice", a, r)
					must(t, err)
					scans := 0
					w := rotationDuringDelete{s, s.(core.AtomicStore), func() {
						scans++
						if scans > rotations {
							return
						}
						old := r
						a = core.TokenValue(fmt.Sprint("a", scans))
						r = core.TokenValue(fmt.Sprint("r", scans))
						_, err := base.Refresh(ctx, old, a, core.WithNextRefreshToken(r))
						must(t, err)
					}}
					bus := core.NewEventBus()
					completed := 0
					bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
						if e.Type == core.EventKickOut || e.Type == core.EventRefreshRevoked {
							completed++
						}
						return nil
					}))
					m := core.NewManager(w, core.WithConfig(cfg), core.WithEventBus(bus))
					if logout {
						err = m.LogoutByLoginID(ctx, "alice")
					} else {
						err = m.RevokeRefreshByLoginID(ctx, "alice")
					}
					if rotations == 32 {
						if !errors.Is(err, core.ErrTokenInvalid) || scans != 32 || completed != 0 || !base.IsValid(ctx, a) {
							t.Fatalf("exhausted after %d scans: %v", scans, err)
						}
						return
					}
					must(t, err)
					if scans != 2 || completed != 1 || base.IsValid(ctx, r) || base.IsValid(ctx, a) == logout {
						t.Fatal("successor escaped revocation or wrong access scope")
					}
				})
			})
		}
	}
}

// Pause only the revoking client's first two nonempty index reads.
type redisScan struct {
	rdb.Cmdable
	after func()
}

func (s *redisScan) DB(context.Context) rdb.Cmdable { return s }

func (s *redisScan) SMembers(c context.Context, key string) *rdb.StringSliceCmd {
	cmd := s.Cmdable.SMembers(c, key)
	if len(cmd.Val()) > 0 && s.after != nil {
		s.after()
	}
	return cmd
}

func TestRedisRevocationAcrossExpiry(t *testing.T) {
	for _, logout := range []bool{false, true} {
		for _, expiry := range []string{"live", "deadline", "redis-ttl"} {
			t.Run(fmt.Sprintf("logout=%t/%s", logout, expiry), func(t *testing.T) {
				server := miniredis.RunT(t)
				open := func() rdb.Provider {
					p, err := rdb.NewRDB("redis://" + server.Addr())
					must(t, err)
					client, _ := rdb.Unwrap(p)
					t.Cleanup(func() { must(t, rdb.Close(client)) })
					return p
				}
				now := time.Now().UTC()
				clock := core.Runtime{Now: func() time.Time { return now }}
				tick := func(d time.Duration) { now = now.Add(d); server.FastForward(d) }
				cfg := core.DefaultConfig()
				cfg.Refresh.Timeout = 10 * time.Second
				peer := core.NewManager(redisstore.NewStore(open(), redisstore.WithRuntime(clock)), core.WithRuntime(clock), core.WithConfig(cfg))
				_, err := peer.LoginWithRefresh(ctx, "alice", "a", "r")
				must(t, err)
				scan := &redisScan{Cmdable: open().DB(ctx)}
				scan.after = func() {
					_, err := peer.Refresh(ctx, "r", "b", core.WithNextRefreshToken("s"))
					must(t, err)
					scan.after = func() {
						scan.after = nil
						tick(6 * time.Second)
						_, err := peer.Refresh(ctx, "s", "c", core.WithNextRefreshToken("t"))
						must(t, err)
						_, err = peer.LoginWithRefresh(ctx, "alice", "staff", "staff-r", core.WithLoginType("staff"))
						must(t, err)
						// S crosses its deadline while T and staff remain live.
						switch expiry {
						case "deadline":
							now = now.Add(5 * time.Second)
						case "redis-ttl":
							tick(5 * time.Second)
						}
					}
				}
				m := core.NewManager(redisstore.NewStore(scan, redisstore.WithRuntime(clock)), core.WithRuntime(clock), core.WithConfig(cfg))
				if logout {
					must(t, m.LogoutByLoginID(ctx, "alice"))
				} else {
					must(t, m.RevokeRefreshByLoginID(ctx, "alice"))
				}
				if scan.after != nil {
					t.Fatal("did not rotate during the rescan")
				}
				checkAccess(t, peer, "c", !logout)
				checkRefresh(t, peer, "t", false, core.DefaultLoginType)
				checkAccess(t, peer, "staff", true)
				checkRefresh(t, peer, "staff-r", true, "staff")
			})
		}
	}
}

func TestRedisRevocationScanExhaustion(t *testing.T) {
	server := miniredis.RunT(t)
	p, err := rdb.NewRDB("redis://" + server.Addr())
	must(t, err)
	client, _ := rdb.Unwrap(p)
	t.Cleanup(func() { must(t, rdb.Close(client)) })
	const index = "bt:v2:index:bG9naW4:YWxpY2U"
	_, err = server.SAdd(index, "missing")
	must(t, err)
	scans := 0
	scan := &redisScan{Cmdable: p.DB(ctx)}
	scan.after = func() {
		scans++
		_, err := server.SAdd(index, fmt.Sprint("missing", scans))
		must(t, err)
	}
	bus := core.NewEventBus()
	bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
		t.Error("published completion for an incomplete scan")
		return nil
	}))
	m := core.NewManager(redisstore.NewStore(scan), core.WithEventBus(bus))
	err = m.LogoutByLoginID(ctx, "alice")
	if !errors.Is(err, core.ErrTokenInvalid) || scans != 32 {
		t.Fatalf("scans=%d err=%v", scans, err)
	}
}

type advanceDuringDelete struct {
	core.Store
	core.AtomicStore
	onDelete func()
	fired    bool
}

func (s *advanceDuringDelete) DeleteTokenStates(c context.Context, subject core.LoginSubject, kinds ...core.TokenKind) error {
	if !s.fired && len(kinds) == 1 && kinds[0] == core.TokenKindRefresh {
		s.fired = true
		s.onDelete()
	}
	return s.Store.DeleteTokenStates(c, subject, kinds...)
}

// Verify subject logout and refresh revocation stay clean when tokens cross
// their expiration boundary between enumeration, deletion, and rescan.
func TestLogoutAcrossExpiryBoundary(t *testing.T) {
	now := time.Now().UTC().Truncate(time.Second)
	clock := core.Runtime{Now: func() time.Time { return now }}
	storesWithClock(t, clock, func(t *testing.T, s core.Store, advance func(time.Duration)) {
		cfg := core.DefaultConfig()
		cfg.Timeout = time.Minute
		cfg.Refresh.Timeout = time.Minute
		base := core.NewManager(s, core.WithConfig(cfg), core.WithRuntime(clock))
		_, err := base.LoginWithRefresh(ctx, "alice", "a1", "r1")
		must(t, err)
		_, err = base.LoginWithRefresh(ctx, "alice", "staff-a", "staff-r", core.WithLoginType("staff"))
		must(t, err)

		w := &advanceDuringDelete{
			Store:       s,
			AtomicStore: s.(core.AtomicStore),
			onDelete: func() {
				now = now.Add(2 * time.Minute)
				advance(2 * time.Minute)
			},
		}
		m := core.NewManager(w, core.WithConfig(cfg), core.WithRuntime(clock))
		must(t, m.LogoutByLoginID(ctx, "alice"))
		checkAccess(t, base, "a1", false)
		checkRefresh(t, base, "r1", false, core.DefaultLoginType)
		states, err := base.ListTokenStates(ctx, "alice")
		must(t, err)
		if len(states) != 0 {
			t.Fatalf("expected no remaining access states after expiry-boundary logout, got %d", len(states))
		}
		checkAccess(t, base, "staff-a", false)
	})
}
