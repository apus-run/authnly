package storage_test

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	dbstore "github.com/apus-run/authnly/storage/database"
	"github.com/apus-run/authnly/storage/memory"
	redisstore "github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/rdb"
	"gorm.io/driver/sqlite"
)

var ctx = context.Background()

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func stores(t *testing.T, f func(*testing.T, core.Store)) {
	storesWithClock(t, core.DefaultRuntime(), func(t *testing.T, s core.Store, _ func(time.Duration)) { f(t, s) })
}

func storesWithClock(t *testing.T, clock core.Runtime, f func(*testing.T, core.Store, func(time.Duration))) {
	storeClients(t, clock, func(t *testing.T, open func() core.Store, advance func(time.Duration)) {
		f(t, open(), advance)
	})
}

func twoClients(t *testing.T, f func(*testing.T, core.Store, core.Store)) {
	storeClients(t, core.DefaultRuntime(), func(t *testing.T, open func() core.Store, _ func(time.Duration)) {
		f(t, open(), open())
	})
}

// Managers share a memory store. Redis and SQLite clients open independent pools.
func storeClients(t *testing.T, clock core.Runtime, f func(*testing.T, func() core.Store, func(time.Duration))) {
	t.Run("memory", func(t *testing.T) {
		s := memory.NewStore(memory.WithRuntime(clock))
		f(t, func() core.Store { return s }, func(time.Duration) {})
	})
	t.Run("redis", func(t *testing.T) {
		server := miniredis.RunT(t)
		f(t, func() core.Store {
			p, err := rdb.NewRDB("redis://" + server.Addr())
			must(t, err)
			client, _ := rdb.Unwrap(p)
			t.Cleanup(func() { must(t, rdb.Close(client)) })
			return redisstore.NewStore(p, redisstore.WithRuntime(clock))
		}, server.FastForward)
	})
	t.Run("database", func(t *testing.T) {
		path := filepath.Join(t.TempDir(), "test.db")
		f(t, func() core.Store {
			p, err := db.NewDB(sqlite.Open(path))
			must(t, err)
			t.Cleanup(func() { must(t, p.Close()) })
			s := dbstore.NewStore(p, dbstore.WithRuntime(clock))
			must(t, s.Migrate(ctx))
			return s
		}, func(time.Duration) {})
	})
}

