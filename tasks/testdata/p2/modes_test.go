package p2_test

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/plugins"
	"github.com/apus-run/authnly/storage/database"
	"github.com/apus-run/authnly/storage/memory"
	"github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/rdb"
	"gorm.io/driver/sqlite"
)

func BenchmarkModes(b *testing.B) {
	for _, mode := range []string{"auto", "parallel", "many", "miniredis", "sqlite"} {
		b.Run(mode, func(b *testing.B) {
			ctx := b.Context()
			var s core.Store = memory.NewStore()
			cfg := core.DefaultConfig()
			n := 1
			switch mode {
			case "auto":
				cfg.AutoRenew = true
			case "many":
				n = 256
			case "miniredis":
				p, err := rdb.NewRDB("redis://" + miniredis.RunT(b).Addr())
				must(b, err)
				s = redis.NewStore(p)
			case "sqlite":
				p, err := db.NewDB(sqlite.Open(filepath.Join(b.TempDir(), "bench.db")))
				must(b, err)
				defer func() { must(b, p.Close()) }()
				sql := database.NewStore(p)
				must(b, sql.Migrate(ctx))
				s = sql
			}
			m := core.NewManager(s, core.WithConfig(cfg))
			tokens := make([]core.TokenValue, n)
			for i := range tokens {
				tokens[i] = core.TokenValue(fmt.Sprintf("%016d", i))
				_, err := m.Login(ctx, "alice", tokens[i])
				must(b, err)
			}
			check := func(token core.TokenValue) {
				auth, err := plugins.Authenticate(ctx, m, token)
				if err != nil || auth == nil || auth.LoginID != "alice" || auth.Token != token || auth.Kind != core.TokenKindAccess {
					b.Errorf("unexpected auth: %+v, %v", auth, err)
				}
			}
			check(tokens[0])
			if mode == "parallel" {
				b.ResetTimer()
				b.RunParallel(func(pb *testing.PB) {
					for pb.Next() {
						check(tokens[0])
					}
				})
				return
			}
			i := 0
			for b.Loop() {
				check(tokens[i%n])
				i++
			}
		})
	}
}
