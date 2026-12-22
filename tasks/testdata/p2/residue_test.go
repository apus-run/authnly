package p2_test

import (
	"fmt"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/database"
	"github.com/apus-run/authnly/storage/memory"
	"github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/db"
	"github.com/apus-run/gala/components/rdb"
	"gorm.io/driver/sqlite"
)

// Diagnostic only. Physical retention and acceptance of invalid JSON are not API guarantees.
func TestResidue(t *testing.T) {
	ctx := t.Context()
	now := time.Now().UTC()
	clock := core.Runtime{Now: func() time.Time { return now }}
	mem := memory.NewStore(memory.WithRuntime(clock))
	server := miniredis.RunT(t)
	p, err := rdb.NewRDB("redis://" + server.Addr())
	must(t, err)
	sql, err := db.NewDB(sqlite.Open(t.TempDir() + "/db"))
	must(t, err)
	defer func() { must(t, sql.Close()) }()
	d := database.NewStore(sql, database.WithRuntime(clock))
	must(t, d.Migrate(ctx))
	stores := map[string]core.Store{"memory": mem, "miniredis": redis.NewStore(p, redis.WithRuntime(clock)), "sqlite": d}
	for _, s := range stores {
		for i := range 100 {
			must(t, s.SaveTokenState(ctx, &core.TokenState{LoginID: "alice", Token: core.TokenValue(fmt.Sprint(i))}, time.Minute))
		}
	}
	now = now.Add(time.Minute)
	server.FastForward(time.Minute)
	report := func(stage string) {
		var rows int64
		must(t, sql.DB(ctx).Table("token_states").Count(&rows).Error)
		keys, members := 0, 0
		for _, k := range server.Keys() {
			if strings.Contains(k, ":index:") {
				values, err := server.Members(k)
				must(t, err)
				members += len(values)
			} else {
				keys++
			}
		}
		v := reflect.ValueOf(mem).Elem()
		t.Logf("%s: memory tokens/subjects %d/%d, redis tokens/index members %d/%d, sqlite rows %d", stage, v.FieldByName("tokens").Len(), v.FieldByName("indexes").Len(), keys, members, rows)
	}
	report("expired")
	for name, s := range stores {
		_, found, err := s.GetTokenState(ctx, "0")
		must(t, err)
		if found {
			t.Fatalf("%s returned expired token", name)
		}
	}
	report("after Get")
	for name, s := range stores {
		states, err := s.FindTokenStates(ctx, core.LoginSubject{LoginID: "alice"})
		must(t, err)
		if len(states) != 0 {
			t.Fatalf("%s returned expired states", name)
		}
	}
	report("after Find")
	for name, s := range stores {
		err := s.SaveTokenState(ctx, &core.TokenState{LoginID: "alice", Token: "bad", Metadata: []byte("{")}, time.Minute)
		state, found, readErr := s.GetTokenState(ctx, "bad")
		must(t, readErr)
		t.Logf("%s: malformed metadata save=%v, readable=%v", name, err, found && string(state.Metadata) == "{")
	}
}