func state() *core.TokenState {
	return &core.TokenState{Token: "key", LoginID: "alice", LoginType: "login", Kind: core.TokenKindAccess, Status: core.TokenStatusActive}
}
func TestCASDoesNotCreate(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		before := state()
		must(t, s.SaveTokenState(ctx, before, time.Hour))
		before, _, err := s.GetTokenState(ctx, before.Token)
		must(t, err)
		must(t, s.DeleteTokenState(ctx, before.Token))
		after := before.Clone()
		after.Touch(time.Now())
		updated, err := s.(core.AtomicStore).CompareAndSwapTokenState(ctx, before, after, time.Hour)
		must(t, err)
		if updated {
			t.Fatal("CAS recreated deleted token")
		}
	})
}
func TestConsumeChecksKind(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		before := state()
		must(t, s.SaveTokenState(ctx, before, time.Hour))
		_, _, err := s.(core.AtomicStore).ConsumeTokenStateOfKind(ctx, before.Token, core.TokenKindNonce)
		must(t, err)
		got, _, err := s.ConsumeTokenState(ctx, before.Token)
		must(t, err)
		if got.IsConsumed() {
			t.Fatal("wrong-kind operation consumed access")
		}
	})
}
func TestRejectedAuthDoesNotResetNonce(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		c := core.DefaultConfig()
		c.AutoRenew = true
		m := core.NewManager(s, core.WithConfig(c))
		n, err := m.GenerateNonce(ctx)
		must(t, err)
		_, err = m.ConsumeNonce(ctx, n)
		must(t, err)
		if _, err = plugins.Authenticate(ctx, m, n); err == nil {
			t.Fatal("nonce authenticated")
		}
		if _, err = m.ConsumeNonce(ctx, n); err == nil {
			t.Fatal("nonce replayed after rejected authentication")
		}
	})
}
func TestSubjectIsolation(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		a := core.NewSessionForSubject(core.LoginSubject{LoginType: "a:b", LoginID: "c"})
		a.Set("owner", "a")
		must(t, s.SaveSession(ctx, a, time.Hour))
		b := core.NewSessionForSubject(core.LoginSubject{LoginType: "a", LoginID: "b:c"})
		b.Set("owner", "b")
		must(t, s.SaveSession(ctx, b, time.Hour))
		got, _, err := s.GetSession(ctx, a.Subject)
		must(t, err)
		if got.Data["owner"] != "a" {
			t.Fatal("subject collision")
		}
	})
}
func TestRefreshKindsStayDistinct(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		m := core.NewManager(s)
		for _, access := range []core.TokenValue{"same", " same "} {
			for _, refresh := range []core.TokenValue{"same", " same "} {
				_, err := m.LoginWithRefresh(ctx, "alice", access, refresh)
				if !errors.Is(err, core.ErrNextRefreshTokenReuse) || m.IsValid(ctx, "same") {
					t.Fatalf("alias %q/%q: %v", access, refresh, err)
				}
			}
		}
	})
}
func TestAuthenticationKind(t *testing.T) {
	m := core.NewManager(memory.NewStore())
	_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
	must(t, err)
	if _, err = plugins.Authenticate(ctx, m, "r"); err == nil {
		t.Fatal("refresh authenticated")
	}
}
func TestQueryIsOptIn(t *testing.T) {
	for name, want := range map[string]string{"": core.DefaultTokenName, "custom": "custom"} {
		lookup := plugins.TokenLookup{TokenName: name}
		getters := plugins.Getters{Query: func(key string) string {
			if key != want {
				t.Fatalf("query key=%q, want %q", key, want)
			}
			return " secret "
		}}
		if _, ok := lookup.Resolve(getters); ok {
			t.Fatalf("query %q accepted by default", want)
		}
		lookup.Order = []plugins.Source{plugins.SourceQuery}
		if token, ok := lookup.Resolve(getters); !ok || token != "secret" {
			t.Fatalf("explicit query %q not honored", want)
		}
	}
}
func TestDefaultOrderCompatibility(t *testing.T) {
	old := plugins.DefaultOrder
	defer func() { plugins.DefaultOrder = old }()
	plugins.DefaultOrder = []plugins.Source{plugins.SourceQuery}
	if _, ok := (plugins.TokenLookup{}).Resolve(plugins.Getters{Query: func(string) string { return "secret" }}); !ok {
		t.Fatal("legacy DefaultOrder ignored")
	}
}

// Wrappers that expose only Store hide optional capabilities.
type legacyWrapper struct{ core.Store }

func TestWrapperCapabilityLoss(t *testing.T) {
	s := memory.NewStore()
	var wrapped core.Store = &legacyWrapper{s}
	if _, ok := wrapped.(core.AtomicStore); ok {
		t.Fatal("unexpected capability promotion")
	}
	t.Log("Store-only wrapper hides AtomicStore; atomic wrappers must embed or forward the complete extension")
}

type sessionHook struct {
	core.Store
	core.AtomicStore
	afterRead func()
}

func (s *sessionHook) GetSession(c context.Context, subject core.LoginSubject) (*core.Session, bool, error) {
	value, ok, err := s.Store.GetSession(c, subject)
	if s.afterRead != nil {
		f := s.afterRead
		s.afterRead = nil
		f()
	}
	return value, ok, err
}
func TestSessionTTLDoesNotOverwrite(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		session := core.NewSession("alice")
		session.Set("value", "old")
		must(t, s.SaveSession(ctx, session, time.Hour))
		wrapped := &sessionHook{Store: s, AtomicStore: s.(core.AtomicStore), afterRead: func() {
			next := core.NewSession("alice")
			next.Set("value", "new")
			must(t, s.SaveSession(ctx, next, time.Hour))
		}}
		m := core.NewManager(wrapped)
		_, err := m.Login(ctx, "alice", "access")
		must(t, err)
		got, _, err := s.GetSession(ctx, session.Subject)
		must(t, err)
		if got.Data["value"] != "new" {
			t.Fatal("TTL synchronization overwrote concurrent Session data")
		}
	})
}

