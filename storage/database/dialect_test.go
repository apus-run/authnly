//go:build integration

package database_test

import (
	"crypto/rand"
	"os"
	"testing"
	"time"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/database"
	"github.com/apus-run/gala/components/db"
	"gorm.io/driver/mysql"
	"gorm.io/driver/postgres"
	"gorm.io/gorm"
)

// Run only on dedicated test databases. Migrate may create or update tables.
func TestDialect(t *testing.T) {
	for name, open := range map[string]func(string) gorm.Dialector{
		"AUTHNLY_TEST_POSTGRES": postgres.Open,
		"AUTHNLY_TEST_MARIADB":  mysql.Open,
	} {
		t.Run(name, func(t *testing.T) {
			ctx := t.Context()
			must := func(err error) {
				t.Helper()
				if err != nil {
					t.Fatal(err)
				}
			}
			dsn := os.Getenv(name)
			if dsn == "" {
				t.Skip("set " + name + " to a dedicated test database")
			}
			p, err := db.NewDB(open(dsn))
			must(err)
			defer func() {
				if err := p.Close(); err != nil {
					t.Error(err)
				}
			}()
			now := time.Now().UTC()
			runtime := core.Runtime{Now: func() time.Time { return now }}
			s := database.NewStore(p, database.WithRuntime(runtime))
			m := core.NewManager(s, core.WithRuntime(runtime))
			suffix := rand.Text()
			checkLegacyTokens(t, p, "legacy"+suffix)
			lower, upper := "alice"+suffix, "Alice"+suffix
			kept, removed := core.TokenValue("second"+suffix), core.TokenValue("third"+suffix)
			subject := core.LoginSubject{LoginID: lower, LoginType: "login"}
			token := core.TokenValue("ttl" + suffix)
			must(s.SaveTokenState(ctx, &core.TokenState{Token: token, LoginID: upper}, time.Hour))
			before, _, err := s.GetTokenState(ctx, token)
			must(err)
			ok, err := s.CompareAndSwapTokenState(ctx, before, before, time.Minute)
			must(err)
			if !ok {
				t.Fatal("fresh TTL update failed")
			}
			stale := before.Clone()
			stale.Device = "stale"
			ok, err = s.CompareAndSwapTokenState(ctx, before, stale, time.Hour)
			must(err)
			if ok {
				t.Fatal("stale update changed the shortened TTL")
			}
			_, err = m.Login(ctx, lower, core.TokenValue("first"+suffix))
			must(err)
			se, err := m.GetSession(ctx, lower)
			must(err)
			se.Set("keep", "yes")
			must(s.SaveSession(ctx, se, time.Hour))
			_, err = m.Login(ctx, lower, kept)
			must(err)
			se, err = m.GetSession(ctx, lower)
			must(err)
			if se.GetString("keep") != "yes" {
				t.Fatal("overwrote active")
			}
			must(s.SaveSession(ctx, se, time.Hour))
			now = now.Add(2 * time.Hour)
			must(s.EnsureSession(ctx, subject, time.Hour))
			se, err = m.GetSession(ctx, lower)
			must(err)
			if se.GetString("keep") != "" {
				t.Fatal("revived expired")
			}
			_, err = m.Login(ctx, upper, removed)
			must(err)
			se.Set("case", "alice"+suffix)
			must(m.SaveSession(ctx, se))
			se, err = m.GetSession(ctx, upper)
			must(err)
			if se.GetString("case") != "" {
				t.Error("sessions collide")
			}
			must(m.LogoutByLoginID(ctx, upper))
			if m.IsValid(ctx, removed) {
				t.Error("target survived logout")
			}
			if !m.IsValid(ctx, kept) {
				t.Error("logout crossed subjects")
			}
		})
	}
}
