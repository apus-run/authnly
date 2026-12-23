package redis_test

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/alicebob/miniredis/v2/server"
	"github.com/apus-run/gala/components/rdb"

	"github.com/apus-run/authnly/core"
	redisstore "github.com/apus-run/authnly/storage/redis"
)

func newStore(t *testing.T) (*redisstore.Store, *miniredis.Miniredis) {
	t.Helper()
	mr := miniredis.RunT(t)
	provider, err := rdb.NewRDB("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("NewRDB failed: %v", err)
	}
	return redisstore.NewStore(provider), mr
}

func tokenState(token, loginID, loginType string) *core.TokenState {
	return &core.TokenState{
		Token:     core.TokenValue(token),
		Kind:      core.TokenKindAccess,
		LoginID:   loginID,
		LoginType: loginType,
		Status:    core.TokenStatusActive,
	}
}

func refreshState(token, loginID, loginType string) *core.TokenState {
	return &core.TokenState{
		Token:     core.TokenValue(token),
		Kind:      core.TokenKindRefresh,
		LoginID:   loginID,
		LoginType: loginType,
		Status:    core.TokenStatusActive,
		CreatedAt: time.Now().UTC(),
		Refresh:   &core.RefreshInfo{},
	}
}

func nonceState(nonce string) *core.TokenState {
	return &core.TokenState{
		Token:     core.TokenValue(nonce),
		Kind:      core.TokenKindNonce,
		LoginID:   "1001",
		Status:    core.TokenStatusActive,
		CreatedAt: time.Now().UTC(),
		Nonce:     &core.NonceInfo{},
	}
}

func TestStoreTokenStateLifecycle(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	if err := store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Hour); err != nil {
		t.Fatalf("SaveTokenState failed: %v", err)
	}

	got, ok, err := store.GetTokenState(ctx, "t1")
	if err != nil || !ok {
		t.Fatalf("GetTokenState = %v, ok=%v, err=%v", got, ok, err)
	}
	if got.LoginID != "1001" || got.LoginType != "login" {
		t.Fatalf("unexpected state: %#v", got)
	}

	if err := store.DeleteTokenState(ctx, "t1"); err != nil {
		t.Fatalf("DeleteTokenState failed: %v", err)
	}
	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("token should be gone after delete")
	}
	if err := store.DeleteTokenState(ctx, "t1"); err != nil {
		t.Fatalf("DeleteTokenState should be idempotent: %v", err)
	}
}

func TestStoreFindTokenStatesIsolatedBySubject(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("web1", "1001", "web"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("web2", "1001", "web"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("app1", "1001", "app"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("other", "2002", "web"), time.Hour)

	web, err := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "web"})
	if err != nil {
		t.Fatalf("FindTokenStates failed: %v", err)
	}
	if len(web) != 2 {
		t.Fatalf("expected 2 web tokens for 1001, got %d", len(web))
	}

	app, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "app"})
	if len(app) != 1 || app[0].Token != "app1" {
		t.Fatalf("expected only app1 for app subject, got %#v", app)
	}
}

func TestStoreSaveTokenStateRebindsIndexOnSubjectChange(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "web"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "app"), time.Hour)

	web, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "web"})
	if len(web) != 0 {
		t.Fatalf("old web index should be cleared, got %d", len(web))
	}
	app, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "app"})
	if len(app) != 1 {
		t.Fatalf("token should now be under app subject, got %d", len(app))
	}
}

func TestStoreDeleteTokenStatesBySubject(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("a", "1001", "web"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("b", "1001", "web"), time.Hour)
	_ = store.SaveTokenState(ctx, tokenState("c", "2002", "web"), time.Hour)

	if err := store.DeleteTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "web"}); err != nil {
		t.Fatalf("DeleteTokenStates failed: %v", err)
	}
	if _, ok, _ := store.GetTokenState(ctx, "a"); ok {
		t.Fatal("token a should be deleted")
	}
	if _, ok, _ := store.GetTokenState(ctx, "b"); ok {
		t.Fatal("token b should be deleted")
	}
	if _, ok, _ := store.GetTokenState(ctx, "c"); !ok {
		t.Fatal("token c (other subject) must survive")
	}
}

func TestStoreTokenStatePhysicalExpiry(t *testing.T) {
	store, mr := newStore(t)
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Minute)
	mr.FastForward(2 * time.Minute) // 物理过期

	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("expired token should not be returned")
	}
	// Find 应自愈索引中残留的过期成员。
	states, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "login"})
	if len(states) != 0 {
		t.Fatalf("expired token should be evicted from index, got %d", len(states))
	}
}

func TestStoreReturnedStateIsCopy(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Hour)

	got, _, _ := store.GetTokenState(ctx, "t1")
	got.LoginID = "mutated"

	again, _, _ := store.GetTokenState(ctx, "t1")
	if again.LoginID != "1001" {
		t.Fatalf("store state mutated through returned copy: %q", again.LoginID)
	}
}