// Preserve AtomicStore while injecting a concurrent Session content update.
func (s *sessionHook) EnsureSession(c context.Context, subject core.LoginSubject, ttl time.Duration) error {
	if s.afterRead != nil {
		f := s.afterRead
		s.afterRead = nil
		f()
	}
	return s.AtomicStore.EnsureSession(c, subject, ttl)
}

func TestRevokedNonceRejected(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		token := core.TokenValue("nonce-secret")
		n := state()
		n.Token = core.TokenValue(fmt.Sprintf("%x", sha256.Sum256([]byte(token))))
		n.Kind = core.TokenKindNonce
		n.Status = core.TokenStatusRevoked
		n.Nonce = &core.NonceInfo{}
		must(t, s.SaveTokenState(ctx, n, time.Hour))
		if _, err := core.NewManager(s).ConsumeNonce(ctx, token); err == nil {
			t.Fatal("revoked nonce accepted")
		}
	})
}
func TestNonRotatingRefreshSingleSession(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		c := core.DefaultConfig()
		c.Concurrent = false
		c.Refresh.RotateRefreshToken = false
		m := core.NewManager(s, core.WithConfig(c))
		_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		_, err = m.Refresh(ctx, "r", "next-a")
		if err != nil {
			t.Fatalf("non-rotating single-session refresh failed: %v", err)
		}
	})
}

func TestCASRejectsChangedSnapshot(t *testing.T) {
	now := time.Now().UTC()
	storesWithClock(t, core.Runtime{Now: func() time.Time { return now }}, func(t *testing.T, s core.Store, advance func(time.Duration)) {
		original := state()
		must(t, s.SaveTokenState(ctx, original, time.Hour))
		expected, _, err := s.GetTokenState(ctx, original.Token)
		must(t, err)
		changed := expected.Clone()
		changed.Device = "new-device"
		must(t, s.SaveTokenState(ctx, changed, time.Minute))
		next := expected.Clone()
		next.Touch(time.Now())
		updated, err := s.(core.AtomicStore).CompareAndSwapTokenState(ctx, expected, next, time.Hour)
		must(t, err)
		if updated {
			t.Fatal("stale snapshot overwrote a newer state")
		}
		got, found, err := s.GetTokenState(ctx, original.Token)
		must(t, err)
		if !found || got.Device != "new-device" {
			t.Fatalf("newer state lost: %+v", got)
		}
		now = now.Add(time.Minute)
		advance(time.Minute)
		_, found, err = s.GetTokenState(ctx, original.Token)
		must(t, err)
		if found {
			t.Fatal("stale update extended the shorter TTL")
		}
	})
}

// Forward the explicit optional operation, injecting a second Manager's logout
// immediately before CAS. This also verifies that core actually selects CAS.
type updateHook struct {
	core.Store
	core.AtomicStore
	beforeUpdate func()
}

