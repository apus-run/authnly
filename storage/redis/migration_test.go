package redis_test

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
)

func TestLegacySessionMigrationDoesNotResurrectExpiredData(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	session := core.NewSession("alice")
	session.Set("value", "legacy")
	raw, err := json.Marshal(session)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := "bt:session:login:alice"
	if err := mr.Set(oldKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	mr.SetTTL(oldKey, time.Hour)
	got, found, err := s.GetSession(ctx, session.Subject)
	if err != nil || !found || got.Data["value"] != "legacy" {
		t.Fatalf("legacy read=%+v,%v,%v", got, found, err)
	}
	if err = s.EnsureSession(ctx, session.Subject, time.Minute); err != nil {
		t.Fatal(err)
	}
	if mr.Exists(oldKey) {
		t.Fatal("migration left old key available for fallback")
	}
	got, found, err = s.GetSession(ctx, session.Subject)
	if err != nil || !found || got.Data["value"] != "legacy" {
		t.Fatal("migration lost existing Data")
	}
	mr.FastForward(2 * time.Minute)
	if _, found, err = s.GetSession(ctx, session.Subject); err != nil || found {
		t.Fatal("expired session reappeared from legacy key")
	}
	if err = s.EnsureSession(ctx, session.Subject, time.Minute); err != nil {
		t.Fatal(err)
	}
	got, _, err = s.GetSession(ctx, session.Subject)
	if err != nil || len(got.Data) != 0 {
		t.Fatal("expired data was retained")
	}
}
func TestLegacyCollidingSubjectsRemainIsolated(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	a := core.NewSessionForSubject(core.LoginSubject{LoginType: "a:b", LoginID: "c"})
	b := core.NewSessionForSubject(core.LoginSubject{LoginType: "a", LoginID: "b:c"})
	b.Set("owner", "b")
	raw, err := json.Marshal(b)
	if err != nil {
		t.Fatal(err)
	}
	oldKey := "bt:session:a:b:c"
	if err := mr.Set(oldKey, string(raw)); err != nil {
		t.Fatal(err)
	}
	if _, found, err := s.GetSession(ctx, a.Subject); err != nil || found {
		t.Fatal("legacy key granted another subject's session")
	}
	if err := s.SaveSession(ctx, a, time.Minute); err != nil {
		t.Fatal(err)
	}
	if !mr.Exists(oldKey) {
		t.Fatal("saving subject a deleted subject b's legacy session")
	}
	if err := s.DeleteSession(ctx, a.Subject); err != nil {
		t.Fatal(err)
	}
	got, found, err := s.GetSession(ctx, b.Subject)
	if err != nil || !found || got.Data["owner"] != "b" {
		t.Fatal("subject b's legacy data was changed")
	}
}
func TestLegacyConsumedMarkerIsReadAndCannotResetByRenew(t *testing.T) {
	s, mr := newStore(t)
	ctx := context.Background()
	n := nonceState("key")
	n.LoginID = "alice"
	if err := s.SaveTokenState(ctx, n, time.Hour); err != nil {
		t.Fatal(err)
	}
	if err := mr.Set("bt:token:key:consumed", "1"); err != nil {
		t.Fatal(err)
	}
	mr.SetTTL("bt:token:key:consumed", time.Hour)
	snapshot, found, err := s.GetTokenState(ctx, "key")
	if err != nil || !found || !snapshot.IsConsumed() {
		t.Fatal("marker ignored by Get")
	}
	next := snapshot.Clone()
	next.Touch(time.Now())
	updated, err := s.CompareAndSwapTokenState(ctx, snapshot, next, time.Hour)
	if err != nil || !updated {
		t.Fatalf("CAS=%v,%v", updated, err)
	}
	snapshot, found, err = s.ConsumeTokenState(ctx, "key")
	if err != nil || !found || !snapshot.IsConsumed() {
		t.Fatal("legacy consumption was lost during write")
	}
}

func TestLegacyStateDefaultsBeforeConsumedMarker(t *testing.T) {
	s, mr := newStore(t)
	const old = `{"token":"key","login_id":"alice"}`
	for _, marker := range []string{"", "legacy"} {
		if err := mr.Set("bt:token:key", old); err != nil {
			t.Fatal(err)
		}
		if err := mr.Set("bt:token:key:consumed", marker); err != nil {
			t.Fatal(err)
		}
		state, found, err := s.GetTokenState(t.Context(), "key")
		want := core.TokenStatusActive
		if marker != "" {
			want = core.TokenStatusConsumed
		}
		if err != nil || !found || state == nil || state.Kind != core.TokenKindAccess || state.LoginType != "login" || state.Status != want {
			t.Fatalf("marker=%q: %+v, %v", marker, state, err)
		}
	}
}

func TestDeviceLogoutOnSharedLegacyIndex(t *testing.T) {
	for _, revoke := range []bool{false, true} {
		s, mr := newStore(t)
		for _, a := range []*core.TokenState{tokenState("x", "c", "a:b"), tokenState("y", "b:c", "a")} {
			a.Device = "phone"
			r := refreshState("r"+string(a.Token), a.LoginID, a.LoginType)
			r.Refresh.AccessToken = a.Token
			for _, state := range []*core.TokenState{a, r} {
				raw, err := json.Marshal(state)
				if err != nil {
					t.Fatal(err)
				}
				if err := mr.Set("bt:token:"+string(state.Token), string(raw)); err != nil {
					t.Fatal(err)
				}
				if _, err := mr.SAdd("bt:index:a:b:c", string(state.Token)); err != nil {
					t.Fatal(err)
				}
			}
		}
		cfg := core.DefaultConfig()
		cfg.Refresh.RevokeRefreshOnLogout = revoke
		bus := core.NewEventBus()
		events := 0
		bus.Register(core.ListenerFunc(func(_ context.Context, e core.Event) error {
			if e.Type != core.EventKickOut || e.LoginID != "c" || e.LoginType != "a:b" || e.Metadata["device"] != "phone" {
				t.Fatalf("unexpected event: %+v", e)
			}
			events++
			return nil
		}))
		m := core.NewManager(s, core.WithConfig(cfg), core.WithEventBus(bus))
		for range 2 {
			if err := m.LogoutByDevice(t.Context(), "c", "phone", core.WithLogoutLoginType("a:b")); err != nil {
				t.Fatal(err)
			}
			if events != 1 {
				t.Fatalf("revoke=%v: got %d events", revoke, events)
			}
		}
		for key, want := range map[core.TokenValue]bool{"x": false, "rx": !revoke, "y": true, "ry": true} {
			if _, found, err := s.GetTokenState(t.Context(), key); err != nil || found != want {
				t.Fatalf("revoke=%v: %s found=%v, err=%v", revoke, key, found, err)
			}
		}
	}
}
