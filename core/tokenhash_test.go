package core_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"
)

// Record both regular and conditional writes, including rejected writes.
type recordingStore struct {
	*memory.Store
	keys      []core.TokenValue
	persisted []string
	fail      error
}

func (s *recordingStore) record(state *core.TokenState) {
	s.keys = append(s.keys, state.Token)
	if state.Refresh != nil {
		s.keys = append(s.keys, state.Refresh.AccessToken)
		if state.Refresh.RotatedFrom != "" {
			s.keys = append(s.keys, state.Refresh.RotatedFrom)
		}
	}
	blob, err := json.Marshal(state)
	if err != nil {
		panic(err)
	}
	s.persisted = append(s.persisted, string(blob))
}

func (s *recordingStore) SaveTokenState(ctx context.Context, state *core.TokenState, ttl time.Duration) error {
	s.record(state)
	if s.fail != nil {
		return s.fail
	}
	return s.Store.SaveTokenState(ctx, state, ttl)
}

func (s *recordingStore) CompareAndSwapTokenState(ctx context.Context, before, after *core.TokenState, ttl time.Duration) (bool, error) {
	s.record(before)
	s.record(after)
	return s.Store.CompareAndSwapTokenState(ctx, before, after, ttl)
}

func (s *recordingStore) GetTokenState(ctx context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	s.keys = append(s.keys, token)
	return s.Store.GetTokenState(ctx, token)
}

func (s *recordingStore) ConsumeTokenState(ctx context.Context, token core.TokenValue) (*core.TokenState, bool, error) {
	s.keys = append(s.keys, token)
	return s.Store.ConsumeTokenState(ctx, token)
}

func (s *recordingStore) ConsumeTokenStateOfKind(ctx context.Context, token core.TokenValue, kind core.TokenKind) (*core.TokenState, bool, error) {
	s.keys = append(s.keys, token)
	return s.Store.ConsumeTokenStateOfKind(ctx, token, kind)
}

func (s *recordingStore) DeleteTokenState(ctx context.Context, token core.TokenValue) error {
	s.keys = append(s.keys, token)
	return s.Store.DeleteTokenState(ctx, token)
}

func (s *recordingStore) SaveSession(ctx context.Context, session *core.Session, ttl time.Duration) error {
	blob, err := json.Marshal(session)
	if err != nil {
		return err
	}
	s.persisted = append(s.persisted, string(blob))
	return s.Store.SaveSession(ctx, session, ttl)
}

func derivedKey(plain string) core.TokenValue {
	return core.TokenValue(fmt.Sprintf("%x", sha256.Sum256([]byte(plain))))
}

func (s *recordingStore) assertNoPlaintext(t *testing.T, plaintexts ...string) {
	t.Helper()
	want := map[core.TokenValue]bool{}
	for _, p := range plaintexts {
		want[derivedKey(p)] = false
		for _, entry := range s.persisted {
			if strings.Contains(entry, p) {
				t.Fatal("credential in persisted value")
			}
		}
	}
	for _, k := range s.keys {
		if _, ok := want[k]; !ok {
			t.Fatal("unexpected storage key or refresh reference")
		}
		want[k] = true
	}
	for _, seen := range want {
		if !seen {
			t.Fatal("missing derived key")
		}
	}
}

// TestNoPlaintextTokenAtRest 覆盖 access / refresh / nonce 全流程，断言：
// 1) 明文 token 绝不落库（键与值皆无）；2) 公开 API 仍返回明文 token（往返正确）。
func TestNoPlaintextTokenAtRest(t *testing.T) {
	t.Run("atomic", func(t *testing.T) { checkCredentials(t, true) })
	t.Run("legacy", func(t *testing.T) { checkCredentials(t, false) })
}

func checkCredentials(t *testing.T, atomic bool) {
	const (
		accessPlain   = "access-plaintext-SECRET"
		refreshPlain  = "refresh-plaintext-SECRET"
		access2Plain  = "access2-plaintext-SECRET"
		refresh2Plain = "refresh2-plaintext-SECRET"
	)
	store := &recordingStore{Store: memory.NewStore()}
	var backend core.Store = store
	if !atomic {
		backend = struct{ core.Store }{store}
	}
	bus := core.NewEventBus()
	m := core.NewManager(backend, core.WithEventBus(bus), core.WithConfig(core.Config{
		TokenName:    "token",
		Timeout:      time.Hour,
		Concurrent:   true,
		RequireNonce: true,
	}))
	ctx := context.Background()

	// nonce 流程
	nonce, err := m.GenerateNonce(ctx)
	if err != nil {
		t.Fatalf("GenerateNonce: %v", err)
	}
	if strings.TrimSpace(string(nonce)) == "" {
		t.Fatal("GenerateNonce returned empty")
	}

	want := map[core.EventType]core.TokenValue{
		core.EventNonceConsumed: derivedKey(string(nonce)),
		core.EventRenewTimeout:  derivedKey(accessPlain),
		core.EventOnline:        derivedKey(accessPlain),
		core.EventOffline:       derivedKey(accessPlain),
	}
	bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
		if key, ok := want[e.Type]; ok {
			if e.Token != key {
				t.Errorf("%s event has wrong credential key", e.Type)
			}
			delete(want, e.Type)
		}
		return nil
	}))

	// 带 nonce 的登录 + refresh 签发
	result, err := m.LoginWithRefresh(ctx, "1001", accessPlain, refreshPlain, core.WithNonce(nonce))
	if err != nil {
		t.Fatalf("LoginWithRefresh: %v", err)
	}
	// 公开 API 返回明文（往返正确）
	if result.TokenState.Token != accessPlain {
		t.Fatalf("login should return plaintext access, got %q", result.TokenState.Token)
	}
	if result.RefreshState.Token != refreshPlain {
		t.Fatalf("login should return plaintext refresh, got %q", result.RefreshState.Token)
	}

	// 用明文 access 校验通过
	if !m.IsValid(ctx, accessPlain) {
		t.Fatal("access token should validate by plaintext")
	}
	got, err := m.GetTokenState(ctx, accessPlain)
	if err != nil || got.Token != accessPlain {
		t.Fatalf("GetTokenState by plaintext failed: state=%v err=%v", got, err)
	}

	if err := m.Renew(ctx, accessPlain, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkOnline(ctx, accessPlain, core.OnlineInfo{}); err != nil {
		t.Fatal(err)
	}
	if err := m.MarkOffline(ctx, accessPlain); err != nil {
		t.Fatal(err)
	}
	if len(want) != 0 {
		t.Errorf("missing events: %v", want)
	}

	// 轮换 refresh
	rotated, err := m.Refresh(ctx, refreshPlain, access2Plain, core.WithNextRefreshToken(refresh2Plain))
	if err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	if rotated.TokenState.Token != access2Plain || rotated.RefreshState.Token != refresh2Plain {
		t.Fatalf("refresh should return plaintext tokens, got %#v", rotated)
	}

	r := rotated.RefreshState.Refresh
	if r == nil || r.AccessToken != derivedKey(access2Plain) || r.RotatedFrom != derivedKey(refreshPlain) {
		t.Fatal("wrong refresh references")
	}
	store.fail = errors.New("write failed")
	if _, err = core.NewManager(backend).Login(ctx, "1001", " rejected-SECRET "); !errors.Is(err, store.fail) {
		t.Fatal(err)
	}
	// 关键断言：所有明文 token / nonce 均未落库
	store.assertNoPlaintext(t,
		accessPlain, refreshPlain, access2Plain, refresh2Plain, string(nonce), "rejected-SECRET",
	)
}