func (s *updateHook) CompareAndSwapTokenState(c context.Context, before, after *core.TokenState, ttl time.Duration) (bool, error) {
	if s.beforeUpdate != nil {
		f := s.beforeUpdate
		s.beforeUpdate = nil
		f()
	}
	return s.AtomicStore.CompareAndSwapTokenState(c, before, after, ttl)
}
func TestUpdatesCannotUndoLogout(t *testing.T) {
	for _, operation := range []string{"renew", "auto-renew", "online", "offline"} {
		t.Run(operation, func(t *testing.T) {
			stores(t, func(t *testing.T, s core.Store) {
				config := core.DefaultConfig()
				config.AutoRenew = operation == "auto-renew"
				wrapped := &updateHook{Store: s, AtomicStore: s.(core.AtomicStore)}
				bus := core.NewEventBus()
				m := core.NewManager(wrapped, core.WithConfig(config), core.WithEventBus(bus))
				other := core.NewManager(s)
				_, err := m.Login(ctx, "alice", "access")
				must(t, err)
				bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
					t.Error("failed CAS published an event")
					return nil
				}))
				wrapped.beforeUpdate = func() { must(t, other.Logout(ctx, "access")) }
				switch operation {
				case "renew":
					err = m.Renew(ctx, "access", time.Hour)
				case "auto-renew":
					_, err = m.GetTokenState(ctx, "access")
				case "online":
					err = m.MarkOnline(ctx, "access", core.OnlineInfo{})
				case "offline":
					err = m.MarkOffline(ctx, "access")
				}
				if !errors.Is(err, core.ErrTokenInvalid) {
					t.Fatalf("stale update returned %v", err)
				}
				if other.IsValid(ctx, "access") {
					t.Fatal("stale update resurrected logged-out access")
				}
			})
		})
	}
}
func TestNonceWrongKindLeavesAccessUsable(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		m := core.NewManager(s)
		_, err := m.LoginWithRefresh(ctx, "alice", "access", "refresh")
		must(t, err)
		for _, key := range []core.TokenValue{"access", "refresh"} {
			if _, err = m.ConsumeNonce(ctx, key); !errors.Is(err, core.ErrUnsupportedKind) {
				t.Fatalf("wrong error for %s: %v", key, err)
			}
		}
		checkAccess(t, m, "access", true)
		_, err = m.Refresh(ctx, "refresh", "next", core.WithNextRefreshToken("rotated"))
		must(t, err)
		checkAccess(t, m, "next", true)
	})
}
func TestConsumedStateVisibleEverywhere(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		n := state()
		n.Kind = core.TokenKindNonce
		n.Nonce = &core.NonceInfo{}
		must(t, s.SaveTokenState(ctx, n, time.Hour))
		snapshot, _, err := s.ConsumeTokenState(ctx, n.Token)
		must(t, err)
		if snapshot.IsConsumed() {
			t.Fatal("must return pre-consume snapshot")
		}
		got, _, err := s.GetTokenState(ctx, n.Token)
		must(t, err)
		if !got.IsConsumed() {
			t.Fatal("Get did not observe consumption")
		}
		listed, err := s.FindTokenStates(ctx, n.Subject(), core.TokenKindNonce)
		must(t, err)
		if len(listed) != 1 || !listed[0].IsConsumed() {
			t.Fatal("Find did not observe consumption")
		}
	})
}
func TestExactlyOneConcurrentConsumer(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		m := core.NewManager(s)
		n, err := m.GenerateNonce(ctx)
		must(t, err)
		var wg sync.WaitGroup
		results := make(chan error, 8)
		for i := 0; i < 8; i++ {
			wg.Add(1)
			go func() { defer wg.Done(); _, err := m.ConsumeNonce(ctx, n); results <- err }()
		}
		wg.Wait()
		close(results)
		successes := 0
		for err := range results {
			if err == nil {
				successes++
			}
		}
		if successes != 1 {
			t.Fatalf("successful consumers = %d, want 1", successes)
		}
	})
}
func TestRefreshAliasValidationHasNoSideEffects(t *testing.T) {
	for _, kind := range []string{"next-access-is-refresh", "next-pair-equal", "next-refresh-is-old-access"} {
		t.Run(kind, func(t *testing.T) {
			stores(t, func(t *testing.T, s core.Store) {
				m := core.NewManager(s)
				_, err := m.LoginWithRefresh(ctx, "alice", "a", "r")
				must(t, err)
				nextAccess, nextRefresh := core.TokenValue("next-a"), core.TokenValue("next-r")
				switch kind {
				case "next-access-is-refresh":
					nextAccess = "r"
				case "next-pair-equal":
					nextRefresh = nextAccess
				case "next-refresh-is-old-access":
					nextRefresh = "a"
				}
				if _, err = m.Refresh(ctx, "r", nextAccess, core.WithNextRefreshToken(nextRefresh)); err == nil {
					t.Fatal("credential alias accepted")
				}
				if !m.IsValid(ctx, "a") {
					t.Fatal("validation revoked existing access")
				}
				_, err = m.Refresh(ctx, "r", "valid-a", core.WithNextRefreshToken("valid-r"))
				must(t, err)
			})
		})
	}
}

