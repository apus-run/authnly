// Run as an explicit file against the two isolated candidates, with -benchtime=1x.
package p2_test

import (
	"context"
	"fmt"
	"os"
	"testing"
	"time"

	"github.com/alicebob/miniredis/v2"
	"github.com/apus-run/authnly/core"
	"github.com/apus-run/authnly/storage/memory"
	"github.com/apus-run/authnly/storage/redis"
	"github.com/apus-run/gala/components/rdb"
)

type observedStore struct {
	core.Store
	scans, deletes int
	afterDelete    func()
}

func (s *observedStore) FindTokenStates(ctx context.Context, subject core.LoginSubject, kinds ...core.TokenKind) ([]*core.TokenState, error) {
	s.scans++
	return s.Store.FindTokenStates(ctx, subject, kinds...)
}
func (s *observedStore) DeleteTokenState(ctx context.Context, key core.TokenValue) error {
	s.deletes++
	err := s.Store.DeleteTokenState(ctx, key)
	if err == nil && s.afterDelete != nil {
		f := s.afterDelete
		s.afterDelete = nil
		f()
	}
	return err
}

func must(t testing.TB, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

func BenchmarkDevice(b *testing.B) {
	for _, n := range []int{1, 10, 100, 1000} {
		for _, mixed := range []bool{false, true} {
			b.Run(fmt.Sprintf("n%d/mixed%t", n, mixed), func(b *testing.B) {
				if b.N != 1 {
					b.Fatal("use -benchtime=1x")
				}
				s := &observedStore{Store: memory.NewStore()}
				var server *miniredis.Miniredis
				if os.Getenv("DEVICE_REDIS") == "1" {
					server = miniredis.RunT(b)
					p, err := rdb.NewRDB("redis://" + server.Addr())
					must(b, err)
					s.Store = redis.NewStore(p)
				}
				ctx := b.Context()
				m := core.NewManager(s)
				for i := range n {
					device := "phone"
					if mixed && i%2 != 0 {
						device = "web"
					}
					_, err := m.LoginWithRefresh(ctx, "alice", core.TokenValue(fmt.Sprintf("a%d", i)), core.TokenValue(fmt.Sprintf("r%d", i)), core.WithDevice(device))
					must(b, err)
				}
				var before int
				if server != nil {
					before = server.CommandCount()
				}
				b.ResetTimer()
				err := m.LogoutByDevice(ctx, "alice", "phone")
				b.StopTimer()
				must(b, err)
				if server != nil {
					b.ReportMetric(float64(server.CommandCount()-before), "commands/op")
				}
				b.ReportMetric(float64(s.scans), "scans/op")
				b.ReportMetric(float64(s.deletes+s.scans), "store-calls/op")
				left, err := s.Store.FindTokenStates(ctx, core.LoginSubject{LoginID: "alice"})
				must(b, err)
				want := 0
				if mixed {
					want = n / 2 * 2
				}
				if len(left) != want {
					b.Fatalf("%d states, want %d", len(left), want)
				}
				for _, st := range left {
					if st.Device != "web" {
						b.Fatal("wrong device retained")
					}
				}
			})
		}
	}
}

// Interleave a late refresh write after the access deletion and before
// revocation. The existing implementation observes that write.
func TestDeviceLateLink(t *testing.T) {
	ctx := t.Context()
	s := &observedStore{Store: memory.NewStore()}
	m := core.NewManager(s)
	_, err := m.Login(ctx, "alice", "a", core.WithDevice("phone"))
	must(t, err)
	states, err := m.ListTokenStates(ctx, "alice")
	must(t, err)
	late := &core.TokenState{LoginID: "alice", Token: "late", Kind: core.TokenKindRefresh, Refresh: &core.RefreshInfo{AccessToken: states[0].Token}}
	s.afterDelete = func() { must(t, s.Store.SaveTokenState(ctx, late, time.Hour)) }
	must(t, m.LogoutByDevice(ctx, "alice", "phone"))
	_, found, err := s.GetTokenState(ctx, "late")
	must(t, err)
	if found {
		t.Fatal("late refresh survived device logout")
	}
}