func TestStoreSessionPerSubjectIsolation(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	webSubject := core.LoginSubject{LoginID: "1001", LoginType: "web"}
	appSubject := core.LoginSubject{LoginID: "1001", LoginType: "app"}

	webSession := core.NewSessionForSubject(webSubject)
	webSession.Set("scope", "web")
	appSession := core.NewSessionForSubject(appSubject)
	appSession.Set("scope", "app")

	if err := store.SaveSession(ctx, webSession, time.Hour); err != nil {
		t.Fatalf("SaveSession(web) failed: %v", err)
	}
	if err := store.SaveSession(ctx, appSession, time.Hour); err != nil {
		t.Fatalf("SaveSession(app) failed: %v", err)
	}

	got, ok, err := store.GetSession(ctx, webSubject)
	if err != nil || !ok {
		t.Fatalf("GetSession(web) = ok %v, err %v", ok, err)
	}
	if v, _ := got.Get("scope"); v != "web" {
		t.Fatalf("web session scope = %v", v)
	}

	if err := store.DeleteSession(ctx, appSubject); err != nil {
		t.Fatalf("DeleteSession(app) failed: %v", err)
	}
	if _, ok, _ := store.GetSession(ctx, appSubject); ok {
		t.Fatal("app session should be deleted")
	}
	if _, ok, _ := store.GetSession(ctx, webSubject); !ok {
		t.Fatal("web session must survive app deletion")
	}
}

func TestStoreSessionEmptySubjectRejected(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	if err := store.SaveSession(ctx, core.NewSessionForSubject(core.LoginSubject{}), time.Hour); err == nil {
		t.Fatal("SaveSession with empty subject should error")
	}
}

func TestStoreSessionExpiry(t *testing.T) {
	store, mr := newStore(t)
	ctx := context.Background()

	subject := core.LoginSubject{LoginID: "1001", LoginType: "login"}
	_ = store.SaveSession(ctx, core.NewSessionForSubject(subject), time.Minute)

	mr.FastForward(2 * time.Minute)
	if _, ok, _ := store.GetSession(ctx, subject); ok {
		t.Fatal("expired session should not be returned")
	}
}

func TestStoreSubjectNormalizationOnLookup(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", ""), time.Hour)

	states, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001"})
	if len(states) != 1 {
		t.Fatalf("normalization mismatch: expected 1, got %d", len(states))
	}
	states2, _ := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: core.DefaultLoginType})
	if len(states2) != 1 {
		t.Fatalf("explicit default loginType mismatch: got %d", len(states2))
	}
}

func TestStoreKeyPrefixIsolation(t *testing.T) {
	mr := miniredis.RunT(t)
	provider, err := rdb.NewRDB("redis://" + mr.Addr())
	if err != nil {
		t.Fatalf("NewRDB failed: %v", err)
	}
	ctx := context.Background()

	a := redisstore.NewStore(provider, redisstore.WithKeyPrefix("appA"))
	b := redisstore.NewStore(provider, redisstore.WithKeyPrefix("appB"))

	_ = a.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Hour)

	if _, ok, _ := a.GetTokenState(ctx, "t1"); !ok {
		t.Fatal("appA should see its own token")
	}
	if _, ok, _ := b.GetTokenState(ctx, "t1"); ok {
		t.Fatal("appB must not see appA's token")
	}
}

func TestStoreContextCancellation(t *testing.T) {
	store, _ := newStore(t)
	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if err := store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Hour); err == nil {
		t.Fatal("cancelled context should fail SaveTokenState")
	}
	if _, _, err := store.GetTokenState(ctx, "t1"); err == nil {
		t.Fatal("cancelled context should fail GetTokenState")
	}
	if _, err := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001"}); err == nil {
		t.Fatal("cancelled context should fail FindTokenStates")
	}
}

func TestStoreRefreshTokenStateLifecycle(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	if err := store.SaveTokenState(ctx, refreshState("r1", "1001", "login"), time.Hour); err != nil {
		t.Fatalf("SaveTokenState(refresh) failed: %v", err)
	}
	got, ok, err := store.GetTokenState(ctx, "r1")
	if err != nil || !ok {
		t.Fatalf("GetTokenState ok=%v err=%v", ok, err)
	}
	if got.LoginID != "1001" || got.Kind != core.TokenKindRefresh {
		t.Fatalf("unexpected refresh state: %#v", got)
	}
	states, err := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001"}, core.TokenKindRefresh)
	if err != nil || len(states) != 1 {
		t.Fatalf("FindTokenStates(refresh) len=%d err=%v", len(states), err)
	}
	if err := store.DeleteTokenStates(ctx, core.LoginSubject{LoginID: "1001"}, core.TokenKindRefresh); err != nil {
		t.Fatalf("DeleteTokenStates(refresh) failed: %v", err)
	}
	if _, ok, _ := store.GetTokenState(ctx, "r1"); ok {
		t.Fatal("refresh token should be deleted")
	}
}

