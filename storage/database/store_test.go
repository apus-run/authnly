package database_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/apus-run/gala/components/db"
	"gorm.io/driver/sqlite"
	"gorm.io/gorm"

	"github.com/apus-run/authnly/core"
	dbstore "github.com/apus-run/authnly/storage/database"
)

func newClock(t time.Time) (*time.Time, func() time.Time) {
	now := t
	return &now, func() time.Time { return now }
}

func newStore(t *testing.T, opts ...dbstore.Option) *dbstore.Store {
	t.Helper()
	dsn := filepath.Join(t.TempDir(), "test.db")
	provider, err := db.NewDB(sqlite.Open(dsn))
	if err != nil {
		t.Fatalf("NewDB failed: %v", err)
	}
	store := dbstore.NewStore(provider, opts...)
	if err := store.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate failed: %v", err)
	}
	return store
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
	store := newStore(t)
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

func TestStoreReturnedStateIsCopy(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Hour)

	got, _, _ := store.GetTokenState(ctx, "t1")
	got.LoginID = "mutated"

	again, _, _ := store.GetTokenState(ctx, "t1")
	if again.LoginID != "1001" {
		t.Fatalf("store state mutated through returned copy: %q", again.LoginID)
	}
}

func TestStoreMetadataRoundTrip(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()

	state := tokenState("t1", "1001", "login")
	state.Device = "iphone"
	state.Metadata = []byte(`{"role":"admin"}`)
	if err := store.SaveTokenState(ctx, state, time.Hour); err != nil {
		t.Fatalf("SaveTokenState failed: %v", err)
	}

	got, ok, _ := store.GetTokenState(ctx, "t1")
	if !ok {
		t.Fatal("token not found")
	}
	if got.Device != "iphone" || string(got.Metadata) != `{"role":"admin"}` {
		t.Fatalf("metadata not preserved: %#v", got)
	}
}

func TestStoreFindTokenStatesIsolatedBySubject(t *testing.T) {
	store := newStore(t)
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
	store := newStore(t)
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
	store := newStore(t)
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

func TestStoreFindTokenStatesEvictsExpired(t *testing.T) {
	clock, now := newClock(time.Date(2026, 6, 20, 8, 0, 0, 0, time.UTC))
	store := newStore(t, dbstore.WithRuntime(core.Runtime{Now: now}))
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Minute)

	*clock = clock.Add(2 * time.Minute) // 过期

	states, err := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001", LoginType: "login"})
	if err != nil {
		t.Fatalf("FindTokenStates failed: %v", err)
	}
	if len(states) != 0 {
		t.Fatalf("expired token should be evicted, got %d", len(states))
	}
	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("expired token should be physically removed after Find eviction")
	}
}

func TestStoreGetTokenStateEvictsExpired(t *testing.T) {
	clock, now := newClock(time.Date(2026, 6, 20, 9, 0, 0, 0, time.UTC))
	store := newStore(t, dbstore.WithRuntime(core.Runtime{Now: now}))
	ctx := context.Background()

	_ = store.SaveTokenState(ctx, tokenState("t1", "1001", "login"), time.Minute)
	*clock = clock.Add(2 * time.Minute)

	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("GetTokenState should drop expired token")
	}
	if _, ok, _ := store.GetTokenState(ctx, "t1"); ok {
		t.Fatal("token should be gone after GetTokenState eviction")
	}
}

