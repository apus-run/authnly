package p2_test

import (
	"os"
	"strings"
	"testing"

	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/rdb"
)

func TestCluster(t *testing.T) {
	uri := os.Getenv("P2_REDIS")
	if uri == "" {
		t.Skip("needs an isolated three-master cluster, connected to the owner of slot 903")
	}
	ctx := t.Context()
	p, err := rdb.NewRDB(uri)
	if err != nil {
		t.Fatal(err)
	}
	s := redis.NewStore(p)
	_, _, err = s.GetTokenState(ctx, "k")
	if err == nil || !strings.Contains(err.Error(), "CROSSSLOT") {
		t.Fatal(err)
	}
	t.Log("GetTokenState", err)
	err = s.SaveTokenState(ctx, &core.TokenState{LoginID: "alice", Token: "k"}, 0)
	if err == nil || !strings.Contains(err.Error(), "CROSSSLOT") {
		t.Fatal(err)
	}
	t.Log("SaveTokenState", err)
	m := core.NewManager(redis.NewStore(p, redis.WithKeyPrefix("{demo}:p2")))
	if _, err = m.LoginWithRefresh(ctx, "alice", "access", "refresh"); err != nil {
		t.Fatal(err)
	}
	if _, err = m.Refresh(ctx, "refresh", "access-2", core.WithNextRefreshToken("refresh-2")); err != nil {
		t.Fatal(err)
	}
	if !m.IsValid(ctx, "access-2") {
		t.Fatal("invalid")
	}
	if err = m.LogoutByLoginID(ctx, "alice"); err != nil {
		t.Fatal(err)
	}
	if m.IsValid(ctx, "access-2") || m.IsValid(ctx, "refresh-2") {
		t.Fatal("logout")
	}
	t.Log("same slot on owning node: login, rotate, logout OK")
}
