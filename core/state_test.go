package core_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
)

func TestStateExpirationBoundary(t *testing.T) {
	expiresAt := time.Date(2026, 6, 20, 8, 0, 0, 0, time.UTC)
	state := core.TokenState{ExpiresAt: &expiresAt}

	if state.IsExpired(expiresAt.Add(-time.Nanosecond)) {
		t.Fatal("state should be valid before expires_at")
	}
	if !state.IsExpired(expiresAt) {
		t.Fatal("state should expire at expires_at")
	}
}

func TestStateEffectiveExpiresAtUsesEarliestDeadline(t *testing.T) {
	now := time.Date(2026, 6, 20, 8, 0, 0, 0, time.FixedZone("CST", 8*3600))
	explicit := now.Add(30 * time.Minute)
	state := core.TokenState{ExpiresAt: &explicit}
	for ttl, want := range map[time.Duration]time.Time{
		-1:               explicit,
		0:                explicit,
		10 * time.Minute: now.Add(10 * time.Minute),
		30 * time.Minute: explicit,
		time.Hour:        explicit,
	} {
		got := state.EffectiveExpiresAt(now, ttl)
		if got == nil || got == state.ExpiresAt || got.Location() != time.UTC || !got.Equal(want) {
			t.Errorf("ttl=%v: got %v, want detached UTC deadline %v", ttl, got, want.UTC())
		}
	}
	empty := core.TokenState{}
	if empty.EffectiveExpiresAt(now, 0) != nil {
		t.Fatal("unexpected deadline")
	}
	if got := empty.EffectiveExpiresAt(now, time.Hour); got == nil || !got.Equal(now.Add(time.Hour)) {
		t.Fatalf("TTL only: %v", got)
	}
}

func TestStateCloneCopiesMutableFields(t *testing.T) {
	expiresAt := time.Date(2026, 6, 20, 8, 0, 0, 0, time.FixedZone("CST", 8*60*60))
	metadata := json.RawMessage(`{"role":"admin"}`)
	state := &core.TokenState{
		Token:     "refresh-1",
		Kind:      core.TokenKindRefresh,
		LoginID:   "1001",
		LoginType: "login",
		Status:    core.TokenStatusActive,
		ExpiresAt: &expiresAt,
		Metadata:  metadata,
		Refresh:   &core.RefreshInfo{AccessToken: "access-1"},
		Online:    &core.OnlineInfo{},
	}
	state.MarkRevoked(expiresAt)

	clone := state.Clone()
	if clone == state {
		t.Fatal("Clone should return a distinct pointer")
	}
	if &clone.Metadata[0] == &state.Metadata[0] {
		t.Fatal("Clone should deep-copy metadata")
	}
	if clone.ExpiresAt == state.ExpiresAt {
		t.Fatal("Clone should deep-copy time pointers")
	}
	if clone.Refresh == state.Refresh || clone.Online == state.Online {
		t.Fatal("Clone should deep-copy info pointers")
	}
	if clone.Refresh.RevokedAt == state.Refresh.RevokedAt {
		t.Fatal("Clone should deep-copy nested time pointers")
	}
	if clone.ExpiresAt.Location() != time.UTC {
		t.Fatal("Clone should normalize time pointers to UTC")
	}
}

func TestStateDomainActionsSetUTCTimestamps(t *testing.T) {
	now := time.Date(2026, 6, 20, 8, 0, 0, 0, time.FixedZone("CST", 8*60*60))

	refresh := &core.TokenState{Kind: core.TokenKindRefresh, Status: core.TokenStatusActive, Refresh: &core.RefreshInfo{}}
	refresh.MarkRevoked(now)
	if !refresh.IsRevoked() {
		t.Fatal("MarkRevoked should set status to revoked")
	}
	if refresh.Refresh.RevokedAt == nil || refresh.Refresh.RevokedAt.Location() != time.UTC {
		t.Fatalf("RevokedAt should be UTC, got %v", refresh.Refresh.RevokedAt)
	}

	nonce := &core.TokenState{Kind: core.TokenKindNonce, Status: core.TokenStatusActive, Nonce: &core.NonceInfo{}}
	nonce.MarkConsumed(now)
	if !nonce.IsConsumed() {
		t.Fatal("MarkConsumed should set status to consumed")
	}
	if nonce.Nonce.ConsumedAt == nil || nonce.Nonce.ConsumedAt.Location() != time.UTC {
		t.Fatalf("ConsumedAt should be UTC, got %v", nonce.Nonce.ConsumedAt)
	}

	access := &core.TokenState{Kind: core.TokenKindAccess, Status: core.TokenStatusActive}
	access.MarkOnline(now, core.OnlineInfo{IP: "127.0.0.1"})
	if access.Online == nil || access.Online.OnlineAt == nil || access.Online.OnlineAt.Location() != time.UTC {
		t.Fatalf("OnlineAt should be UTC, got %v", access.Online)
	}
	access.MarkOffline(now)
	if access.Online.OfflineAt == nil || access.Online.OfflineAt.Location() != time.UTC {
		t.Fatalf("OfflineAt should be UTC, got %v", access.Online.OfflineAt)
	}
}

func TestNormalizeLegacyFieldsIndependently(t *testing.T) {
	for mask := range 8 {
		state := core.TokenState{Kind: core.TokenKindRefresh, Status: core.TokenStatusRevoked, LoginType: "staff"}
		want := state
		if mask&1 != 0 {
			state.Kind = ""
			want.Kind = core.TokenKindAccess
		}
		if mask&2 != 0 {
			state.Status = ""
			want.Status = core.TokenStatusActive
		}
		if mask&4 != 0 {
			state.LoginType = ""
			want.LoginType = "login"
		}
		state.Normalize()
		if state.Kind != want.Kind || state.Status != want.Status || state.LoginType != want.LoginType {
			t.Fatalf("mask=%03b: %+v", mask, state)
		}
	}
}
