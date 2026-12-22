package core_test

import (
	"context"
	"crypto/rand"
	"errors"
	"io"
	"strings"
	"testing"
	"testing/iotest"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"
)

func TestGenerateNonceEntropy(t *testing.T) {
	// Keep this test serial. Only the test temporarily replaces the process reader.
	original := rand.Reader
	t.Cleanup(func() { rand.Reader = original })
	for length := 1; length <= core.DefaultNonceLength+1; length++ {
		rand.Reader = strings.NewReader(strings.Repeat("\xfb\xff\xff", length))
		m := core.NewManager(memory.NewStore(), core.WithNonceConfig(core.NonceConfig{Length: length}))
		nonce, err := m.GenerateNonce(t.Context())
		if err != nil || string(nonce) != strings.Repeat("-___", length)[:length] {
			t.Fatalf("length %d: unexpected base64url nonce, err=%v", length, err)
		}
	}

	failure := errors.New("entropy unavailable")
	rand.Reader = io.MultiReader(strings.NewReader("short"), iotest.ErrReader(failure))

	store := &recordingStore{Store: memory.NewStore()}
	nonce, err := core.NewManager(store).GenerateNonce(t.Context())
	if !errors.Is(err, failure) || nonce != "" || len(store.persisted) != 0 {
		t.Fatalf("nonce length=%d, writes=%d, err=%v", len(nonce), len(store.persisted), err)
	}
}

func TestNonceGenerateConsumeAndReplay(t *testing.T) {
	store := memory.NewStore()
	manager := core.NewManager(store, core.WithNonceConfig(core.NonceConfig{
		Timeout: time.Minute,
		Length:  24,
	}))

	nonce, err := manager.GenerateNonce(context.Background(), core.WithNoncePurpose("login"))
	if err != nil {
		t.Fatalf("GenerateNonce failed: %v", err)
	}
	if len(nonce) != 24 {
		t.Fatalf("nonce length = %d", len(nonce))
	}
	state, err := manager.ConsumeNonce(context.Background(), nonce)
	if err != nil {
		t.Fatalf("first ConsumeNonce failed: %v", err)
	}
	if state.Kind != core.TokenKindNonce {
		t.Fatalf("consumed state kind = %s", state.Kind)
	}
	if !state.IsConsumed() {
		t.Fatal("returned nonce state should be marked consumed")
	}
	if _, err := manager.ConsumeNonce(context.Background(), nonce); !errors.Is(err, core.ErrNonceReplayed) {
		t.Fatalf("second ConsumeNonce should fail with ErrNonceReplayed, got %v", err)
	}
}

func TestManagerLoginRequiresNonceWhenConfigured(t *testing.T) {
	store := memory.NewStore()
	manager := core.NewManager(store,
		core.WithConfig(core.Config{
			TokenName:    "token",
			Timeout:      time.Hour,
			Concurrent:   true,
			RequireNonce: true,
		}),
	)

	if _, err := manager.Login(context.Background(), "1001", "token-1"); !errors.Is(err, core.ErrEmptyNonce) {
		t.Fatalf("missing nonce should fail with ErrEmptyNonce, got %v", err)
	}
	nonce, err := manager.GenerateNonce(context.Background())
	if err != nil {
		t.Fatalf("GenerateNonce failed: %v", err)
	}
	if _, err := manager.Login(context.Background(), "1001", "token-1", core.WithNonce(nonce)); err != nil {
		t.Fatalf("Login with nonce failed: %v", err)
	}
	if _, err := manager.Login(context.Background(), "1002", "token-2", core.WithNonce(nonce)); !errors.Is(err, core.ErrNonceReplayed) {
		t.Fatalf("reused nonce should fail with ErrNonceReplayed, got %v", err)
	}
}

func TestConsumeNonceRejectsNonNonceKind(t *testing.T) {
	store := memory.NewStore()
	manager := core.NewManager(store)
	if _, err := manager.Login(context.Background(), "1001", "access-1"); err != nil {
		t.Fatalf("Login failed: %v", err)
	}
	if _, err := manager.ConsumeNonce(context.Background(), "access-1"); !errors.Is(err, core.ErrUnsupportedKind) {
		t.Fatalf("consuming an access token as nonce should fail with ErrUnsupportedKind, got %v", err)
	}
}