func TestStoreNonceConsumeIsSingleUse(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()

	state := nonceState("nonce-1")
	exp := time.Now().Add(time.Minute).UTC()
	state.ExpiresAt = &exp
	if err := store.SaveTokenState(ctx, state, time.Minute); err != nil {
		t.Fatalf("SaveTokenState(nonce) failed: %v", err)
	}

	const workers = 12
	var wg sync.WaitGroup
	successes := make(chan struct{}, workers)
	replays := make(chan struct{}, workers)
	for i := 0; i < workers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			got, ok, err := store.ConsumeTokenState(ctx, "nonce-1")
			if err != nil || !ok {
				t.Errorf("ConsumeTokenState ok=%v err=%v", ok, err)
				return
			}
			if !got.IsConsumed() {
				successes <- struct{}{}
			} else {
				replays <- struct{}{}
			}
		}()
	}
	wg.Wait()
	close(successes)
	close(replays)
	if len(successes) != 1 {
		t.Fatalf("expected exactly one fresh consume, got %d", len(successes))
	}
	if len(replays) != workers-1 {
		t.Fatalf("expected %d replays, got %d", workers-1, len(replays))
	}
}

func TestStoreRedisTTLEvictsAccessAndRefresh(t *testing.T) {
	store, mr := newStore(t)
	ctx := context.Background()

	if err := store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Minute); err != nil {
		t.Fatalf("SaveTokenState(access) failed: %v", err)
	}
	if err := store.SaveTokenState(ctx, refreshState("r1", "1001", "login"), time.Minute); err != nil {
		t.Fatalf("SaveTokenState(refresh) failed: %v", err)
	}
	mr.FastForward(2 * time.Minute)

	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("expired access token should be evicted by Redis TTL")
	}
	if _, ok, _ := store.GetTokenState(ctx, "r1"); ok {
		t.Fatal("expired refresh token should be evicted by Redis TTL")
	}
}

func TestStoreRedisSessionTTL(t *testing.T) {
	store, mr := newStore(t)
	ctx := context.Background()
	subject := core.LoginSubject{LoginID: "1001"}.Normalize()

	if err := store.SaveSession(ctx, core.NewSessionForSubject(subject), time.Minute); err != nil {
		t.Fatalf("SaveSession failed: %v", err)
	}
	mr.FastForward(2 * time.Minute)
	if _, ok, _ := store.GetSession(ctx, subject); ok {
		t.Fatal("expired session should be evicted by Redis TTL")
	}
}

func TestStoreDeleteRetriesOnConcurrentMutation(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	subject := core.LoginSubject{LoginID: "1001", LoginType: "login"}

	for i := range 20 {
		key := core.TokenValue("t-concurrent-" + string(rune('a'+i)))
		if err := store.SaveTokenState(ctx, tokenState(string(key), subject.LoginID, subject.LoginType), time.Hour); err != nil {
			t.Fatalf("SaveTokenState failed: %v", err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			if st, ok, err := store.GetTokenState(ctx, key); err == nil && ok {
				next := st.Clone()
				next.Touch(time.Now().UTC())
				_, _ = store.CompareAndSwapTokenState(ctx, st, next, time.Hour)
			}
		})
		if err := store.DeleteTokenState(ctx, key); err != nil {
			wg.Wait()
			t.Fatalf("DeleteTokenState(%s) failed under concurrent update: %v", key, err)
		}
		wg.Wait()
		if _, ok, err := store.GetTokenState(ctx, key); err != nil || ok {
			t.Fatalf("token %s survived delete: ok=%v err=%v", key, ok, err)
		}
	}

	for i := range 10 {
		key := core.TokenValue("r-concurrent-" + string(rune('a'+i)))
		if err := store.SaveTokenState(ctx, refreshState(string(key), subject.LoginID, subject.LoginType), time.Hour); err != nil {
			t.Fatalf("SaveTokenState(refresh) failed: %v", err)
		}
		var wg sync.WaitGroup
		wg.Go(func() {
			_, _, _ = store.ConsumeTokenStateOfKind(ctx, key, core.TokenKindRefresh)
		})
		if err := store.DeleteTokenStates(ctx, subject, core.TokenKindRefresh); err != nil {
			wg.Wait()
			t.Fatalf("DeleteTokenStates failed under concurrent consume: %v", err)
		}
		wg.Wait()
		if _, ok, err := store.GetTokenState(ctx, key); err != nil || ok {
			t.Fatalf("refresh %s survived DeleteTokenStates: ok=%v err=%v", key, ok, err)
		}
	}
}