func TestStoreSessionPerSubjectIsolation(t *testing.T) {
	store := newStore(t)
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

	// 同一主体覆盖更新（upsert）。
	webSession.Set("scope", "web2")
	if err := store.SaveSession(ctx, webSession, time.Hour); err != nil {
		t.Fatalf("SaveSession(web) update failed: %v", err)
	}
	got, _, _ = store.GetSession(ctx, webSubject)
	if v, _ := got.Get("scope"); v != "web2" {
		t.Fatalf("web session should be updated, got %v", v)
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
	store := newStore(t)
	ctx := context.Background()
	if err := store.SaveSession(ctx, core.NewSessionForSubject(core.LoginSubject{}), time.Hour); err == nil {
		t.Fatal("SaveSession with empty subject should error")
	}
}

func TestStoreSessionExpiry(t *testing.T) {
	clock, now := newClock(time.Date(2026, 6, 20, 10, 0, 0, 0, time.UTC))
	store := newStore(t, dbstore.WithRuntime(core.Runtime{Now: now}))
	ctx := context.Background()

	subject := core.LoginSubject{LoginID: "1001", LoginType: "login"}
	_ = store.SaveSession(ctx, core.NewSessionForSubject(subject), time.Minute)

	*clock = clock.Add(2 * time.Minute)
	if _, ok, _ := store.GetSession(ctx, subject); ok {
		t.Fatal("expired session should not be returned")
	}
}

func TestStoreSubjectNormalizationOnLookup(t *testing.T) {
	store := newStore(t)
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

func TestStoreContextCancellation(t *testing.T) {
	store := newStore(t)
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
	store := newStore(t)
	ctx := context.Background()

	state := refreshState("r1", "1001", "login")
	state.Refresh.AccessToken = "a1"
	if err := store.SaveTokenState(ctx, state, time.Hour); err != nil {
		t.Fatalf("SaveTokenState(refresh) failed: %v", err)
	}
	got, ok, err := store.GetTokenState(ctx, "r1")
	if err != nil || !ok {
		t.Fatalf("GetTokenState ok=%v err=%v", ok, err)
	}
	if got.LoginID != "1001" || got.Refresh == nil || got.Refresh.AccessToken != "a1" {
		t.Fatalf("unexpected refresh state: %#v", got)
	}
	states, err := store.FindTokenStates(ctx, core.LoginSubject{LoginID: "1001"}, core.TokenKindRefresh)
	if err != nil || len(states) != 1 {
		t.Fatalf("FindTokenStates(refresh) len=%d err=%v", len(states), err)
	}
	if err := store.DeleteTokenState(ctx, "r1"); err != nil {
		t.Fatalf("DeleteTokenState failed: %v", err)
	}
	if _, ok, _ := store.GetTokenState(ctx, "r1"); ok {
		t.Fatal("refresh token should be deleted")
	}
}

func TestStoreNonceConsumeIsSingleUse(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()

	state := nonceState("nonce-1")
	exp := time.Now().Add(time.Minute).UTC()
	state.ExpiresAt = &exp
	if err := store.SaveTokenState(ctx, state, time.Minute); err != nil {
		t.Fatalf("SaveTokenState(nonce) failed: %v", err)
	}
	first, ok, err := store.ConsumeTokenState(ctx, "nonce-1")
	if err != nil || !ok {
		t.Fatalf("first ConsumeTokenState ok=%v err=%v", ok, err)
	}
	if first.IsConsumed() {
		t.Fatal("first consumed state should be fresh")
	}
	second, ok, err := store.ConsumeTokenState(ctx, "nonce-1")
	if err != nil || !ok {
		t.Fatalf("second ConsumeTokenState ok=%v err=%v", ok, err)
	}
	if !second.IsConsumed() {
		t.Fatal("second consumed state should be marked consumed")
	}
}

// TestStoreNonceConsumeIsSingleUseConcurrent 断言并发消费下"仅一次拿到 fresh 快照"
// 这一防重放不变量。ConsumeTokenState 以 UPDATE 实际命中行数为准来判定消费成功，
// 而非仅凭 SELECT 时的快照——后者在不支持行锁的方言（FOR UPDATE 被静默丢弃）或
// 连接池并发下会让多个消费者同时判定成功，造成 nonce/refresh 重放。
// 注：mattn-sqlite3 在写冲突时对落败事务直接返回错误（fail-closed），因此该后端上
// 本测试即使去掉 RowsAffected 校验也不会双消费；它在 -race 下守护不变量，真正的
// 回归价值面向 MySQL/Postgres 等"active 读之后仍可能 UPDATE 命中 0 行"的后端。
func TestStoreNonceConsumeIsSingleUseConcurrent(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()

	state := nonceState("nonce-race")
	exp := time.Now().Add(time.Minute).UTC()
	state.ExpiresAt = &exp
	if err := store.SaveTokenState(ctx, state, time.Minute); err != nil {
		t.Fatalf("SaveTokenState(nonce) failed: %v", err)
	}

	const n = 8
	var (
		wg    sync.WaitGroup
		mu    sync.Mutex
		fresh int
	)
	start := make(chan struct{})
	for i := 0; i < n; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			st, ok, err := store.ConsumeTokenState(ctx, "nonce-race")
			if err != nil || !ok || st == nil {
				return // 竞争落败或被库锁：安全地视为消费失败
			}
			if !st.IsConsumed() {
				mu.Lock()
				fresh++
				mu.Unlock()
			}
		}()
	}
	close(start)
	wg.Wait()

	if fresh != 1 {
		t.Fatalf("并发消费下应恰好一次拿到 fresh 快照，实得 %d", fresh)
	}
}