type splitConsumer struct {
	core.Store
	core.AtomicStore
	readers sync.WaitGroup
	writes  sync.Mutex
}

func (s *splitConsumer) ConsumeTokenState(c context.Context, k core.TokenValue) (*core.TokenState, bool, error) {
	snapshot, found, err := s.GetTokenState(c, k)
	s.readers.Done()
	s.readers.Wait()
	if err != nil || !found {
		return snapshot, found, err
	}
	next := snapshot.Clone()
	next.MarkConsumed(time.Now())
	s.writes.Lock()
	err = s.SaveTokenState(c, next, time.Minute)
	s.writes.Unlock()
	return snapshot, found, err
}
func (s *splitConsumer) ConsumeTokenStateOfKind(c context.Context, k core.TokenValue, kind core.TokenKind) (*core.TokenState, bool, error) {
	return s.ConsumeTokenState(c, k)
}
func TestAtomicityAblation(t *testing.T) {
	for _, ablated := range []bool{false, true} {
		t.Run(fmt.Sprint("ablated=", ablated), func(t *testing.T) {
			var s core.Store = memory.NewStore()
			if ablated {
				split := &splitConsumer{Store: s, AtomicStore: s.(core.AtomicStore)}
				split.readers.Add(8)
				s = split
			}
			m := core.NewManager(s)
			n, err := m.GenerateNonce(ctx)
			must(t, err)
			results := make(chan error, 8)
			for i := 0; i < 8; i++ {
				go func() { _, err := m.ConsumeNonce(ctx, n); results <- err }()
			}
			successes := 0
			for i := 0; i < 8; i++ {
				if <-results == nil {
					successes++
				}
			}
			want := 1
			if ablated {
				want = 8
			}
			t.Logf("successful consumers=%d", successes)
			if successes != want {
				t.Fatalf("want %d successes", want)
			}
		})
	}
}

// Decorators expose storage and atomic capabilities independently.
var _ core.Store = (*sessionHook)(nil)
var _ core.AtomicStore = (*sessionHook)(nil)
var _ core.Store = (*updateHook)(nil)
var _ core.AtomicStore = (*updateHook)(nil)
var _ core.Store = (*splitConsumer)(nil)
var _ core.AtomicStore = (*splitConsumer)(nil)

func TestSessionSnapshotsDetachNestedData(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		session := core.NewSession("alice")
		profile := map[string]any{"roles": []any{"user"}}
		session.Set("profile", profile)
		must(t, s.SaveSession(ctx, session, time.Hour))
		profile["roles"].([]any)[0] = "changed-after-save"
		first, found, err := s.GetSession(ctx, session.Subject)
		must(t, err)
		if !found {
			t.Fatal("session missing")
		}
		roles := first.Data["profile"].(map[string]any)["roles"].([]any)
		if roles[0] != "user" {
			t.Fatal("save retained nested references")
		}
		roles[0] = "changed-after-read"
		second, _, err := s.GetSession(ctx, session.Subject)
		must(t, err)
		if second.Data["profile"].(map[string]any)["roles"].([]any)[0] != "user" {
			t.Fatal("read leaked nested references")
		}
	})
}
func TestSessionTypedNumbersAcrossStores(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		session := core.NewSession("alice")
		session.SetMulti(map[string]any{"count": int(42), "id": int64(9007199254740993), "enabled": true})
		must(t, s.SaveSession(ctx, session, time.Hour))
		got, found, err := s.GetSession(ctx, session.Subject)
		must(t, err)
		if !found || got.GetInt("count") != 42 || got.GetInt64("id") != 9007199254740993 || !got.GetBool("enabled") {
			t.Fatal("typed values or large integer lost in storage")
		}
	})
}

