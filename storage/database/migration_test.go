package database_test

import (
	"crypto/sha256"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/authnly/storage/database"
	"github.com/apus-run/gala/components/db"
	"gorm.io/driver/sqlite"
)

func TestMigrateLegacyTokens(t *testing.T) {
	p, err := db.NewDB(sqlite.Open(filepath.Join(t.TempDir(), "legacy.db")))
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := p.Close(); err != nil {
			t.Error(err)
		}
	}()
	checkLegacyTokens(t, p, "legacy")
}

func checkLegacyTokens(t *testing.T, p db.Provider, id string) {
	t.Helper()
	ctx := t.Context()
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ddl := `CREATE TABLE IF NOT EXISTS token_states (token VARCHAR(255) PRIMARY KEY, login_id VARCHAR(255), login_type VARCHAR(64), state_json TEXT NOT NULL)`
	if p.DB(ctx).Name() == "mysql" {
		ddl += " CHARACTER SET utf8mb4 COLLATE utf8mb4_bin"
	}
	must(p.DB(ctx).Exec(ddl).Error)
	s := database.NewStore(p)
	token := func(name string) core.TokenValue { return core.TokenValue(id + "-" + name) }
	insert := func(name, subject, kind string) {
		key := fmt.Sprintf("%x", sha256.Sum256([]byte(token(name))))
		raw := fmt.Sprintf(`{"token":%q,"login_id":%q%s}`, key, subject, kind)
		must(p.DB(ctx).Exec("INSERT INTO token_states (token,login_id,login_type,state_json) VALUES (?,?,?,?)", key, subject, "login", raw).Error)
	}
	insert("old", id, "")
	insert("other", id+"2", "")
	must(p.DB(ctx).Exec("UPDATE token_states SET login_type = NULL WHERE login_id = ?", id+"2").Error)
	insert("r", id, `,"kind":"refresh"`)
	insert("n", id, `,"kind":"nonce"`)
	must(s.Migrate(ctx))
	insert("empty", id, "")
	must(p.DB(ctx).Exec("UPDATE token_states SET kind = '', login_type = '' WHERE token = ?", fmt.Sprintf("%x", sha256.Sum256([]byte(token("empty"))))).Error)
	must(s.Migrate(ctx))
	must(s.Migrate(ctx))
	for _, kind := range []core.TokenKind{core.TokenKindRefresh, core.TokenKindNonce} {
		states, err := s.FindTokenStates(ctx, core.LoginSubject{LoginID: id, LoginType: core.DefaultLoginType}, kind)
		must(err)
		if len(states) != 1 || states[0].Kind != kind {
			t.Fatalf("missing explicit %s after migration", kind)
		}
	}
	cfg := core.DefaultConfig()
	cfg.Concurrent = false
	cfg.Refresh.RevokeRefreshOnLogout = false
	m := core.NewManager(s, core.WithConfig(cfg))
	_, err := plugins.Authenticate(ctx, m, token("old"))
	must(err)
	states, err := m.ListTokenStates(ctx, id)
	must(err)
	if len(states) != 2 {
		t.Fatalf("legacy access count = %d, want 2", len(states))
	}
	_, err = m.Login(ctx, id, token("new"))
	must(err)
	if m.IsValid(ctx, token("old")) || m.IsValid(ctx, token("empty")) || !m.IsValid(ctx, token("new")) {
		t.Fatal("replacement missed legacy access")
	}
	if !m.IsValid(ctx, token("other")) {
		t.Fatal("crossed subject boundary")
	}
	must(m.LogoutByLoginID(ctx, id+"2"))
	if m.IsValid(ctx, token("other")) {
		t.Fatal("logout missed legacy access")
	}
	must(m.LogoutByLoginID(ctx, id))
	if m.IsValid(ctx, token("new")) || !m.IsValid(ctx, token("r")) || !m.IsValid(ctx, token("n")) {
		t.Fatal("wrong kind removed")
	}
	_, err = m.ConsumeNonce(ctx, token("n"))
	must(err)
	_, err = m.Refresh(ctx, token("r"), token("next"), core.WithNextRefreshToken(token("rotated")))
	must(err)
}