func TestStoreNonceConsumeEvictsExpiredRow(t *testing.T) {
	clock, now := newClock(time.Date(2026, 6, 20, 8, 0, 0, 0, time.UTC))
	store := newStore(t, dbstore.WithRuntime(core.Runtime{Now: now}))
	ctx := context.Background()

	if err := store.SaveTokenState(ctx, nonceState("nonce-expired"), time.Minute); err != nil {
		t.Fatalf("SaveTokenState(nonce) failed: %v", err)
	}
	*clock = clock.Add(2 * time.Minute)
	if _, ok, err := store.ConsumeTokenState(ctx, "nonce-expired"); err != nil || ok {
		t.Fatalf("expired nonce should be evicted on consume, ok=%v err=%v", ok, err)
	}
	if _, ok, err := store.ConsumeTokenState(ctx, "nonce-expired"); err != nil || ok {
		t.Fatalf("expired nonce row should be evicted, ok=%v err=%v", ok, err)
	}
}

func TestStoreDeleteTokenStatesByKindKeepsOtherKinds(t *testing.T) {
	store := newStore(t)
	ctx := context.Background()
	subject := core.LoginSubject{LoginID: "1001", LoginType: "login"}.Normalize()

	if err := store.SaveTokenState(ctx, tokenState("a1", "1001", "login"), time.Hour); err != nil {
		t.Fatalf("SaveTokenState(access) failed: %v", err)
	}
	r := refreshState("r1", "1001", "login")
	if err := store.SaveTokenState(ctx, r, time.Hour); err != nil {
		t.Fatalf("SaveTokenState(refresh) failed: %v", err)
	}

	if err := store.DeleteTokenStates(ctx, subject, core.TokenKindRefresh); err != nil {
		t.Fatalf("DeleteTokenStates(refresh) failed: %v", err)
	}
	access, _ := store.FindTokenStates(ctx, subject, core.TokenKindAccess)
	if len(access) != 1 {
		t.Fatalf("access token should survive refresh-only delete, got %d", len(access))
	}
	refresh, _ := store.FindTokenStates(ctx, subject, core.TokenKindRefresh)
	if len(refresh) != 0 {
		t.Fatalf("refresh token should be deleted, got %d", len(refresh))
	}
}