// Pause each request immediately before finalizing the reusable refresh. On the
// old implementation both requests reached this point after issuing an access.
type refreshCommitHook struct {
	core.Store
	core.AtomicStore
	beforeCommit func()
	commitOnce   sync.Once
}

func (s *refreshCommitHook) CompareAndSwapTokenState(c context.Context, before, after *core.TokenState, ttl time.Duration) (bool, error) {
	if s.beforeCommit != nil {
		s.commitOnce.Do(s.beforeCommit)
	}
	return s.AtomicStore.CompareAndSwapTokenState(c, before, after, ttl)
}
func TestNonRotatingRefreshLoserCannotInvalidateWinner(t *testing.T) {
	stores(t, func(t *testing.T, s core.Store) {
		config := core.DefaultConfig()
		config.Concurrent = false
		config.Refresh.RotateRefreshToken = false
		setup := core.NewManager(s, core.WithConfig(config))
		_, err := setup.LoginWithRefresh(ctx, "alice", "a", "r")
		must(t, err)
		atFirst, atSecond := make(chan struct{}), make(chan struct{})
		resumeFirst, resumeSecond := make(chan struct{}), make(chan struct{})
		var onceFirst, onceSecond sync.Once
		releaseFirst := func() { onceFirst.Do(func() { close(resumeFirst) }) }
		defer releaseFirst()
		releaseSecond := func() { onceSecond.Do(func() { close(resumeSecond) }) }
		defer releaseSecond()
		first := core.NewManager(&refreshCommitHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeCommit: func() { close(atFirst); <-resumeFirst }}, core.WithConfig(config))
		second := core.NewManager(&refreshCommitHook{Store: s, AtomicStore: s.(core.AtomicStore), beforeCommit: func() { close(atSecond); <-resumeSecond }}, core.WithConfig(config))
		type answer struct {
			result *core.LoginResult
			err    error
		}
		firstDone, secondDone := make(chan answer, 1), make(chan answer, 1)
		go func() { result, err := first.Refresh(ctx, "r", "b"); firstDone <- answer{result, err} }()
		select {
		case <-atFirst:
		case <-time.After(5 * time.Second):
			t.Fatal("first refresh did not reach commit")
		}
		go func() { result, err := second.Refresh(ctx, "r", "c"); secondDone <- answer{result, err} }()
		var loser answer
		reachedCommit := false
		select {
		case <-atSecond:
			reachedCommit = true
		case loser = <-secondDone:
		case <-time.After(5 * time.Second):
			t.Fatal("competing refresh did not return")
		}
		releaseFirst()
		winner := <-firstDone
		releaseSecond()
		if reachedCommit {
			loser = <-secondDone
		}
		must(t, winner.err)
		if loser.err == nil {
			t.Fatal("competing request succeeded while refresh was in flight")
		}
		if !setup.IsValid(ctx, winner.result.TokenState.Token) {
			t.Fatal("successful refresh returned an invalid access token")
		}
		if setup.IsValid(ctx, "c") {
			t.Fatal("losing request left an access token")
		}
		// A reusable token remains usable after successful finalization.
		_, err = setup.Refresh(ctx, "r", "d")
		must(t, err)
	})
}

// Fail immediately after acquiring the claim, before any access state is deleted.
type refreshDeleteFailure struct {
	core.Store
	core.AtomicStore
	fail func() error
}