func TestStoreDeleteTokenStatesSkipsReboundSubject(t *testing.T) {
	store, _ := newStore(t)
	ctx := context.Background()
	alice := core.LoginSubject{LoginID: "alice", LoginType: "login"}
	bob := core.LoginSubject{LoginID: "bob", LoginType: "login"}

	if err := store.SaveTokenState(ctx, tokenState("k1", alice.LoginID, alice.LoginType), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveTokenState(ctx, tokenState("k1", bob.LoginID, bob.LoginType), time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := store.DeleteTokenStates(ctx, alice, core.TokenKindAccess); err != nil {
		t.Fatalf("DeleteTokenStates(alice) failed: %v", err)
	}
	got, ok, err := store.GetTokenState(ctx, "k1")
	if err != nil || !ok || got.LoginID != "bob" {
		t.Fatalf("bob's rebound token was removed: got=%+v ok=%v err=%v", got, ok, err)
	}
}

// Change the live state after the deleter reads it and before its Lua CAS.
// The peer uses a separate pool, without sleeps or scheduler assumptions.
func TestStoreDeleteConflictBoundaries(t *testing.T) {
	for _, bulk := range []bool{false, true} {
		for _, change := range []string{"update", "subject", "kind", "exhausted"} {
			t.Run(fmt.Sprintf("bulk=%t/%s", bulk, change), func(t *testing.T) {
				mr := miniredis.RunT(t)
				open := func() *redisstore.Store {
					p, err := rdb.NewRDB("redis://" + mr.Addr())
					if err != nil {
						t.Fatal(err)
					}
					client, _ := rdb.Unwrap(p)
					t.Cleanup(func() {
						if err := rdb.Close(client); err != nil {
							t.Error(err)
						}
					})
					return redisstore.NewStore(p)
				}
				store, peer := open(), open()
				ctx := t.Context()
				original := tokenState("target", "alice", "login")
				control := tokenState("control", "alice", "staff")
				for _, state := range []*core.TokenState{original, control} {
					if err := peer.SaveTokenState(ctx, state, time.Hour); err != nil {
						t.Fatal(err)
					}
				}
				mutations := 1
				if change == "exhausted" {
					mutations = 32
				}
				var attempts atomic.Int32
				results := make(chan error, mutations)
				mr.Server().SetPreHook(func(_ *server.Peer, command string, args ...string) bool {
					// The delete script uses four keys. Peer writes use five.
					if command != "EVAL" || len(args) < 3 || args[1] != "4" || args[2] != "bt:token:target" {
						return false
					}
					n := int(attempts.Add(1))
					if n <= mutations {
						next := original.Clone()
						next.Device = fmt.Sprint(n)
						switch change {
						case "subject":
							next.LoginType = "staff"
						case "kind":
							next.Kind = core.TokenKindNonce
						}
						results <- peer.SaveTokenState(ctx, next, time.Hour)
					}
					return false
				})
				var err error
				if bulk {
					err = store.DeleteTokenStates(ctx, original.Subject(), core.TokenKindAccess)
				} else {
					err = store.DeleteTokenState(ctx, original.Token)
				}
				mr.Server().SetPreHook(nil)
				for range min(int(attempts.Load()), mutations) {
					if err := <-results; err != nil {
						t.Fatal(err)
					}
				}
				wantAttempts := int32(2)
				if bulk && (change == "subject" || change == "kind") {
					wantAttempts = 1 // The new state no longer matches the bulk filter.
				}
				if change == "exhausted" {
					wantAttempts = 32
					if !errors.Is(err, core.ErrTokenInvalid) {
						t.Fatalf("exhausted delete returned %v", err)
					}
				} else if err != nil {
					t.Fatal(err)
				}
				if attempts.Load() != wantAttempts {
					t.Fatalf("delete attempts=%d, want %d", attempts.Load(), wantAttempts)
				}
				got, found, err := peer.GetTokenState(ctx, original.Token)
				if err != nil {
					t.Fatal(err)
				}
				keep := change == "exhausted" || bulk && change != "update"
				if found != keep {
					t.Fatalf("changed token found=%t, want %t", found, keep)
				}
				if keep {
					want := original.Clone()
					want.Device = fmt.Sprint(mutations)
					if change == "subject" {
						want.LoginType = "staff"
					}
					if change == "kind" {
						want.Kind = core.TokenKindNonce
					}
					if got.Token != want.Token || got.Subject() != want.Subject() || got.Kind != want.Kind || got.Device != want.Device {
						t.Fatalf("changed state lost: %+v", got)
					}
				}
				got, found, err = peer.GetTokenState(ctx, control.Token)
				if err != nil || !found || got.Subject() != control.Subject() {
					t.Fatalf("changed control subject: %+v, %v", got, err)
				}
			})
		}
	}
}