// Simulate a conditional UPDATE that loses its race. A successful SELECT
// alone never grants the caller ownership of a consumed credential.
func TestConsumeNeedsOneUpdatedRow(t *testing.T) {
	ctx := t.Context()
	p, err := db.NewDB(sqlite.Open(filepath.Join(t.TempDir(), "claim.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	}()
	s := dbstore.NewStore(p)
	if err = s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	n := tokenState("key", "alice", "login")
	n.Kind = core.TokenKindNonce
	if err = s.SaveTokenState(ctx, n, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err = p.DB(ctx).Exec("CREATE TRIGGER skip_claim BEFORE UPDATE ON token_states BEGIN SELECT RAISE(IGNORE); END").Error; err != nil {
		t.Fatal(err)
	}
	if _, _, err = s.ConsumeTokenState(ctx, n.Token); !errors.Is(err, core.ErrTokenInvalid) {
		t.Fatalf("missed update returned %v", err)
	}

	// A competing consumer wins before our UPDATE. The losing caller must
	// see consumed, never the active snapshot selected at transaction start.
	if err = p.DB(ctx).Exec("DROP TRIGGER skip_claim").Error; err != nil {
		t.Fatal(err)
	}
	if err = p.DB(ctx).Exec(`CREATE TRIGGER competing_claim BEFORE UPDATE ON token_states
	BEGIN
		UPDATE token_states SET status = NEW.status, state_json = NEW.state_json WHERE token = OLD.token;
		SELECT RAISE(IGNORE);
	END`).Error; err != nil {
		t.Fatal(err)
	}
	got, found, err := s.ConsumeTokenState(ctx, n.Token)
	if err != nil || !found || got == nil || !got.IsConsumed() {
		t.Fatalf("lost claim returned %+v, found=%v, err=%v", got, found, err)
	}
}

// Simulate replacement after SELECT inside the transaction. This isolates
// the stale DELETE predicate from SQLite's connection-level locking.
func TestExpiredConsumeKeepsReplacement(t *testing.T) {
	ctx := t.Context()
	now := time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)
	p, err := db.NewDB(sqlite.Open(filepath.Join(t.TempDir(), "expiry.db")))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	})
	s := dbstore.NewStore(p, dbstore.WithRuntime(core.Runtime{Now: func() time.Time { return now }}))
	if err := s.Migrate(ctx); err != nil {
		t.Fatal(err)
	}
	n := nonceState("key")
	if err := s.SaveTokenState(ctx, n, time.Minute); err != nil {
		t.Fatal(err)
	}
	now = now.Add(2 * time.Minute)
	deadline := now.Add(time.Hour)
	fresh := nonceState("key")
	fresh.CreatedAt, fresh.ExpiresAt = now, &deadline
	fresh.Metadata = json.RawMessage(`{"generation":"new"}`)
	fresh.Normalize()
	encoded, err := json.Marshal(fresh)
	if err != nil {
		t.Fatal(err)
	}
	fired := false
	const callback = "replace_expired_consume"
	if err := p.DB(ctx).Callback().Query().After("gorm:query").Register(callback, func(tx *gorm.DB) {
		if fired || tx.Statement.Table != "token_states" || tx.Error != nil {
			return
		}
		fired = true
		next := tx.Session(&gorm.Session{NewDB: true})
		_ = tx.AddError(next.Exec("UPDATE token_states SET state_json = ?, expires_at = ?, created_at = ? WHERE token = ?",
			encoded, fresh.ExpiresAt, fresh.CreatedAt, string(fresh.Token)).Error)
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := p.DB(ctx).Callback().Query().Remove(callback); err != nil {
			t.Error(err)
		}
	})
	st, found, err := s.ConsumeTokenStateOfKind(ctx, n.Token, core.TokenKindNonce)
	if err != nil || found || st != nil || !fired {
		t.Fatalf("consume=%+v found=%t fired=%t err=%v", st, found, fired, err)
	}
	got, found, err := s.GetTokenState(ctx, fresh.Token)
	if err != nil || !found || got == nil || !got.IsActive(now) || !got.ExpiresAt.Equal(deadline) || string(got.Metadata) != string(fresh.Metadata) {
		t.Fatalf("replacement lost: %+v found=%t err=%v", got, found, err)
	}
	_, found, err = s.ConsumeTokenStateOfKind(ctx, fresh.Token, core.TokenKindNonce)
	if err != nil || !found {
		t.Fatalf("new nonce not consumable: found=%t err=%v", found, err)
	}
}