func (s *refreshDeleteFailure) DeleteTokenState(c context.Context, k core.TokenValue) error {
	if s.fail != nil {
		f := s.fail
		s.fail = nil
		return f()
	}
	return s.Store.DeleteTokenState(c, k)
}
func TestNonRotatingRefreshReleasesFailedClaim(t *testing.T) {
	for _, mode := range []string{"storage-error", "cancellation", "revocation"} {
		t.Run(mode, func(t *testing.T) {
			twoClients(t, func(t *testing.T, s, other core.Store) {
				config := core.DefaultConfig()
				config.Refresh.RotateRefreshToken = false
				bus := core.NewEventBus()
				base := core.NewManager(other, core.WithConfig(config), core.WithEventBus(bus))
				_, err := base.LoginWithRefresh(ctx, "alice", "a", "r")
				must(t, err)
				events := 0
				bus.Register(core.ListenerFunc(func(context.Context, core.Event) error {
					events++
					return nil
				}))
				failure := errors.New("injected deletion failure")
				request, cancel := context.WithCancel(ctx)
				defer cancel()
				reachedDelete := false
				wrapped := &refreshDeleteFailure{Store: s, AtomicStore: s.(core.AtomicStore), fail: func() error {
					reachedDelete = true
					// Replay the historical schedule before the first request
					// can delete A. The competing client must have no side effects.
					result, err := base.Refresh(ctx, "r", "competitor")
					if result != nil || !errors.Is(err, core.ErrRefreshTokenRevoked) || events != 0 {
						t.Fatalf("competing refresh returned %v, %v, events=%d", result, err, events)
					}
					checkAccess(t, base, "a", true)
					checkAccess(t, base, "competitor", false)
					if mode == "cancellation" {
						cancel()
						return context.Canceled
					}
					if mode == "revocation" {
						must(t, base.RevokeRefreshToken(ctx, "r"))
					}
					return failure
				}}
				m := core.NewManager(wrapped, core.WithConfig(config))
				_, err = m.Refresh(request, "r", "b")
				if !reachedDelete {
					t.Fatal("refresh did not reach deletion")
				}
				if mode == "cancellation" {
					if !errors.Is(err, context.Canceled) {
						t.Fatalf("error=%v", err)
					}
				} else if !errors.Is(err, failure) {
					t.Fatalf("error=%v", err)
				}
				if !base.IsValid(ctx, "a") {
					t.Fatal("failed request changed old access")
				}
				checkAccess(t, base, "b", false)
				checkAccess(t, base, "competitor", false)
				_, err = base.Refresh(ctx, "r", "c")
				if mode == "revocation" {
					if !errors.Is(err, core.ErrRefreshTokenRevoked) {
						t.Fatalf("revocation overwritten: %v", err)
					}
				} else {
					must(t, err)
				}
			})
		})
	}
}

func TestCASRejectsTTLOnlyChange(t *testing.T) {
	for _, initial := range []time.Duration{0, time.Hour} {
		t.Run(initial.String(), func(t *testing.T) {
			now := time.Now().UTC()
			storesWithClock(t, core.Runtime{Now: func() time.Time { return now }}, func(t *testing.T, s core.Store, advance func(time.Duration)) {
				original := state()
				must(t, s.SaveTokenState(ctx, original, initial))
				if original.ExpiresAt != nil {
					t.Fatal("save mutated caller")
				}
				old, _, err := s.GetTokenState(ctx, original.Token)
				must(t, err)
				current, _, err := s.GetTokenState(ctx, original.Token)
				must(t, err)
				cas := s.(core.AtomicStore).CompareAndSwapTokenState
				ok, err := cas(ctx, current, current, time.Minute)
				must(t, err)
				if !ok {
					t.Fatal("fresh TTL update rejected")
				}
				stale := old.Clone()
				stale.Device = "stale"
				ok, err = cas(ctx, old, stale, time.Hour)
				must(t, err)
				if ok {
					t.Error("old snapshot extended a shorter TTL")
				}
				got, found, err := s.GetTokenState(ctx, original.Token)
				must(t, err)
				if !found || got.Device != "" || got.ExpiresAt == nil || !got.ExpiresAt.Equal(now.Add(time.Minute)) {
					t.Error("effective deadline not preserved")
				}
				now = now.Add(2 * time.Minute)
				advance(2 * time.Minute)
				_, found, err = s.GetTokenState(ctx, original.Token)
				must(t, err)
				if found {
					t.Error("token still valid after shortened TTL")
				}
			})
		})
	}
}
