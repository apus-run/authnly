package plugins_test

import (
	"testing"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/authnly/storage/memory"
)

var authenticated *core.AuthContext

func BenchmarkAuthenticateValidAccess(b *testing.B) {
	const token = "0123456789abcdef"
	ctx := b.Context()
	m := core.NewManager(memory.NewStore())
	if _, err := m.Login(ctx, "alice", token); err != nil {
		b.Fatal(err)
	}
	if _, err := plugins.Authenticate(ctx, m, token); err != nil {
		b.Fatal(err)
	}
	b.ReportAllocs()
	for b.Loop() {
		auth, err := plugins.Authenticate(ctx, m, token)
		if err != nil || auth == nil || auth.LoginID != "alice" || auth.LoginType != core.DefaultLoginType ||
			auth.Kind != core.TokenKindAccess || auth.Token != token {
			b.Fatalf("unexpected authentication: %+v, %v", auth, err)
		}
		authenticated = auth
	}
}
